package uade

import (
	"strings"
	"testing"
)

// A vacancy's days read in week order. They were collected by ranging over a
// map, so the alert showed "JU, VI, LU, MA, MI" for a Monday-to-Friday course.
func TestVacancyDaysAreInWeekOrder(t *testing.T) {
	hidden := func(day, value string) string {
		return `<input type="hidden" id="ctl_hidden` + day + `" value="` + value + `">`
	}
	row := `<tr class="row_central"><td class="tdTurno">NOCHE</td><td class="tdSede">RECOLETA</td><td class="tdHorario">18:00 22:00</td><td class="tdvacantes">36</td><td>` +
		hidden("LU", "True") + hidden("MA", "True") + hidden("MI", "True") + hidden("JU", "True") + hidden("VI", "True") + hidden("SA", "False") + `</td></tr>`
	html := `<html><body><table class="grillaInscripcion">` + row + `</table></body></html>`

	// Map iteration order is randomized per run; repeat to catch it.
	for i := 0; i < 50; i++ {
		parsed := ParseResults(html)
		if len(parsed.Rows) != 1 {
			t.Fatalf("rows = %d (invalid=%d), want 1", len(parsed.Rows), parsed.InvalidRowCount)
		}
		if got := parsed.Rows[0].Dias; got != "LU,MA,MI,JU,VI" {
			t.Fatalf("days = %q, want LU,MA,MI,JU,VI", got)
		}
	}
}

// What a search submits is in week order too, so it is deterministic.
func TestSubmittedDaysAreInWeekOrder(t *testing.T) {
	html := readWebFormsFixture(t, "initial-form.html")
	for i := 0; i < 50; i++ {
		form, err := BuildSearchForm(html, SearchFilters{MateriaCodigo: "3.1.050", Ofrecimiento: "curricular", Turno: "mañana"})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(form.Dias, ","); got != "LU,MA,MI,JU,VI,SA" {
			t.Fatalf("submitted days = %q, want week order", got)
		}
	}
}
