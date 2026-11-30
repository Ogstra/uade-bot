package uade

import "testing"

func TestParseAndFilterResults(t *testing.T) {
	html := `<table class="grillaInscripcion"><tr class="row_central"><td class="tdTurno">Noche</td><td class="tdSede">Monserrat</td><td class="tdHorario">18:00</td><td class="tdvacantes">3</td><td><input id="x_hiddenLU_0" value="True"></td></tr><tr class="rowTagueadoNuevo"><td class="tdTurno">Día</td><td class="tdSede">Recoleta</td><td class="tdHorario">10:00</td><td class="tdvacantes">0</td></tr></table>`
	parsed := ParseResults(html)
	if parsed.MatchedRowCount != 2 || len(parsed.Rows) != 2 || !parsed.ResultsContainerDetected {
		t.Fatalf("%+v", parsed)
	}
	filtered := FilterVacancies(parsed.Rows, []string{"Recoleta"}, []string{"LU"})
	if len(filtered) != 1 || filtered[0].Cupos != 3 {
		t.Fatalf("%+v", filtered)
	}
}

func TestParseDropsMalformedRows(t *testing.T) {
	parsed := ParseResults(`<table id="results"><tr class="row_central"><td class="tdvacantes">?</td></tr></table>`)
	if parsed.InvalidRowCount != 1 || len(parsed.Rows) != 0 {
		t.Fatalf("%+v", parsed)
	}
}

func TestParseExtractsFechaCursada(t *testing.T) {
	html := `<table class="grillaInscripcion">
		<tr class="row_central">
			<td class="tdTurno">NOCHE</td>
			<td class="tdSede">MONSERRAT</td>
			<td class="tdHorario">18:30 22:00</td>
			<td class="tdFechaCurs"><span>01/01/2027 30/01/2027</span></td>
			<td class="tdvacantes">5</td>
			<td><input id="x_hiddenLU_0" value="True"></td>
		</tr>
		<tr class="row_recoleta">
			<td class="tdTurno">MAÑANA</td>
			<td class="tdSede">RECOLETA</td>
			<td class="tdHorario">08:00 11:30</td>
			<td class="tdFechaCurs">01/02/27 - 26/02/27</td>
			<td class="tdvacantes">2</td>
			<td><input id="x_hiddenMA_1" value="True"></td>
		</tr>
	</table>`
	parsed := ParseResults(html)
	if len(parsed.Rows) != 2 {
		t.Fatalf("rows=%d, want 2", len(parsed.Rows))
	}
	if got := parsed.Rows[0].FechaCursada; got != "01/01/2027 - 30/01/2027" {
		t.Fatalf("row 0 FechaCursada = %q, want %q", got, "01/01/2027 - 30/01/2027")
	}
	if got := parsed.Rows[1].FechaCursada; got != "01/02/27 - 26/02/27" {
		t.Fatalf("row 1 FechaCursada = %q, want %q", got, "01/02/27 - 26/02/27")
	}
}
