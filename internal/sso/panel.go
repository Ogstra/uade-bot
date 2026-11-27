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

// asignaturasLabelPattern matches "Asignaturas 2do Cuatrimestre 2026" but
// NOT "Cursos Regulares Intensivos (MRI) 1er Cuatrimestre 2026" nor
// "Cambios/Bajas 2do Cuatrimestre 2026" -- same pattern the Node predecessor
// used (getByText(/^Asignaturas/i)).
var asignaturasLabelPattern = regexp.MustCompile(`(?i)^Asignaturas`)

// Periodo names which enrollment listing a search targets. UADE shows one
// "Asignaturas ..." panel per open period -- "Asignaturas 1er Cuatrimestre
// 2027" for the regular term and "Asignaturas Verano 2027" for the summer
// courses -- and each panel carries its own start URL. The Período control
// inside the enrollment form is disabled, so the only way to search a given
// period is to start from that period's link.
type Periodo string

const (
	PeriodoCuatrimestre Periodo = "cuatrimestre"
	PeriodoVerano       Periodo = "verano"
)

// ParsePeriodo maps a stored or user-supplied value to a Periodo. Anything
// that is not "verano" (including the empty value of searches created before
// periods existed) is the regular term.
func ParsePeriodo(raw string) Periodo {
	if strings.EqualFold(strings.TrimSpace(raw), string(PeriodoVerano)) {
		return PeriodoVerano
	}
	return PeriodoCuatrimestre
}

// Label is the user-facing name of the period.
func (p Periodo) Label() string {
	if p == PeriodoVerano {
		return "Verano"
	}
	return "Cuatrimestre"
}

var veranoLabelPattern = regexp.MustCompile(`(?i)\bverano\b`)

// panelPeriodo classifies an Asignaturas panel heading by period.
func panelPeriodo(label string) Periodo {
	if veranoLabelPattern.MatchString(label) {
		return PeriodoVerano
	}
	return PeriodoCuatrimestre
}

// asignaturasPanels returns every .panel.panel-primary block whose own
// .lbl-inscripciones descendant text (trimmed) matches
// asignaturasLabelPattern, in DOM order -- deliberately excludes any panel
// whose heading starts with something else (MRI, Cambios/Bajas, etc.) even
// though some of those panels' links share the same data-tipolink value.
// Never nil; Length() == 0 when no panel matches. A panel with no
// .lbl-inscripciones descendant at all never matches.
func asignaturasPanels(doc *goquery.Document) *goquery.Selection {
	return doc.Find(asignaturasPanelSelector).FilterFunction(func(_ int, panel *goquery.Selection) bool {
		return asignaturasLabelPattern.MatchString(panelLabel(panel))
	})
}

func panelLabel(panel *goquery.Selection) string {
	label := panel.Find(asignaturasLabelSelector).First()
	if label.Length() == 0 {
		return ""
	}
	return strings.TrimSpace(label.Text())
}

// asignaturasPanel returns the first Asignaturas panel of any period.
func asignaturasPanel(doc *goquery.Document) *goquery.Selection {
	return asignaturasPanels(doc).First()
}
