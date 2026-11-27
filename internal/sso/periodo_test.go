package sso

import (
	"testing"
)

func asignaturasPanelHTML(label, link string) string {
	anchor := ""
	if link != "" {
		anchor = `<a class="inscribite" data-tipolink="InscripcionAsignatura" data-linkid="` + link + `">¡INSCRIBITE!</a>`
	}
	return `<div class="panel panel-primary"><div class="panel-heading"><span class="lbl-inscripciones">` + label + `</span></div>` + anchor + `</div>`
}

const (
	cuatriLink = "https://inscripcionespia.uade.edu.ar/x?param=cuatri"
	veranoLink = "https://inscripcionespia.uade.edu.ar/x?param=verano"
	mriLink    = "https://inscripcionespia.uade.edu.ar/x?param=mri"
)

func TestExtractStartURLsSplitsPeriods(t *testing.T) {
	html := `<html><body>` +
		asignaturasPanelHTML("Cursos Regulares Intensivos (MRI) 2do Cuatrimestre 2026", mriLink) +
		asignaturasPanelHTML("Asignaturas Verano 2027", veranoLink) +
		asignaturasPanelHTML("Asignaturas 1er Cuatrimestre 2027", cuatriLink) +
		`</body></html>`
	got, err := extractStartURLs(html)
	if err != nil {
		t.Fatal(err)
	}
	if got[PeriodoCuatrimestre] != cuatriLink || got[PeriodoVerano] != veranoLink {
		t.Fatalf("got %v", got)
	}
}

func TestExtractStartURLsOnlyVerano(t *testing.T) {
	html := `<html><body>` +
		asignaturasPanelHTML("Cursos Regulares Intensivos (MRI) 2do Cuatrimestre 2026", mriLink) +
		asignaturasPanelHTML("Asignaturas 1er Cuatrimestre 2027", "") +
		asignaturasPanelHTML("Asignaturas Verano 2027", veranoLink) +
		`</body></html>`
	got, err := extractStartURLs(html)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[PeriodoCuatrimestre]; ok || got[PeriodoVerano] != veranoLink {
		t.Fatalf("got %v", got)
	}
	r := Result{StartURL: got[PeriodoCuatrimestre], StartURLs: got}
	if r.For(PeriodoCuatrimestre) != "" || r.For(PeriodoVerano) != veranoLink {
		t.Fatalf("Result.For mismatch: %+v", r)
	}
}

// Enrollment counts as closed only when no period's Asignaturas panel has a
// link.
func TestEnrollmentClosedNeedsEveryPeriodEmpty(t *testing.T) {
	allEmpty := asignaturasPanelHTML("Asignaturas 1er Cuatrimestre 2027", "") + asignaturasPanelHTML("Asignaturas Verano 2027", "")
	if !EnrollmentClosed(newInvalidStartURLError("https://inscripciones.uade.edu.ar/", allEmpty)) {
		t.Fatal("want closed when every Asignaturas panel is empty")
	}
	veranoOpen := asignaturasPanelHTML("Asignaturas 1er Cuatrimestre 2027", "") + asignaturasPanelHTML("Asignaturas Verano 2027", veranoLink)
	if EnrollmentClosed(newInvalidStartURLError("https://inscripciones.uade.edu.ar/", veranoOpen)) {
		t.Fatal("want not closed while the summer panel has a link")
	}
}

func TestParsePeriodo(t *testing.T) {
	cases := map[string]Periodo{"": PeriodoCuatrimestre, "cuatrimestre": PeriodoCuatrimestre, "verano": PeriodoVerano, " Verano ": PeriodoVerano, "x": PeriodoCuatrimestre}
	for in, want := range cases {
		if got := ParsePeriodo(in); got != want {
			t.Fatalf("ParsePeriodo(%q) = %q, want %q", in, got, want)
		}
	}
}

// The MRI listing is searchable on its own, and its link never stands in for
// the regular term's -- the original MRI production bug, now prevented by
// classification instead of exclusion.
func TestMRIPanelIsItsOwnListing(t *testing.T) {
	html := `<html><body>` +
		asignaturasPanelHTML("Cursos Regulares Intensivos (MRI) 2do Cuatrimestre 2026", mriLink) +
		asignaturasPanelHTML("Asignaturas 2do Cuatrimestre 2026", cuatriLink) +
		`</body></html>`

	got, err := extractStartURLs(html)
	if err != nil {
		t.Fatal(err)
	}
	if got[PeriodoMRI] != mriLink {
		t.Fatalf("MRI listing = %q, want %q", got[PeriodoMRI], mriLink)
	}
	if got[PeriodoCuatrimestre] != cuatriLink {
		t.Fatalf("regular term = %q, want %q (never the MRI link)", got[PeriodoCuatrimestre], cuatriLink)
	}
}

// Panels that are not enrollment listings stay out, whatever their links.
func TestChangesAndDropsPanelIsNotAListing(t *testing.T) {
	html := `<html><body>` +
		asignaturasPanelHTML("Cambios/Bajas 2do Cuatrimestre 2026", "https://inscripcionespia.uade.edu.ar/x?param=bajas") +
		`</body></html>`
	if got, err := extractStartURLs(html); err == nil {
		t.Fatalf("Cambios/Bajas panel produced %v", got)
	}
}

func TestParsePeriodoKnowsMRI(t *testing.T) {
	for raw, want := range map[string]Periodo{"mri": PeriodoMRI, " MRI ": PeriodoMRI, "verano": PeriodoVerano, "": PeriodoCuatrimestre} {
		if got := ParsePeriodo(raw); got != want {
			t.Fatalf("ParsePeriodo(%q) = %q, want %q", raw, got, want)
		}
	}
	if PeriodoMRI.Label() != "MRI" {
		t.Fatalf("label = %q", PeriodoMRI.Label())
	}
}
