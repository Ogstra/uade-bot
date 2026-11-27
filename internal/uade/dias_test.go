package uade

import (
	"sort"
	"strings"
	"testing"
)

// No days requested means every day the listing's form offers. The resolved
// list is what gets submitted, so it is also what the response must reflect.
func TestNoDaysMeansEveryDayTheFormOffers(t *testing.T) {
	html := readWebFormsFixture(t, "initial-form.html")

	form, err := BuildSearchForm(html, SearchFilters{MateriaCodigo: "3.1.050", Ofrecimiento: "curricular", Turno: "mañana"})
	if err != nil {
		t.Fatalf("no-days search refused: %v", err)
	}

	got := append([]string(nil), form.Dias...)
	sort.Strings(got)
	if strings.Join(got, ",") != "JU,LU,MA,MI,SA,VI" {
		t.Fatalf("resolved days = %v, want every day the form offers", got)
	}
	for _, suffix := range []string{"chkLunes", "chkMartes", "chkMiercoles", "chkJueves", "chkViernes", "chkSabado"} {
		if form.Fields.Get("ctl00$ContentPlaceHolder1$"+suffix) != "on" {
			t.Fatalf("%s not checked", suffix)
		}
	}
}

// A listing without some day (every listing has its own form) still works:
// "every day" only ever means the days that listing actually has. Asking for
// all six by name on the same form is what fails.
func TestNoDaysAdaptsToAListingWithFewerDays(t *testing.T) {
	html := strings.Replace(readWebFormsFixture(t, "initial-form.html"), "chkSabado", "chkOtraCosa", -1)

	form, err := BuildSearchForm(html, SearchFilters{MateriaCodigo: "3.1.050", Ofrecimiento: "curricular", Turno: "mañana"})
	if err != nil {
		t.Fatalf("no-days search refused on a form without Saturday: %v", err)
	}
	for _, d := range form.Dias {
		if d == "SA" {
			t.Fatal("resolved Saturday on a form that has no Saturday")
		}
	}
	if _, err = BuildSearchForm(html, SearchFilters{MateriaCodigo: "3.1.050", Ofrecimiento: "curricular", Turno: "mañana", Dias: []string{"SA"}}); err == nil {
		t.Fatal("explicit Saturday accepted on a form without it")
	}
}

// Explicit days are submitted exactly as asked, and reported back as such.
func TestExplicitDaysAreKept(t *testing.T) {
	form, err := BuildSearchForm(readWebFormsFixture(t, "initial-form.html"), SearchFilters{MateriaCodigo: "3.1.050", Ofrecimiento: "curricular", Turno: "mañana", Dias: []string{"MI", "LU"}})
	if err != nil {
		t.Fatal(err)
	}
	got := append([]string(nil), form.Dias...)
	sort.Strings(got)
	if strings.Join(got, ",") != "LU,MI" {
		t.Fatalf("days = %v, want [LU MI]", got)
	}
}

// Defensive: an empty day list never filters every vacancy away.
func TestFilterVacanciesWithoutDaysKeepsEveryDay(t *testing.T) {
	rows := []Vacancy{{Dias: "LU", Cupos: 1}, {Dias: "SA", Cupos: 2}, {Dias: "MI", Cupos: 0}}

	got := FilterVacancies(rows, nil, nil)

	if len(got) != 2 {
		t.Fatalf("kept %d rows, want the 2 with cupos", len(got))
	}
}
