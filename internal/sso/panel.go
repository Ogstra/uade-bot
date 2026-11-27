package sso

// This file ports a real production bug fix from the bot's earlier Node
// implementation: scope the InscripcionAsignatura link to the Asignaturas
// panel by its heading text, confirmed live on 2026-07-12 against a panel
// labeled "Asignaturas 2do Cuatrimestre 2026". The selector and regex logic
// are carried over from that fix, not reinvented.
//
// data-tipolink="InscripcionAsignatura" is NOT unique to the real
// "Asignaturas" listing -- UADE's MRI (Cursos Regulares Intensivos) listing
// carries the exact same data-tipolink value, and its panel sits EARLIER in
// the DOM, so a search unscoped by panel silently selects MRI's link instead
// of the correct one. The only thing that actually distinguishes the two is
// the panel's own heading text (.lbl-inscripciones), e.g. "Asignaturas 2do
// Cuatrimestre 2026" vs "Cursos Regulares Intensivos (MRI) 1er Cuatrimestre
// 2026". This was the root cause of a real production incident in Node
// (auto-obtained start URL landing on the wrong materias catalog,
// form_drive_failed with unrelated checkboxes) while manually-copied links
// always worked -- the Go port (03.3-14) replicated the exact same bug
// because its reference source (explore-sso-flow.js) predates the Node fix.

import (
	"regexp"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

const (
	asignaturasPanelSelector          = ".panel.panel-primary"
	asignaturasLabelSelector          = ".lbl-inscripciones"
	inscripcionAsignaturaLinkSelector = `a.inscribite[data-tipolink="InscripcionAsignatura"]`
)

// asignaturasLabelPattern matches "Asignaturas 2do Cuatrimestre 2026" and
// "Asignaturas Verano 2027" -- same pattern the Node predecessor used
// (getByText(/^Asignaturas/i)).
var asignaturasLabelPattern = regexp.MustCompile(`(?i)^Asignaturas`)

// mriLabelPattern matches the intensive-courses listing, e.g. "Cursos
// Regulares Intensivos (MRI) 2do Cuatrimestre 2026".
var mriLabelPattern = regexp.MustCompile(`(?i)^Cursos\s+Regulares\s+Intensivos|\(MRI\)`)

// Periodo names which enrollment listing a search targets. UADE shows one
// panel per open listing -- "Asignaturas 2do Cuatrimestre 2026" for the
// regular term, "Asignaturas Verano 2027" for the summer courses and "Cursos
// Regulares Intensivos (MRI) 2do Cuatrimestre 2026" for the intensive ones --
// and each panel carries its own start URL. The Período control inside the
// enrollment form is disabled, so the only way to search a given listing is
// to start from that listing's link.
type Periodo string

const (
	PeriodoCuatrimestre Periodo = "cuatrimestre"
	PeriodoVerano       Periodo = "verano"
	PeriodoMRI          Periodo = "mri"
)

// Periodos lists every listing, in the order they are persisted.
var Periodos = []Periodo{PeriodoCuatrimestre, PeriodoVerano, PeriodoMRI}

// ParsePeriodo maps a stored or user-supplied value to a Periodo. Anything
// unrecognized (including the empty value of searches created before
// listings existed) is the regular term.
func ParsePeriodo(raw string) Periodo {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(PeriodoVerano):
		return PeriodoVerano
	case string(PeriodoMRI):
		return PeriodoMRI
	default:
		return PeriodoCuatrimestre
	}
}

// Label is the user-facing name of the listing.
func (p Periodo) Label() string {
	switch p {
	case PeriodoVerano:
		return "Verano"
	case PeriodoMRI:
		return "MRI"
	default:
		return "Cuatrimestre"
	}
}

var veranoLabelPattern = regexp.MustCompile(`(?i)\bverano\b`)

// panelPeriodo classifies an enrollment panel heading. MRI is checked first:
// its heading also names a term ("... 2do Cuatrimestre 2026"), and reading it
// as the regular term is exactly the production bug this scoping exists to
// prevent -- the MRI link standing in for the regular term's.
func panelPeriodo(label string) Periodo {
	switch {
	case mriLabelPattern.MatchString(label):
		return PeriodoMRI
	case veranoLabelPattern.MatchString(label):
		return PeriodoVerano
	default:
		return PeriodoCuatrimestre
	}
}

// inscripcionPanels returns every .panel.panel-primary block that is an
// enrollment listing (Asignaturas of any term, or MRI), in DOM order. Other
// panels whose links share the same data-tipolink value -- Cambios/Bajas and
// the like -- are excluded. Never nil; Length() == 0 when no panel matches.
// A panel with no .lbl-inscripciones descendant at all never matches.
func inscripcionPanels(doc *goquery.Document) *goquery.Selection {
	return doc.Find(asignaturasPanelSelector).FilterFunction(func(_ int, panel *goquery.Selection) bool {
		label := panelLabel(panel)
		return asignaturasLabelPattern.MatchString(label) || mriLabelPattern.MatchString(label)
	})
}

func panelLabel(panel *goquery.Selection) string {
	label := panel.Find(asignaturasLabelSelector).First()
	if label.Length() == 0 {
		return ""
	}
	return strings.TrimSpace(label.Text())
}
