package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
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
		return 1
	}
	var open []string
	for _, p := range sso.Periodos {
		if result.For(p) != "" {
			open = append(open, p.Label())
		}
	}
	fmt.Fprintf(out, "listados abiertos: %s\n", strings.Join(open, ", "))

	periodo := sso.ParsePeriodo(listado)
	startURL := result.For(periodo)
	if listado == "" {
		for _, p := range sso.Periodos {
			if startURL = result.For(p); startURL != "" {
				periodo = p
				break
			}
		}
	}
	if startURL == "" {
		fmt.Fprintf(out, "el listado %s no está abierto\n", periodo.Label())
		return 1
	}
	fmt.Fprintf(out, "probando el listado: %s\n", periodo.Label())

	withPassword := probeListing(ctx, out, "== 2. CON contraseña (Basic auth)", startURL, creds, materia, false)
	withoutPassword := probeListing(ctx, out, "== 3. SIN contraseña (solo el link)", startURL, creds, materia, true)

	fmt.Fprintln(out, "== veredicto")
	switch {
	case !withPassword:
		fmt.Fprintln(out, "inconcluso: tampoco funcionó con contraseña, así que la prueba no dice nada")
	case withoutPassword:
		fmt.Fprintln(out, "el portal FUNCIONA SIN CONTRASEÑA con un link válido")
	default:
		fmt.Fprintln(out, "el portal NECESITA LA CONTRASEÑA: con solo el link no anda")
	}
	return 0
}

// probeListing opens the listing's form and, when a materia is given, runs a
// full search. A fresh client per call: the no-password run must not ride on
// cookies the password run obtained.
func probeListing(ctx context.Context, out io.Writer, title, startURL string, creds credentialcrypto.Credentials, materia string, skipAuth bool) bool {
	fmt.Fprintln(out, title)
	start, err := url.Parse(startURL)
	if err != nil {
		fmt.Fprintln(out, "link inválido")
		return false
	}
	client, err := uade.NewClient(start.Scheme + "://" + start.Host)
	if err != nil {
		fmt.Fprintln(out, "no pude preparar el cliente")
		return false
	}
	client.SkipBasicAuth = skipAuth
	html, err := client.Fetch(ctx, startURL, creds.UADEUsername, creds.UADEPassword)
	if err != nil {
		fmt.Fprintf(out, "formulario: %s\n", describeFetchErr(err))
		return false
	}
	turnos := uade.ParseTurnos(html)
	if len(turnos) == 0 {
		fmt.Fprintln(out, "formulario: la página cargó pero sin el formulario de búsqueda")
		return false
	}
	fmt.Fprintf(out, "formulario: OK, turnos %s\n", strings.Join(turnos, ", "))
	if materia == "" {
		return true
	}
	outcome := (&probeSearcher{client}).search(ctx, startURL, creds, materia, turnos[0])
	fmt.Fprintf(out, "búsqueda de %s: %s\n", materia, outcome)
	return outcome == string(uade.OutcomeFound) || outcome == string(uade.OutcomeNoVacancies)
}

type probeSearcher struct{ client *uade.Client }

func (p *probeSearcher) search(ctx context.Context, startURL string, creds credentialcrypto.Credentials, materia, turno string) string {
	outcome := p.client.Search(ctx, startURL, creds.UADEUsername, creds.UADEPassword, uade.SearchFilters{MateriaCodigo: materia, Ofrecimiento: "curricular", Turno: turno}, nil)
	return string(outcome.Code)
}

// describeFetchErr names the failure without its text: a transport error from
// net/http embeds the full request URL, which carries the start URL's param=.
func describeFetchErr(err error) string {
	switch {
	case errors.Is(err, uade.ErrAuth):
		return "rechazado por el portal (401/403): pide credenciales"
	case errors.Is(err, uade.ErrRateLimit):
		return "limitado por el portal (429)"
	case errors.Is(err, uade.ErrTransient):
		return "el portal respondió con error"
	default:
		return "error de red"
	}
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
