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
	// extractStartURL keeps returning the regular term even when the summer
	// panel comes first.
	if single, _ := extractStartURL(html); single != cuatriLink {
		t.Fatalf("extractStartURL = %q, want %q", single, cuatriLink)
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
