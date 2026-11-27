package discordhttp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Ogstra/uade-bot/internal/sso"
)

func TestBuscarVeranoStoresPeriodoAndResolvesInVeranoCatalog(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "verano-owner", "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	var gotPeriodo string
	d.ResolveMateria = func(_ context.Context, _ string, _ string, periodo string) (string, error) {
		gotPeriodo = periodo
		return "PROGRAMACION III", nil
	}
	options := []map[string]any{{"name": "cod_materia", "value": "3.4.077"}, {"name": "turno", "value": "Noche"}, {"name": "ofrecimiento", "value": "curricular"}, {"name": "dias", "value": "LU,MA"}, {"name": "listado", "value": "verano"}}
	out := dispatchJSON(t, d, command("verano-owner", "buscar", "0", options))
	if gotPeriodo != "verano" {
		t.Fatalf("ResolveMateria periodo = %q, want verano", gotPeriodo)
	}
	if !strings.Contains(responseContent(out), "**Listado:** Verano") {
		t.Fatalf("summary without periodo: %q", responseContent(out))
	}
	var raw string
	if err := d.DB.QueryRow(`SELECT filtros_json FROM jobs WHERE discord_user_id=?`, "verano-owner").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if parseJobFilters(raw).Periodo != "verano" {
		t.Fatalf("filtros_json = %s, want periodo verano", raw)
	}
}

func TestBuscarWithoutPeriodoDefaultsToCuatrimestre(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "cuatri-owner", "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	var gotPeriodo string
	d.ResolveMateria = func(_ context.Context, _ string, _ string, periodo string) (string, error) {
		gotPeriodo = periodo
		return "ALGEBRA", nil
	}
	options := []map[string]any{{"name": "cod_materia", "value": "3.1.050"}, {"name": "turno", "value": "Noche"}, {"name": "ofrecimiento", "value": "curricular"}, {"name": "dias", "value": "LU"}}
	dispatchJSON(t, d, command("cuatri-owner", "buscar", "0", options))
	if gotPeriodo != string(sso.PeriodoCuatrimestre) {
		t.Fatalf("ResolveMateria periodo = %q, want cuatrimestre", gotPeriodo)
	}
}

func TestBuscarVeranoClosedSaysSo(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "closed-owner", "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	d.ResolveMateria = func(context.Context, string, string, string) (string, error) {
		return "", sso.ErrPeriodClosed
	}
	options := []map[string]any{{"name": "cod_materia", "value": "3.4.077"}, {"name": "turno", "value": "Noche"}, {"name": "ofrecimiento", "value": "curricular"}, {"name": "dias", "value": "LU"}, {"name": "listado", "value": "verano"}}
	out := dispatchJSON(t, d, command("closed-owner", "buscar", "0", options))
	if !strings.Contains(responseContent(out), "inscripción de Verano") {
		t.Fatalf("response = %q", responseContent(out))
	}
}

func buscarIn(user, code, periodo string) map[string]any {
	options := []map[string]any{{"name": "cod_materia", "value": code}, {"name": "turno", "value": "Noche"}, {"name": "ofrecimiento", "value": "curricular"}, {"name": "dias", "value": "LU"}}
	if periodo != "" {
		options = append(options, map[string]any{"name": "listado", "value": periodo})
	}
	return command(user, "buscar", "0", options)
}

// A materia can be searched in both periods at once. Before, the second one
// was refused as "already monitored" while pointing at the other period's
// search, so the user believed they had both.
func TestBuscarAllowsTheSameMateriaInEachPeriod(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "both-owner", "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	d.ResolveMateria = func(context.Context, string, string, string) (string, error) { return "ALGEBRA", nil }

	dispatchJSON(t, d, buscarIn("both-owner", "3.1.050", ""))
	out := dispatchJSON(t, d, buscarIn("both-owner", "3.1.050", "verano"))

	if strings.Contains(responseContent(out), "ya está siendo monitoreada") {
		t.Fatalf("summer search refused as a duplicate of the regular-term one: %q", responseContent(out))
	}
	var periodos []string
	rows, err := d.DB.Query(`SELECT periodo FROM jobs WHERE discord_user_id=? ORDER BY id`, "both-owner")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		_ = rows.Scan(&p)
		periodos = append(periodos, p)
	}
	if strings.Join(periodos, ",") != "cuatrimestre,verano" {
		t.Fatalf("stored periods = %v, want [cuatrimestre verano]", periodos)
	}
}

// Within one period a repeat is still a duplicate, and the message names the
// period so it is clear which search already exists.
func TestBuscarDuplicateWithinAPeriodNamesThePeriod(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "dup-owner", "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	d.ResolveMateria = func(context.Context, string, string, string) (string, error) { return "ALGEBRA", nil }

	dispatchJSON(t, d, buscarIn("dup-owner", "3.1.050", "verano"))
	out := dispatchJSON(t, d, buscarIn("dup-owner", "3.1.050", "verano"))

	text := responseContent(out)
	if !strings.Contains(text, "ya está siendo monitoreada") || !strings.Contains(text, "Verano") {
		t.Fatalf("response = %q, want a duplicate message naming Verano", text)
	}
}

// The materias cache maps a code to its name, which is the same in every
// period -- but being offered is not. A code cached from a regular-term
// search must still be checked against the summer catalog, or a summer
// search for a materia not taught in summer is created and then fails
// silently on every poll.
func TestCachedMateriaIsStillValidatedAgainstTheSummerCatalog(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "cache-owner", "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	if _, err := d.DB.Exec(`INSERT INTO materias(codigo,nombre,updated_at) VALUES('3.1.050','ALGEBRA',1)`); err != nil {
		t.Fatal(err)
	}
	var asked []string
	d.ResolveMateria = func(_ context.Context, _, _, periodo string) (string, error) {
		asked = append(asked, periodo)
		return "", sso.ErrPeriodClosed
	}

	out := dispatchJSON(t, d, buscarIn("cache-owner", "3.1.050", "verano"))

	if len(asked) != 1 || asked[0] != "verano" {
		t.Fatalf("summer catalog lookups = %v, want one for verano despite the cache", asked)
	}
	if !strings.Contains(responseContent(out), "inscripción de Verano") {
		t.Fatalf("response = %q, want the closed-summer warning", responseContent(out))
	}
	var n int
	_ = d.DB.QueryRow(`SELECT COUNT(*) FROM jobs WHERE discord_user_id=?`, "cache-owner").Scan(&n)
	if n != 0 {
		t.Fatalf("%d searches created for a materia the summer catalog did not confirm", n)
	}
}

// The regular term keeps using the cache: that behavior is unchanged.
func TestCachedMateriaSkipsTheLookupForTheRegularTerm(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "cache-cuatri", "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	if _, err := d.DB.Exec(`INSERT INTO materias(codigo,nombre,updated_at) VALUES('3.1.050','ALGEBRA',1)`); err != nil {
		t.Fatal(err)
	}
	called := false
	d.ResolveMateria = func(context.Context, string, string, string) (string, error) { called = true; return "ALGEBRA", nil }

	dispatchJSON(t, d, buscarIn("cache-cuatri", "3.1.050", ""))

	if called {
		t.Fatal("regular-term search bypassed the cache")
	}
}

func manualLinksSubmit(user, cuatri, verano string) map[string]any {
	field := func(id, value string) any {
		return map[string]any{"components": []any{map[string]any{"custom_id": id, "value": value}}}
	}
	return map[string]any{"type": 5, "member": map[string]any{"user": map[string]any{"id": user}}, "data": map[string]any{
		"custom_id":  "sso_manual_link",
		"components": []any{field("start_url", cuatri), field("start_url_verano", verano)},
	}}
}

const (
	oldCuatriLink = "https://inscripcionespia.uade.edu.ar/x?param=old-cuatri"
	newVeranoLink = "https://inscripcionespia.uade.edu.ar/x?param=new-verano"
)

// Pasting only the summer link stores it as the summer link and leaves the
// regular-term one exactly as it was.
func TestManualSummerLinkLeavesTheRegularTermLinkAlone(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "m1", "user", "pass", oldCuatriLink)

	out := dispatchJSON(t, d, manualLinksSubmit("m1", "", newVeranoLink))

	if strings.Contains(responseContent(out), "no parece válido") {
		t.Fatalf("summer-only submission rejected: %q", responseContent(out))
	}
	creds, err := d.readCredentials(context.Background(), "m1")
	if err != nil {
		t.Fatal(err)
	}
	if creds.UADEStartURLVerano != newVeranoLink {
		t.Fatalf("summer link = %q, want %q", creds.UADEStartURLVerano, newVeranoLink)
	}
	if creds.UADEStartURL != oldCuatriLink {
		t.Fatalf("regular-term link = %q, want it untouched", creds.UADEStartURL)
	}
}

// Both fields empty, or an invalid summer link next to a valid regular-term
// one, persists nothing: a half-applied submission would be worse than none.
func TestManualLinksRejectEmptyOrPartlyInvalidSubmissions(t *testing.T) {
	for name, submission := range map[string][2]string{
		"both empty":            {"", ""},
		"bad summer, good term": {"https://inscripcionespia.uade.edu.ar/x?param=fine", "http://otrohost.com/x?param=v"},
	} {
		t.Run(name, func(t *testing.T) {
			d := testDispatcher(t)
			seedCredentials(t, d, "m2", "user", "pass", oldCuatriLink)

			out := dispatchJSON(t, d, manualLinksSubmit("m2", submission[0], submission[1]))

			if !strings.Contains(responseContent(out), "no parece válido") {
				t.Fatalf("response = %q, want a rejection", responseContent(out))
			}
			creds, _ := d.readCredentials(context.Background(), "m2")
			if creds.UADEStartURL != oldCuatriLink || creds.UADEStartURLVerano != "" {
				t.Fatalf("credentials changed after a rejected submission: %+v", creds)
			}
		})
	}
}

// Which form to search is the one choice that silently changes everything,
// so it is required: an optional one hides behind "more options" in Discord
// and quietly defaulted to the regular term for someone who meant summer.
func TestBuscarRequiresTheListingUpFront(t *testing.T) {
	var options []commandOption
	for _, c := range GlobalCommands() {
		if c.Name == "buscar" {
			options = c.Options
		}
	}
	seenOptional := false
	var listado commandOption
	for _, o := range options {
		required, _ := o["required"].(bool)
		if !required {
			seenOptional = true
		} else if seenOptional {
			t.Fatalf("required option %v after an optional one: Discord rejects that", o["name"])
		}
		if o["name"] == "listado" {
			listado = o
		}
	}
	if listado == nil || listado["required"] != true {
		t.Fatalf("listado option = %v, want required", listado)
	}
	choices, _ := listado["choices"].([]map[string]string)
	values := []string{}
	for _, c := range choices {
		values = append(values, c["value"])
	}
	if strings.Join(values, ",") != "cuatrimestre,verano,mri" {
		t.Fatalf("listado choices = %v, want cuatrimestre, verano, mri", values)
	}
}

func TestBuscarMRIStoresTheListingAndResolvesInItsCatalog(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "mri-owner", "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	var gotPeriodo string
	d.ResolveMateria = func(_ context.Context, _, _, periodo string) (string, error) {
		gotPeriodo = periodo
		return "FISICA I", nil
	}

	out := dispatchJSON(t, d, buscarIn("mri-owner", "3.1.060", "mri"))

	if gotPeriodo != "mri" {
		t.Fatalf("catalog lookup periodo = %q, want mri", gotPeriodo)
	}
	if !strings.Contains(responseContent(out), "**Listado:** MRI") {
		t.Fatalf("summary = %q", responseContent(out))
	}
	var stored string
	if err := d.DB.QueryRow(`SELECT periodo FROM jobs WHERE discord_user_id=?`, "mri-owner").Scan(&stored); err != nil || stored != "mri" {
		t.Fatalf("stored periodo = %q, %v", stored, err)
	}
}

func TestJobChoiceLabelNamesNonRegularListings(t *testing.T) {
	for periodo, want := range map[string]string{"mri": "(MRI)", "verano": "(Verano)"} {
		label := formatJobChoiceLabel("x", jobFilters{MateriaCodigo: "3.1.060", Turno: "Noche", Dias: []string{"LU"}, Periodo: periodo}, "")
		if !strings.Contains(label, want) {
			t.Fatalf("%s label = %q, want it to contain %q", periodo, label, want)
		}
	}
}

func manualMRISubmit(user, link string) map[string]any {
	field := func(id, value string) any {
		return map[string]any{"components": []any{map[string]any{"custom_id": id, "value": value}}}
	}
	return map[string]any{"type": 5, "member": map[string]any{"user": map[string]any{"id": user}}, "data": map[string]any{
		"custom_id":  "sso_manual_link",
		"components": []any{field("start_url", ""), field("start_url_verano", ""), field("start_url_mri", link)},
	}}
}

func TestManualMRILinkIsStoredAsTheMRILink(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "m3", "user", "pass", oldCuatriLink)
	const mriLink = "https://inscripcionespia.uade.edu.ar/x?param=new-mri"

	out := dispatchJSON(t, d, manualMRISubmit("m3", mriLink))

	if strings.Contains(responseContent(out), "no parece válido") {
		t.Fatalf("MRI-only submission rejected: %q", responseContent(out))
	}
	creds, _ := d.readCredentials(context.Background(), "m3")
	if creds.UADEStartURLMRI != mriLink || creds.UADEStartURL != oldCuatriLink {
		t.Fatalf("mri=%q cuatri=%q", creds.UADEStartURLMRI, creds.UADEStartURL)
	}
}

func turnosDispatcher(t *testing.T, user string, turnos []string, err error) (CommandDispatcher, *int) {
	t.Helper()
	d := testDispatcher(t)
	seedCredentials(t, d, user, "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	resolved := 0
	d.ResolveMateria = func(context.Context, string, string, string) (string, error) { resolved++; return "ALGEBRA", nil }
	d.TurnosDisponibles = func(context.Context, string, string) ([]string, error) { return turnos, err }
	return d, &resolved
}

func jobCount(t *testing.T, d CommandDispatcher, user string) int {
	t.Helper()
	var n int
	if err := d.DB.QueryRow(`SELECT COUNT(*) FROM jobs WHERE discord_user_id=?`, user).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A turno the listing does not offer is refused up front, naming the ones it
// does. Before, the search was created and failed silently on every poll.
func TestBuscarRefusesATurnoTheListingDoesNotOffer(t *testing.T) {
	d, resolved := turnosDispatcher(t, "t1", []string{"MAÑANA", "NOCHE"}, nil)
	options := []map[string]any{{"name": "cod_materia", "value": "3.1.050"}, {"name": "turno", "value": "Intensivo"}, {"name": "ofrecimiento", "value": "curricular"}, {"name": "dias", "value": "LU"}, {"name": "listado", "value": "verano"}}

	text := responseContent(dispatchJSON(t, d, command("t1", "buscar", "0", options)))

	for _, want := range []string{"Intensivo", "Verano", "MAÑANA", "NOCHE"} {
		if !strings.Contains(text, want) {
			t.Fatalf("reply %q does not mention %q", text, want)
		}
	}
	if jobCount(t, d, "t1") != 0 {
		t.Fatal("search created with a turno the listing does not offer")
	}
	if *resolved != 0 {
		t.Fatal("looked the materia up for a search that is refused anyway")
	}
}

// Accepted the way the search form will select it: "Noche" is NOCHE.
func TestBuscarAcceptsAnOfferedTurnoRegardlessOfCase(t *testing.T) {
	d, _ := turnosDispatcher(t, "t2", []string{"MAÑANA", "NOCHE"}, nil)

	dispatchJSON(t, d, buscarIn("t2", "3.1.050", "verano")) // turno Noche

	if jobCount(t, d, "t2") != 1 {
		t.Fatal("offered turno refused")
	}
}

func TestBuscarReportsAClosedListingWhenCheckingTurnos(t *testing.T) {
	d, _ := turnosDispatcher(t, "t3", nil, sso.ErrPeriodClosed)

	text := responseContent(dispatchJSON(t, d, buscarIn("t3", "3.1.050", "mri")))

	if !strings.Contains(text, "inscripción de MRI") || jobCount(t, d, "t3") != 0 {
		t.Fatalf("reply = %q jobs = %d, want the closed-listing warning and no search", text, jobCount(t, d, "t3"))
	}
}

// Not being able to check is not the same as the turno not existing: a
// network failure or a form that did not render must not block the search.
func TestBuscarDoesNotBlockWhenTurnosCannotBeChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		turnos []string
		err    error
	}{
		"network failure":   {nil, errors.New("dial tcp: timeout")},
		"form not rendered": {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			d, _ := turnosDispatcher(t, "t4", tc.turnos, tc.err)
			dispatchJSON(t, d, buscarIn("t4", "3.1.050", "verano"))
			if jobCount(t, d, "t4") != 1 {
				t.Fatal("search blocked because turnos could not be checked")
			}
		})
	}
}

func buscarSinDias(user, dias string, withDias bool) map[string]any {
	options := []map[string]any{{"name": "cod_materia", "value": "3.1.050"}, {"name": "turno", "value": "Noche"}, {"name": "ofrecimiento", "value": "curricular"}}
	if withDias {
		options = append(options, map[string]any{"name": "dias", "value": dias})
	}
	return command(user, "buscar", "0", options)
}

// Leaving days out searches every day the listing offers; it is stored as
// "no day filter" and resolved against each listing's own form at search time.
func TestBuscarWithoutDaysSearchesEveryDay(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "dias-owner", "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	d.ResolveMateria = func(context.Context, string, string, string) (string, error) { return "ALGEBRA", nil }

	out := dispatchJSON(t, d, buscarSinDias("dias-owner", "", false))

	if !strings.Contains(responseContent(out), "Todos") {
		t.Fatalf("summary = %q, want it to say every day", responseContent(out))
	}
	var raw string
	if err := d.DB.QueryRow(`SELECT filtros_json FROM jobs WHERE discord_user_id=?`, "dias-owner").Scan(&raw); err != nil {
		t.Fatalf("search not created: %v", err)
	}
	if got := parseJobFilters(raw).Dias; len(got) != 0 {
		t.Fatalf("stored days = %v, want none (every day, resolved per listing)", got)
	}
}

// Writing something that is not a day is still a mistake, not "every day".
func TestBuscarRejectsDaysThatAreNotDays(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "dias-bad", "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	d.ResolveMateria = func(context.Context, string, string, string) (string, error) { return "ALGEBRA", nil }

	out := dispatchJSON(t, d, buscarSinDias("dias-bad", "XX,YY", true))

	if !strings.Contains(responseContent(out), "LU, MA, MI") || jobCount(t, d, "dias-bad") != 0 {
		t.Fatalf("reply = %q jobs = %d, want a refusal", responseContent(out), jobCount(t, d, "dias-bad"))
	}
}

func TestBuscarDaysOptionIsOptional(t *testing.T) {
	for _, c := range GlobalCommands() {
		if c.Name != "buscar" {
			continue
		}
		for _, o := range c.Options {
			if o["name"] == "dias" && o["required"] != false {
				t.Fatalf("dias required = %v, want optional", o["required"])
			}
		}
	}
}

func refreshing(t *testing.T, user string, open []sso.Periodo, err error) (CommandDispatcher, *int) {
	t.Helper()
	d := testDispatcher(t)
	seedCredentials(t, d, user, "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	lookups := 0
	d.ResolveMateria = func(context.Context, string, string, string) (string, error) { lookups++; return "ALGEBRA", nil }
	d.RefreshListings = func(context.Context, string) ([]sso.Periodo, error) { return open, err }
	return d, &lookups
}

// What happened to the user: the regular term is closed, MRI and summer are
// open. The answer must say so -- and name what is open -- instead of reading
// another listing's form and reporting a valid materia as invalid.
func TestBuscarNamesTheOpenListingsWhenTheRequestedOneIsClosed(t *testing.T) {
	d, lookups := refreshing(t, "r1", []sso.Periodo{sso.PeriodoVerano, sso.PeriodoMRI}, nil)

	text := responseContent(dispatchJSON(t, d, buscarIn("r1", "3.1.050", "")))

	for _, want := range []string{"Cuatrimestre", "Verano", "MRI"} {
		if !strings.Contains(text, want) {
			t.Fatalf("reply %q does not mention %q", text, want)
		}
	}
	if *lookups != 0 || jobCount(t, d, "r1") != 0 {
		t.Fatalf("lookups=%d jobs=%d, want neither for a closed listing", *lookups, jobCount(t, d, "r1"))
	}
}

func TestBuscarReportsEverythingClosed(t *testing.T) {
	d, _ := refreshing(t, "r2", nil, sso.ErrEnrollmentClosed)

	text := responseContent(dispatchJSON(t, d, buscarIn("r2", "3.1.050", "verano")))

	if !strings.Contains(text, "ningún listado") || jobCount(t, d, "r2") != 0 {
		t.Fatalf("reply = %q", text)
	}
}

func TestBuscarReportsRejectedCredentials(t *testing.T) {
	d, _ := refreshing(t, "r3", nil, sso.ErrInvalidCredentials)

	text := responseContent(dispatchJSON(t, d, buscarIn("r3", "3.1.050", "verano")))

	if !strings.Contains(text, "/credenciales") || jobCount(t, d, "r3") != 0 {
		t.Fatalf("reply = %q", text)
	}
}

// MFA accounts cannot relink; they keep working on their stored links.
func TestBuscarFallsBackToStoredLinksWhenTheRelinkCannotRun(t *testing.T) {
	d, _ := refreshing(t, "r4", nil, sso.ErrMFARequired)

	dispatchJSON(t, d, buscarIn("r4", "3.1.050", "verano"))

	if jobCount(t, d, "r4") != 1 {
		t.Fatal("search refused because the relink could not run")
	}
}

// The slow part (relink + portal lookups) runs deferred: the first answer is
// the "thinking" placeholder, within Discord's deadline.
func TestBuscarDefersTheSlowPart(t *testing.T) {
	d, _ := refreshing(t, "r5", []sso.Periodo{sso.PeriodoVerano}, nil)
	body, _ := json.Marshal(buscarIn("r5", "3.1.050", "verano"))

	out, err := d.Dispatch(context.Background(), body)

	if err != nil {
		t.Fatal(err)
	}
	if out.Type != 5 || out.Deferred == nil {
		t.Fatalf("type=%d deferred=%v, want a deferred placeholder", out.Type, out.Deferred != nil)
	}
}

// Without credentials the modal still opens directly: a modal cannot follow a
// deferred answer, so this path must stay immediate.
func TestBuscarWithoutCredentialsStillOpensTheModalImmediately(t *testing.T) {
	d := testDispatcher(t)
	body, _ := json.Marshal(buscarIn("no-creds", "3.1.050", ""))

	out, err := d.Dispatch(context.Background(), body)

	if err != nil || out.Type != 9 || out.Deferred != nil {
		t.Fatalf("type=%d deferred=%v err=%v, want the credentials modal right away", out.Type, out.Deferred != nil, err)
	}
}

// A client with the previous command definition cached sends "periodo".
func TestBuscarStillUnderstandsTheOldOptionName(t *testing.T) {
	d := testDispatcher(t)
	seedCredentials(t, d, "legacy-opt", "u", "p", "https://inscripcionespia.uade.edu.ar/x?param=v")
	var got string
	d.ResolveMateria = func(_ context.Context, _, _, periodo string) (string, error) { got = periodo; return "ALGEBRA", nil }
	options := []map[string]any{{"name": "cod_materia", "value": "3.1.050"}, {"name": "turno", "value": "Noche"}, {"name": "ofrecimiento", "value": "curricular"}, {"name": "periodo", "value": "verano"}}

	dispatchJSON(t, d, command("legacy-opt", "buscar", "0", options))

	if got != "verano" {
		t.Fatalf("listing = %q, want verano from the old option name", got)
	}
}
