package uade

import (
	"os"
	"strings"
	"testing"
)

// The turno combo of a real captured listing: the placeholder option is not
// a turno, the rest are offered exactly as the portal labels them.
func TestParseTurnosReadsTheListingCombo(t *testing.T) {
	html, err := os.ReadFile("testdata/webforms/initial-form.html")
	if err != nil {
		t.Fatal(err)
	}

	got := ParseTurnos(string(html))

	if strings.Join(got, ",") != "MAÑANA,TARDE,NOCHE" {
		t.Fatalf("turnos = %v, want [MAÑANA TARDE NOCHE]", got)
	}
}

func TestParseTurnosOnAPageWithoutTheForm(t *testing.T) {
	if got := ParseTurnos(`<html><body>no form</body></html>`); len(got) != 0 {
		t.Fatalf("turnos = %v, want none", got)
	}
}

// Matching follows BuildSearchForm exactly (trimmed, case-insensitive,
// Unicode-aware), so a turno accepted here is one the search can select.
func TestTurnoOfferedMatchesLikeTheSearchForm(t *testing.T) {
	offered := []string{"MAÑANA", "TARDE", "NOCHE"}
	for turno, want := range map[string]bool{"Mañana": true, " noche ": true, "Intensivo": false, "Online": false, "": false} {
		if got := TurnoOffered(offered, turno); got != want {
			t.Fatalf("TurnoOffered(%q) = %v, want %v", turno, got, want)
		}
	}
}
