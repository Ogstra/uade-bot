package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	credentialcrypto "github.com/Ogstra/uade-bot/internal/crypto"
	"github.com/Ogstra/uade-bot/internal/sso"
	"github.com/Ogstra/uade-bot/internal/store"
	"github.com/Ogstra/uade-bot/internal/uade"
)

const (
	probeKey      = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	probeUser     = "397468303326707724"
	probeUsername = "alumno-secreto"
	probePassword = "PasswordSecreta123"
	probeParam    = "PARAMSECRETO"
)

func probeDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "uade.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	enc, err := credentialcrypto.Encrypt(probeKey, probeUser, credentialcrypto.Credentials{UADEUsername: probeUsername, UADEPassword: probePassword})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO users(discord_user_id,created_at,updated_at) VALUES(?,1,1)`, probeUser); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO credentials(discord_user_id,ciphertext,iv,auth_tag,updated_at) VALUES(?,?,?,?,1)`, probeUser, enc.Ciphertext, enc.IV, enc.AuthTag); err != nil {
		t.Fatal(err)
	}
	return path
}

// portal serves the real captured form; requireAuth makes it behave like a
// site that still needs the password.
func portal(t *testing.T, requireAuth bool) *httptest.Server {
	t.Helper()
	form, err := os.ReadFile("../../internal/uade/testdata/webforms/initial-form.html")
	if err != nil {
		t.Fatal(err)
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if requireAuth && (!ok || user != probeUsername || pass != probePassword) {
			w.Header().Set("WWW-Authenticate", `Basic realm="uade.edu.ar"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write(form)
	}))
}

func runProbe(t *testing.T, dbPath string, relink func(context.Context, *http.Client, string, string, string) (sso.Result, error), args ...string) string {
	t.Helper()
	env := map[string]string{"UADE_DB_PATH": dbPath, "CREDENTIALS_MASTER_KEY": probeKey, "UADE_SUPER_ADMIN_ID": probeUser}
	deps := defaultProbeDeps(func(k string) string { return env[k] })
	deps.relink = relink
	deps.timeout = 10 * time.Second
	var out strings.Builder
	runProbeAuth(args, deps, &out)
	return out.String()
}

func relinkTo(server *httptest.Server) func(context.Context, *http.Client, string, string, string) (sso.Result, error) {
	return func(context.Context, *http.Client, string, string, string) (sso.Result, error) {
		return sso.Result{StartURLs: map[sso.Periodo]string{sso.PeriodoVerano: server.URL + "/InscripcionClaseBuscar.aspx?param=" + probeParam}}, nil
	}
}

func assertNoSecrets(t *testing.T, out string) {
	t.Helper()
	for _, secret := range []string{probeParam, probeUsername, probePassword, "param="} {
		if strings.Contains(out, secret) {
			t.Fatalf("probe output leaks %q:\n%s", secret, out)
		}
	}
}

func TestProbeReportsThatThePortalNeedsThePassword(t *testing.T) {
	server := portal(t, true)
	defer server.Close()

	out := runProbe(t, probeDB(t), relinkTo(server))

	if !strings.Contains(out, "NECESITA LA CONTRASEÑA") {
		t.Fatalf("verdict missing:\n%s", out)
	}
	if !strings.Contains(out, "listados abiertos: Verano") {
		t.Fatalf("open listings not reported:\n%s", out)
	}
	assertNoSecrets(t, out)
}

func TestProbeReportsThatTheLinkIsEnough(t *testing.T) {
	server := portal(t, false)
	defer server.Close()

	out := runProbe(t, probeDB(t), relinkTo(server))

	if !strings.Contains(out, "FUNCIONA SIN CONTRASEÑA") {
		t.Fatalf("verdict missing:\n%s", out)
	}
	assertNoSecrets(t, out)
}

// A failure must not leak either: net/http errors embed the full request URL.
func TestProbeFailuresNeverLeakTheLink(t *testing.T) {
	dead := func(context.Context, *http.Client, string, string, string) (sso.Result, error) {
		return sso.Result{StartURLs: map[sso.Periodo]string{sso.PeriodoVerano: "https://127.0.0.1:1/x?param=" + probeParam}}, nil
	}

	out := runProbe(t, probeDB(t), dead)

	if !strings.Contains(out, "conexión rechazada") {
		t.Fatalf("refused connection not reported as such:\n%s", out)
	}
	assertNoSecrets(t, out)
}

func TestProbeReportsMFAWithoutDetail(t *testing.T) {
	mfa := func(context.Context, *http.Client, string, string, string) (sso.Result, error) {
		return sso.Result{Manual: true}, sso.ErrMFARequired
	}

	out := runProbe(t, probeDB(t), mfa)

	if !strings.Contains(out, "MFA") {
		t.Fatalf("MFA not reported:\n%s", out)
	}
	assertNoSecrets(t, out)
}

// The probe only reads: the database it opens is the running bot's.
func TestProbeOpensTheDatabaseReadOnly(t *testing.T) {
	path := probeDB(t)
	db, err := defaultProbeDeps(func(string) string { return "" }).openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`DELETE FROM credentials`); err == nil {
		t.Fatal("probe database handle accepted a write")
	}
}

func TestProbeTellsAMissingAccountFromAnUnreadableDatabase(t *testing.T) {
	path := probeDB(t)
	env := map[string]string{"UADE_DB_PATH": path, "CREDENTIALS_MASTER_KEY": probeKey}
	deps := defaultProbeDeps(func(k string) string { return env[k] })
	var out strings.Builder

	runProbeAuth([]string{"111111111111111111"}, deps, &out)
	if !strings.Contains(out.String(), "no tiene credenciales") {
		t.Fatalf("missing account: %q", out.String())
	}

	env["UADE_DB_PATH"] = filepath.Join(t.TempDir(), "does-not-exist.db")
	out.Reset()
	runProbeAuth([]string{probeUser}, deps, &out)
	if !strings.Contains(out.String(), "no pude leer la base") {
		t.Fatalf("unreadable database: %q", out.String())
	}
}

// The suspected production case: authenticated, the portal sends the client
// to another host. The probe names the host (not secret) and never the path
// or query (which carry param=).
func TestProbeNamesTheHostOfARefusedRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := r.BasicAuth(); !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "https://otro.uade.edu.ar/Login.aspx?param="+probeParam, http.StatusFound)
	}))
	defer server.Close()

	out := runProbe(t, probeDB(t), relinkTo(server))

	if !strings.Contains(out, "redirige a https://otro.uade.edu.ar") {
		t.Fatalf("redirect target not named:\n%s", out)
	}
	if !strings.Contains(out, "NECESITA LA CONTRASEÑA") || !strings.Contains(out, "OJO") {
		t.Fatalf("verdicts missing:\n%s", out)
	}
	assertNoSecrets(t, out)
	if strings.Contains(out, "Login.aspx") {
		t.Fatalf("redirect path leaked:\n%s", out)
	}
}

// The shape of a transport error names where it died without its text: a
// *url.Error's message is the full request URL, param= included.
func TestErrorShapeNeverIncludesTheURL(t *testing.T) {
	inner := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	err := fmt.Errorf("uade request: %w", &url.Error{Op: "Get", URL: "https://inscripcionespia.uade.edu.ar/x?param=" + probeParam, Err: inner})

	shape := errorShape(err)

	for _, want := range []string{"*url.Error", "op=read", "connection reset", "falló el pedido"} {
		if !strings.Contains(shape, want) {
			t.Fatalf("shape %q missing %q", shape, want)
		}
	}
	if strings.Contains(shape, probeParam) || strings.Contains(shape, "param=") || strings.Contains(shape, "inscripcionespia") {
		t.Fatalf("shape leaks the URL: %q", shape)
	}
}

func TestErrorShapeTellsABodyReadFailure(t *testing.T) {
	if shape := errorShape(io.ErrUnexpectedEOF); !strings.Contains(shape, "leyendo el cuerpo") || !strings.Contains(shape, "unexpected EOF") {
		t.Fatalf("shape = %q", shape)
	}
}

// HTTP/1.1 only: the documented net/http switch is an empty TLSNextProto.
func TestForceHTTP1DisablesHTTP2(t *testing.T) {
	client, err := uade.NewClient("https://inscripcionespia.uade.edu.ar")
	if err != nil {
		t.Fatal(err)
	}

	forceHTTP1(client)

	transport, ok := client.HTTP.Transport.(*http.Transport)
	if !ok || transport.ForceAttemptHTTP2 || transport.TLSNextProto == nil || len(transport.TLSNextProto) != 0 {
		t.Fatalf("transport = %+v, want HTTP/2 disabled", client.HTTP.Transport)
	}
	if client.HTTP.CheckRedirect == nil || client.HTTP.Jar == nil {
		t.Fatal("forcing HTTP/1.1 dropped the redirect guard or the cookie jar")
	}
}

// A 401 is the portal answering, not a broken request: no transport detail.
func TestProbeShowsNoTransportDetailForAStatusAnswer(t *testing.T) {
	server := portal(t, true)
	defer server.Close()

	out := runProbe(t, probeDB(t), relinkTo(server))

	if strings.Contains(out, "detalle:") {
		t.Fatalf("transport detail printed for a 401:\n%s", out)
	}
}

// What an MFA account reports: the methods and whether the push-approval flow
// is present, nothing else.
func TestDescribeMFAReportsMethodsAndFlowOnly(t *testing.T) {
	lines := strings.Join(describeMFA(sso.MFADiagnostics{
		AADSTSCode:  "AADSTS50076",
		AuthMethods: []string{"PhoneAppNotification", "PhoneAppOTP"},
		ConfigKeys:  []string{"arrUserProofs", "sFT", "urlBeginAuth", "urlEndAuth"},
	}), "\n")

	for _, want := range []string{"AADSTS50076", "PhoneAppNotification, PhoneAppOTP", "BeginAuth/EndAuth: sí"} {
		if !strings.Contains(lines, want) {
			t.Fatalf("output %q missing %q", lines, want)
		}
	}
}

func TestDescribeMFAWithoutAMethodList(t *testing.T) {
	lines := strings.Join(describeMFA(sso.MFADiagnostics{}), "\n")
	if !strings.Contains(lines, "ninguno informado") || !strings.Contains(lines, "BeginAuth/EndAuth: no") {
		t.Fatalf("output = %q", lines)
	}
}
