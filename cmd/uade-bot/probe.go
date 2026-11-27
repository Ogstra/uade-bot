package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	credentialcrypto "github.com/Ogstra/uade-bot/internal/crypto"
	"github.com/Ogstra/uade-bot/internal/sso"
	"github.com/Ogstra/uade-bot/internal/uade"
)

// probe-auth answers one question with evidence: does the enrollment site
// still need the UADE password once it is given a fresh start URL, or is the
// link enough on its own? If it is enough, a password-free login becomes
// possible; if not, the password is the only credential the site accepts.
//
//	uade-bot probe-auth [discord-user-id] [listado] [materia]
//
// It runs on the server with the bot's own .env, against an account that
// already saved credentials (by default UADE_SUPER_ADMIN_ID). It opens the
// database read-only, stores nothing, and prints only status codes and
// outcomes -- never a start URL, a param=, a username or a password.
type probeDeps struct {
	getenv  func(string) string
	openDB  func(path string) (*sql.DB, error)
	relink  func(ctx context.Context, client *http.Client, portalURL, user, password string) (sso.Result, error)
	timeout time.Duration
}

func defaultProbeDeps(getenv func(string) string) probeDeps {
	return probeDeps{
		getenv: getenv,
		openDB: func(path string) (*sql.DB, error) {
			// Read-only and without store.Open: the running bot owns this
			// file, and the probe must never migrate or write it.
			return sql.Open("sqlite", "file:"+path+"?mode=ro")
		},
		relink:  sso.Relink,
		timeout: 2 * time.Minute,
	}
}

func runProbeAuth(args []string, deps probeDeps, out io.Writer) int {
	arg := func(i int) string {
		if i < len(args) {
			return strings.TrimSpace(args[i])
		}
		return ""
	}
	userID := arg(0)
	if userID == "" {
		userID = deps.getenv("UADE_SUPER_ADMIN_ID")
	}
	if userID == "" {
		fmt.Fprintln(out, "falta el ID de Discord de la cuenta a probar (o UADE_SUPER_ADMIN_ID en el .env)")
		return 2
	}
	listado, materia := arg(1), arg(2)

	ctx, cancel := context.WithTimeout(context.Background(), deps.timeout)
	defer cancel()

	path := deps.getenv("UADE_DB_PATH")
	if path == "" {
		path = "data/uade.db"
	}
	db, err := deps.openDB(path)
	if err != nil {
		fmt.Fprintln(out, "no pude abrir la base")
		return 1
	}
	defer db.Close()
	var encrypted credentialcrypto.Ciphertext
	err = db.QueryRowContext(ctx, `SELECT ciphertext,iv,auth_tag FROM credentials WHERE discord_user_id=?`, userID).Scan(&encrypted.Ciphertext, &encrypted.IV, &encrypted.AuthTag)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		fmt.Fprintln(out, "esa cuenta no tiene credenciales guardadas")
		return 1
	case err != nil:
		fmt.Fprintln(out, "no pude leer la base (¿UADE_DB_PATH correcto y legible?)")
		return 1
	}
	creds, err := credentialcrypto.Decrypt(deps.getenv("CREDENTIALS_MASTER_KEY"), userID, encrypted)
	if err != nil {
		fmt.Fprintln(out, "no pude descifrar las credenciales (CREDENTIALS_MASTER_KEY)")
		return 1
	}

	portal, err := resolveSSOPortalURL(deps.getenv("UADE_SSO_PORTAL_URL"))
	if err != nil {
		fmt.Fprintln(out, "UADE_SSO_PORTAL_URL inválido")
		return 1
	}
	ssoClient, err := sso.NewClient(portal)
	if err != nil {
		fmt.Fprintln(out, "no pude preparar el cliente SSO")
		return 1
	}
	fmt.Fprintln(out, "== 1. link fresco del portal (relink con contraseña, como hace el bot)")
	result, err := deps.relink(ctx, ssoClient, portal, creds.UADEUsername, creds.UADEPassword)
	if err != nil {
		fmt.Fprintf(out, "relink falló: %s\n", describeRelinkErr(err))
		if diag, ok := sso.MFADiagnosticsFrom(err); ok {
			for _, line := range describeMFA(diag) {
				fmt.Fprintln(out, line)
			}
		}
		return 1
	}
	var open []string
	for _, p := range sso.Periodos {
		if result.For(p) != "" {
			open = append(open, p.Label())
		}
	}
	fmt.Fprintf(out, "listados abiertos: %s\n", strings.Join(open, ", "))

	var targets []sso.Periodo
	switch strings.ToLower(listado) {
	case "todos":
		for _, p := range sso.Periodos {
			if result.For(p) != "" {
				targets = append(targets, p)
			}
		}
	case "":
		for _, p := range sso.Periodos {
			if result.For(p) != "" {
				targets = []sso.Periodo{p}
				break
			}
		}
	default:
		targets = []sso.Periodo{sso.ParsePeriodo(listado)}
	}
	if len(targets) == 0 || result.For(targets[0]) == "" {
		fmt.Fprintf(out, "el listado %s no está abierto\n", sso.ParsePeriodo(listado).Label())
		return 1
	}

	for _, periodo := range targets {
		startURL := result.For(periodo)
		fmt.Fprintf(out, "\n#### listado: %s\n", periodo.Label())
		with := probeListing(ctx, out, "== CON contraseña (Basic auth)", startURL, creds, materia, false)
		without := probeListing(ctx, out, "== SIN contraseña (solo el link)", startURL, creds, materia, true)

		fmt.Fprintln(out, "== veredicto")
		switch {
		case without.ok:
			fmt.Fprintln(out, "el portal FUNCIONA SIN CONTRASEÑA con un link válido")
		case without.authRejected:
			// A 401 to an unauthenticated request is conclusive on its own:
			// the site challenges for credentials before looking at the link.
			fmt.Fprintln(out, "el portal NECESITA LA CONTRASEÑA: sin ella responde 401 y pide credenciales")
		default:
			fmt.Fprintln(out, "inconcluso sobre la contraseña: sin ella falló por otra razón")
		}
		if !with.ok {
			fmt.Fprintln(out, "OJO: con contraseña tampoco anduvo. Las búsquedas del bot en este listado probablemente estén fallando igual.")
		}
	}
	return 0
}

type probeOutcome struct {
	ok           bool
	authRejected bool
}

// probeListing opens the listing's form and, when a materia is given, runs a
// full search. A fresh client per call: the no-password run must not ride on
// cookies the password run obtained.
func probeListing(ctx context.Context, out io.Writer, title, startURL string, creds credentialcrypto.Credentials, materia string, skipAuth bool) probeOutcome {
	fmt.Fprintln(out, title)
	start, err := url.Parse(startURL)
	if err != nil {
		fmt.Fprintln(out, "link inválido")
		return probeOutcome{}
	}
	fmt.Fprintf(out, "host del listado: %s\n", start.Host)
	client, err := uade.NewClient(start.Scheme + "://" + start.Host)
	if err != nil {
		fmt.Fprintln(out, "no pude preparar el cliente")
		return probeOutcome{}
	}
	client.SkipBasicAuth = skipAuth
	began := time.Now()
	html, err := client.Fetch(ctx, startURL, creds.UADEUsername, creds.UADEPassword)
	elapsed := time.Since(began).Round(time.Millisecond)
	if err != nil {
		fmt.Fprintf(out, "formulario: %s (%v)\n", describeFetchErr(err), elapsed)
		if portalAnswered(err) {
			// The portal answered with a status: the request itself worked,
			// so there is no transport failure to describe or retry.
			return probeOutcome{authRejected: errors.Is(err, uade.ErrAuth)}
		}
		fmt.Fprintf(out, "detalle: %s\n", errorShape(err))
		// Go negotiates HTTP/2 when the server offers it; IIS is known to
		// reset authenticated requests over HTTP/2. Same request, HTTP/1.1.
		retry, cerr := uade.NewClient(start.Scheme + "://" + start.Host)
		if cerr != nil {
			return probeOutcome{}
		}
		retry.SkipBasicAuth = skipAuth
		forceHTTP1(retry)
		began = time.Now()
		html, err = retry.Fetch(ctx, startURL, creds.UADEUsername, creds.UADEPassword)
		elapsed = time.Since(began).Round(time.Millisecond)
		if err != nil {
			fmt.Fprintf(out, "con HTTP/1.1: %s (%v)\n", describeFetchErr(err), elapsed)
			fmt.Fprintf(out, "detalle: %s\n", errorShape(err))
			return probeOutcome{authRejected: errors.Is(err, uade.ErrAuth)}
		}
		fmt.Fprintf(out, "con HTTP/1.1: OK (%v) -- el problema es HTTP/2\n", elapsed)
		client = retry
	}
	turnos := uade.ParseTurnos(html)
	if len(turnos) == 0 {
		fmt.Fprintf(out, "formulario: la página cargó pero sin el formulario de búsqueda (%v)\n", elapsed)
		return probeOutcome{}
	}
	fmt.Fprintf(out, "formulario: OK, turnos %s (%v)\n", strings.Join(turnos, ", "), elapsed)
	if materia == "" {
		return probeOutcome{ok: true}
	}
	outcome := (&probeSearcher{client}).search(ctx, startURL, creds, materia, turnos[0])
	fmt.Fprintf(out, "búsqueda de %s: %s\n", materia, outcome)
	return probeOutcome{ok: outcome == string(uade.OutcomeFound) || outcome == string(uade.OutcomeNoVacancies)}
}

type probeSearcher struct{ client *uade.Client }

func (p *probeSearcher) search(ctx context.Context, startURL string, creds credentialcrypto.Credentials, materia, turno string) string {
	outcome := p.client.Search(ctx, startURL, creds.UADEUsername, creds.UADEPassword, uade.SearchFilters{MateriaCodigo: materia, Ofrecimiento: "curricular", Turno: turno}, nil)
	return string(outcome.Code)
}

// describeFetchErr names the failure without its text: a transport error from
// net/http embeds the full request URL, which carries the start URL's param=.
func describeFetchErr(err error) string {
	var redirect *uade.RedirectError
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var timeout interface{ Timeout() bool }
	switch {
	case errors.Is(err, uade.ErrAuth):
		return "rechazado por el portal (401/403): pide credenciales"
	case errors.Is(err, uade.ErrRateLimit):
		return "limitado por el portal (429)"
	case errors.Is(err, uade.ErrTransient):
		return "el portal respondió con error (" + statusOf(err) + ")"
	case errors.As(err, &redirect):
		// Host and scheme only: the path and query can carry param=.
		return "el portal redirige a " + redirect.Scheme + "://" + redirect.Host + " y el cliente no lo sigue (" + redirect.Reason + ")"
	case errors.As(err, &timeout) && timeout.Timeout(), errors.Is(err, context.DeadlineExceeded):
		return "timeout: el portal no respondió a tiempo"
	case errors.As(err, &dns):
		return "no se pudo resolver el host"
	case errors.As(err, &cert):
		return "error de certificado TLS"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "conexión rechazada"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "el portal cortó la conexión"
	default:
		return "error de red"
	}
}

// statusOf keeps just the "status NNN" part of an ErrTransient message.
func statusOf(err error) string {
	text := err.Error()
	if i := strings.LastIndex(text, "status "); i >= 0 {
		return text[i:]
	}
	return "sin código"
}

func describeRelinkErr(err error) string {
	switch {
	case errors.Is(err, sso.ErrEnrollmentClosed):
		return "no hay ningún listado abierto"
	case errors.Is(err, sso.ErrInvalidCredentials):
		return "UADE rechazó las credenciales guardadas"
	case errors.Is(err, sso.ErrMFARequired):
		return "la cuenta pide verificación adicional (MFA)"
	default:
		return "error al hablar con el portal"
	}
}

// portalAnswered reports an error built from a status code the portal sent,
// as opposed to a request that never got an answer.
func portalAnswered(err error) bool {
	return errors.Is(err, uade.ErrAuth) || errors.Is(err, uade.ErrRateLimit) || errors.Is(err, uade.ErrTransient)
}

// forceHTTP1 makes client speak HTTP/1.1 only. An empty, non-nil
// TLSNextProto map is net/http's documented switch to disable HTTP/2.
func forceHTTP1(client *uade.Client) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	client.HTTP.Transport = transport
}

// errorShape describes an error by the types in its chain and, for network
// errors, the failing operation -- enough to tell where a request died
// (before any response, while reading the body, an HTTP/2 stream reset)
// without ever printing an error's text, which for *url.Error includes the
// full request URL and its param=.
func errorShape(err error) string {
	var parts []string
	for e := err; e != nil; e = errors.Unwrap(e) {
		part := fmt.Sprintf("%T", e)
		var op *net.OpError
		var errno syscall.Errno
		switch {
		case errors.As(e, &op) && e == error(op):
			part += "(op=" + op.Op + ")"
		case errors.As(e, &errno) && e == error(errno):
			part += "(" + errno.Error() + ")"
		case e == io.EOF:
			part += "(EOF)"
		case e == io.ErrUnexpectedEOF:
			part += "(unexpected EOF)"
		}
		parts = append(parts, part)
		if len(parts) >= 8 {
			break
		}
	}
	shape := strings.Join(parts, " > ")
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		shape += " [falló el pedido, antes o durante la respuesta]"
	} else {
		shape += " [falló leyendo el cuerpo de la respuesta]"
	}
	return shape
}

// describeMFA is what building second-factor support needs to know about an
// account: which methods Microsoft offers it and whether the page runs the
// push-approval flow. Identifiers and flags only -- never the masked phone,
// the flow token or any other value from the page.
func describeMFA(diag sso.MFADiagnostics) []string {
	lines := []string{}
	if diag.AADSTSCode != "" {
		lines = append(lines, "código de Microsoft: "+diag.AADSTSCode)
	}
	methods := "ninguno informado por la página"
	if len(diag.AuthMethods) > 0 {
		methods = strings.Join(diag.AuthMethods, ", ")
	}
	lines = append(lines, "métodos de segundo factor: "+methods)
	hasKey := func(name string) bool {
		for _, key := range diag.ConfigKeys {
			if key == name {
				return true
			}
		}
		return false
	}
	push := "no"
	if hasKey("urlBeginAuth") && hasKey("urlEndAuth") {
		push = "sí"
	}
	lines = append(lines, "flujo de aprobación BeginAuth/EndAuth: "+push)
	return lines
}
