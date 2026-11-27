package discordhttp

import (
	"context"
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
	options := []map[string]any{{"name": "cod_materia", "value": "3.4.077"}, {"name": "turno", "value": "Noche"}, {"name": "ofrecimiento", "value": "curricular"}, {"name": "dias", "value": "LU,MA"}, {"name": "periodo", "value": "verano"}}
	out := dispatchJSON(t, d, command("verano-owner", "buscar", "0", options))
	if gotPeriodo != "verano" {
		t.Fatalf("ResolveMateria periodo = %q, want verano", gotPeriodo)
	}
	if !strings.Contains(responseContent(out), "**Periodo:** Verano") {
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
	options := []map[string]any{{"name": "cod_materia", "value": "3.4.077"}, {"name": "turno", "value": "Noche"}, {"name": "ofrecimiento", "value": "curricular"}, {"name": "dias", "value": "LU"}, {"name": "periodo", "value": "verano"}}
	out := dispatchJSON(t, d, command("closed-owner", "buscar", "0", options))
	if !strings.Contains(responseContent(out), "inscripción de Verano") {
		t.Fatalf("response = %q", responseContent(out))
	}
}

func buscarIn(user, code, periodo string) map[string]any {
	options := []map[string]any{{"name": "cod_materia", "value": code}, {"name": "turno", "value": "Noche"}, {"name": "ofrecimiento", "value": "curricular"}, {"name": "dias", "value": "LU"}}
	if periodo != "" {
		options = append(options, map[string]any{"name": "periodo", "value": periodo})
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

func TestBuscarOffersTheThreeListings(t *testing.T) {
	var periodo commandOption
	for _, c := range GlobalCommands() {
		if c.Name != "buscar" {
			continue
		}
		for _, o := range c.Options {
			if o["name"] == "periodo" {
				periodo = o
			}
		}
	}
	choices, _ := periodo["choices"].([]map[string]string)
	values := []string{}
	for _, c := range choices {
		values = append(values, c["value"])
	}
	if strings.Join(values, ",") != "cuatrimestre,verano,mri" {
		t.Fatalf("periodo choices = %v, want cuatrimestre, verano, mri", values)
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
	if !strings.Contains(responseContent(out), "**Periodo:** MRI") {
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
