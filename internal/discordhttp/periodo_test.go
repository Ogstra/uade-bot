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
