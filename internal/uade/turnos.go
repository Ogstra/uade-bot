package uade

import (
	"context"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

// turnoSelectSelector finds the listing's turno combo. BuildSearchForm and
// ParseTurnos share it so the turnos offered to a user are exactly the ones a
// search can later select.
const turnoSelectSelector = "select[id$=cboTurno], select[name$='$cboTurno'], select#turno"

// turnoMatches is the single comparison between a requested turno and a combo
// option: trimmed, case-insensitive, Unicode-aware ("Mañana" == "MAÑANA").
func turnoMatches(option, turno string) bool {
	return strings.EqualFold(strings.TrimSpace(option), strings.TrimSpace(turno))
}

// ParseTurnos returns the turnos a listing offers, as the portal labels them.
// The empty placeholder option is not a turno. A page without the combo
// returns none.
func ParseTurnos(html string) []string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil
	}
	var turnos []string
	doc.Find(turnoSelectSelector).First().Find("option").Each(func(_ int, option *goquery.Selection) {
		label := strings.TrimSpace(option.Text())
		value, _ := option.Attr("value")
		if label == "" || value == "" || value == "-1" {
			return
		}
		turnos = append(turnos, label)
	})
	return turnos
}

// TurnoOffered reports whether turno is one of offered, compared the same way
// the search form selects it.
func TurnoOffered(offered []string, turno string) bool {
	if strings.TrimSpace(turno) == "" {
		return false
	}
	for _, option := range offered {
		if turnoMatches(option, turno) {
			return true
		}
	}
	return false
}

// Turnos loads the listing at startURL and returns the turnos it offers. A
// listing that does not render the form yields none, which callers treat as
// "could not check" rather than "no turno exists".
func (c *Client) Turnos(ctx context.Context, startURL, username, password string) ([]string, error) {
	html, err := c.Fetch(ctx, startURL, username, password)
	if err != nil {
		return nil, err
	}
	return ParseTurnos(html), nil
}
