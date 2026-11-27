package app

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"

	credentialcrypto "github.com/Ogstra/uade-bot/internal/crypto"
	"github.com/Ogstra/uade-bot/internal/scheduler"
	"github.com/Ogstra/uade-bot/internal/sso"
)

const veranoStartURL = "https://inscripcionespia.uade.edu.ar/InscripcionClaseBuscar.aspx?param=verano"

func storedCredentials(t *testing.T, db *sql.DB, account string) credentialcrypto.Credentials {
	t.Helper()
	var encrypted credentialcrypto.Ciphertext
	if err := db.QueryRow(`SELECT ciphertext,iv,auth_tag FROM credentials WHERE discord_user_id=?`, account).Scan(&encrypted.Ciphertext, &encrypted.IV, &encrypted.AuthTag); err != nil {
		t.Fatal(err)
	}
	credentials, err := credentialcrypto.Decrypt(testMasterKey, account, encrypted)
	if err != nil {
		t.Fatal(err)
	}
	return credentials
}

// A summer search with no stored summer link relinks, stores the summer link
// next to the regular one and does not touch the regular one.
func TestVeranoSearchRelinksAndStoresVeranoLink(t *testing.T) {
	db := newTestRuntimeDB(t)
	const account = "user-verano"
	seedRuntimeAccount(t, db, account, "u", "p", validStartURL)

	runtime, err := NewRuntime(context.Background(), db, testMasterKey, "", "https://inscripciones.uade.edu.ar/", time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	calls := 0
	runtime.relink = func(context.Context, *http.Client, string, string, string) (sso.Result, error) {
		calls++
		return sso.Result{StartURLs: map[sso.Periodo]string{sso.PeriodoVerano: veranoStartURL}}, nil
	}

	credentials := storedCredentials(t, db, account)
	got, err := runtime.healStartURL(context.Background(), account, credentials, sso.PeriodoVerano)
	if err != nil {
		t.Fatalf("healStartURL: %v", err)
	}
	if got != veranoStartURL {
		t.Fatalf("got %q, want %q", got, veranoStartURL)
	}
	stored := storedCredentials(t, db, account)
	if stored.UADEStartURLVerano != veranoStartURL {
		t.Fatalf("verano link = %q, want %q", stored.UADEStartURLVerano, veranoStartURL)
	}
	// The portal offered no regular-term listing, so the stored one is stale
	// or opens another listing: a successful relink clears it.
	if stored.UADEStartURL != "" {
		t.Fatalf("regular link = %q, want it cleared: the portal offers no regular-term listing", stored.UADEStartURL)
	}
	if calls != 1 {
		t.Fatalf("relink calls = %d, want 1", calls)
	}
}

// When only the summer listing is open, a regular-term search reports
// periodo_cerrado (no account pause) and is skipped without relinking again
// on the next poll.
func TestCuatrimestreSearchWaitsWhileOnlyVeranoIsOpen(t *testing.T) {
	db := newTestRuntimeDB(t)
	const account = "user-only-verano"
	seedRuntimeAccount(t, db, account, "u", "p", "https://inscripcionespia.uade.edu.ar/InscripcionClaseBuscar.aspx")
	jobID := seedRuntimeJob(t, db, account, `{"materiaCodigo":"3.1.050","ofrecimiento":"curricular","turno":"Noche","dias":["LU"]}`)

	runtime, err := NewRuntime(context.Background(), db, testMasterKey, "", "https://inscripciones.uade.edu.ar/", time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	calls := 0
	runtime.relink = func(context.Context, *http.Client, string, string, string) (sso.Result, error) {
		calls++
		return sso.Result{StartURLs: map[sso.Periodo]string{sso.PeriodoVerano: veranoStartURL}}, nil
	}

	for i := 0; i < 2; i++ {
		outcome, err := runtime.poll(context.Background(), jobID, account)
		if err != nil {
			t.Fatalf("poll: %v", err)
		}
		if outcome.Code != "periodo_cerrado" {
			t.Fatalf("poll %d: outcome = %q, want periodo_cerrado", i, outcome.Code)
		}
	}
	if calls != 1 {
		t.Fatalf("relink calls = %d, want 1 (second poll must use the cached closure)", calls)
	}
	var reason sql.NullString
	if err = db.QueryRow(`SELECT pause_reason FROM users WHERE discord_user_id=?`, account).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason.String != "" {
		t.Fatalf("pause_reason = %q, want none: the account's summer searches must keep running", reason.String)
	}
	if stored := storedCredentials(t, db, account); stored.UADEStartURLVerano != veranoStartURL {
		t.Fatalf("verano link = %q, want it stored by the relink", stored.UADEStartURLVerano)
	}
}

// The closed-period skip lasts one ClosedEnrollmentRetry window, measured on
// the runtime's clock so the window itself is testable: the search is skipped
// inside it and retried as soon as it ends.
func TestClosedPeriodSkipExpiresAfterTheRetryWindow(t *testing.T) {
	db := newTestRuntimeDB(t)
	runtime, err := NewRuntime(context.Background(), db, testMasterKey, "", "https://inscripciones.uade.edu.ar/", time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	now := time.Date(2027, 1, 15, 9, 0, 0, 0, time.UTC)
	runtime.now = func() time.Time { return now }

	runtime.markPeriodClosed("acct", sso.PeriodoVerano)

	now = now.Add(scheduler.ClosedEnrollmentRetry - time.Minute)
	if !runtime.periodClosed("acct", sso.PeriodoVerano) {
		t.Fatal("skip ended before the retry window")
	}
	now = now.Add(2 * time.Minute)
	if runtime.periodClosed("acct", sso.PeriodoVerano) {
		t.Fatal("skip still active after the retry window")
	}
	if runtime.periodClosed("acct", sso.PeriodoCuatrimestre) {
		t.Fatal("closing one period skipped the other")
	}
}

// One relink stores every listing it found, MRI included, so an MRI search
// started afterwards does not need a relink of its own.
func TestRelinkStoresTheMRILinkToo(t *testing.T) {
	db := newTestRuntimeDB(t)
	const account = "user-mri"
	seedRuntimeAccount(t, db, account, "u", "p", validStartURL)
	runtime, err := NewRuntime(context.Background(), db, testMasterKey, "", "https://inscripciones.uade.edu.ar/", time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	const mriStartURL = "https://inscripcionespia.uade.edu.ar/InscripcionClaseBuscar.aspx?param=mri"
	runtime.relink = func(context.Context, *http.Client, string, string, string) (sso.Result, error) {
		return sso.Result{StartURLs: map[sso.Periodo]string{sso.PeriodoMRI: mriStartURL, sso.PeriodoVerano: veranoStartURL}}, nil
	}

	got, err := runtime.healStartURL(context.Background(), account, storedCredentials(t, db, account), sso.PeriodoMRI)
	if err != nil || got != mriStartURL {
		t.Fatalf("healStartURL(mri) = %q, %v", got, err)
	}
	stored := storedCredentials(t, db, account)
	if stored.UADEStartURLMRI != mriStartURL || stored.UADEStartURLVerano != veranoStartURL {
		t.Fatalf("stored mri=%q verano=%q", stored.UADEStartURLMRI, stored.UADEStartURLVerano)
	}
	if stored.UADEStartURL != "" {
		t.Fatalf("regular link = %q, want it cleared: the portal offers no regular-term listing", stored.UADEStartURL)
	}
}

// Turnos are read from the requested listing's own form, through the same
// credentials ResolveMateria uses -- so the summer search checks the summer
// combo, not the regular term's.
func TestTurnosDisponiblesReadsTheRequestedListing(t *testing.T) {
	db := newTestRuntimeDB(t)
	const account = "user-turnos"
	seedRuntimeAccount(t, db, account, "u", "p", validStartURL)
	runtime, err := NewRuntime(context.Background(), db, testMasterKey, "", "https://inscripciones.uade.edu.ar/", time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	runtime.relink = func(context.Context, *http.Client, string, string, string) (sso.Result, error) {
		return sso.Result{StartURLs: map[sso.Periodo]string{sso.PeriodoVerano: veranoStartURL}}, nil
	}
	var fetchedFrom string
	runtime.turnosFetcher = func(_ context.Context, creds credentialcrypto.Credentials) ([]string, error) {
		fetchedFrom = creds.UADEStartURL
		return []string{"MAÑANA", "NOCHE"}, nil
	}

	got, err := runtime.TurnosDisponibles(context.Background(), account, "verano")

	if err != nil {
		t.Fatal(err)
	}
	if fetchedFrom != veranoStartURL {
		t.Fatalf("turnos read from %q, want the summer listing %q", fetchedFrom, veranoStartURL)
	}
	if len(got) != 2 || got[0] != "MAÑANA" {
		t.Fatalf("turnos = %v", got)
	}
}

func TestTurnosDisponiblesReportsAClosedListing(t *testing.T) {
	db := newTestRuntimeDB(t)
	const account = "user-turnos-closed"
	seedRuntimeAccount(t, db, account, "u", "p", validStartURL)
	runtime, err := NewRuntime(context.Background(), db, testMasterKey, "", "https://inscripciones.uade.edu.ar/", time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	runtime.relink = func(context.Context, *http.Client, string, string, string) (sso.Result, error) {
		return sso.Result{StartURLs: map[sso.Periodo]string{sso.PeriodoCuatrimestre: validStartURL}}, nil
	}
	runtime.turnosFetcher = func(context.Context, credentialcrypto.Credentials) ([]string, error) {
		t.Fatal("fetched turnos from a listing that is not open")
		return nil, nil
	}

	if _, err := runtime.TurnosDisponibles(context.Background(), account, "verano"); !errors.Is(err, sso.ErrPeriodClosed) {
		t.Fatalf("err = %v, want ErrPeriodClosed", err)
	}
}

const mriLinkForTest = "https://inscripcionespia.uade.edu.ar/InscripcionClaseBuscar.aspx?param=mri"

// The bug behind "El turno Noche no existe en el listado de Cuatrimestre.
// Turnos disponibles: INTENSIVO": the regular-term slot held a link that
// actually opened the MRI listing, and nothing ever replaced it because it
// was well-formed. A successful relink is the truth about what is open, so
// it also clears the listings the portal no longer offers.
func TestRelinkClearsListingsThePortalNoLongerOffers(t *testing.T) {
	db := newTestRuntimeDB(t)
	const account = "user-stale-slot"
	seedRuntimeAccount(t, db, account, "u", "p", validStartURL) // regular-term slot, really MRI
	runtime, err := NewRuntime(context.Background(), db, testMasterKey, "", "https://inscripciones.uade.edu.ar/", time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	runtime.relink = func(context.Context, *http.Client, string, string, string) (sso.Result, error) {
		return sso.Result{StartURLs: map[sso.Periodo]string{sso.PeriodoMRI: mriLinkForTest, sso.PeriodoVerano: veranoStartURL}}, nil
	}

	open, err := runtime.RefreshListings(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}

	stored := storedCredentials(t, db, account)
	if stored.UADEStartURL != "" {
		t.Fatalf("regular-term slot = %q, want it cleared: the portal offers no regular-term listing", stored.UADEStartURL)
	}
	if stored.UADEStartURLMRI != mriLinkForTest || stored.UADEStartURLVerano != veranoStartURL {
		t.Fatalf("stored mri=%q verano=%q", stored.UADEStartURLMRI, stored.UADEStartURLVerano)
	}
	if len(open) != 2 || open[0] != sso.PeriodoVerano || open[1] != sso.PeriodoMRI {
		t.Fatalf("open listings = %v, want [verano mri]", open)
	}
}

// Accounts on MFA cannot relink and work on a manually pasted link. A /buscar
// probe must leave them exactly as they were: no pause, no cleared links.
func TestRefreshListingsLeavesMFAAccountsAlone(t *testing.T) {
	db := newTestRuntimeDB(t)
	const account = "user-mfa"
	seedRuntimeAccount(t, db, account, "u", "p", validStartURL)
	runtime, err := NewRuntime(context.Background(), db, testMasterKey, "", "https://inscripciones.uade.edu.ar/", time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	runtime.relink = func(context.Context, *http.Client, string, string, string) (sso.Result, error) {
		return sso.Result{Manual: true}, sso.ErrMFARequired
	}

	if _, err := runtime.RefreshListings(context.Background(), account); !errors.Is(err, sso.ErrMFARequired) {
		t.Fatalf("err = %v, want ErrMFARequired reported", err)
	}

	var reason sql.NullString
	_ = db.QueryRow(`SELECT pause_reason FROM users WHERE discord_user_id=?`, account).Scan(&reason)
	if reason.Valid && reason.String != "" {
		t.Fatalf("pause_reason = %q, want untouched", reason.String)
	}
	if stored := storedCredentials(t, db, account); stored.UADEStartURL != validStartURL {
		t.Fatalf("manual link = %q, want untouched", stored.UADEStartURL)
	}
}
