package discordhttp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
)

const (
	detenerButtonPrefix   = "detener_job:"
	pausarButtonPrefix    = "pausar_job:"
	silenciarButtonPrefix = "silenciar_job:"
	estadoSelectID        = "estado_select"
	estadoRefreshID       = "estado_refresh"
	estadoPausarPrefix    = "estado_pausar:"
	estadoReanudarPref    = "estado_reanudar:"
	estadoDetenerPrefix   = "estado_detener:"
	uadePortalLinkURL     = "https://inscripciones.uade.edu.ar/"
)

func parseJobIDPrefix(customID, prefix string) (int64, bool) {
	if !strings.HasPrefix(customID, prefix) {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(customID, prefix), 10, 64)
	if err != nil {
		return 0, false
	}
	return id, true
}

func (d CommandDispatcher) component(ctx context.Context, userID string, in Interaction) (InteractionResponse, error) {
	if d.DB == nil {
		return InteractionResponse{}, errors.New("database unavailable")
	}
	customID := in.Data.CustomID

	switch {
	case customID == estadoRefreshID:
		return d.estadoUserView(ctx, userID, 0, true)
	case customID == estadoSelectID:
		var selected int64
		if len(in.Data.SelectValues) > 0 {
			selected, _ = strconv.ParseInt(in.Data.SelectValues[0], 10, 64)
		}
		return d.estadoUserView(ctx, userID, selected, true)
	}

	if id, ok := parseJobIDPrefix(customID, estadoPausarPrefix); ok {
		if _, err := d.mutateJob(ctx, userID, "pausar", strconv.FormatInt(id, 10), false); err != nil {
			return InteractionResponse{}, err
		}
		return d.estadoUserView(ctx, userID, id, true)
	}
	if id, ok := parseJobIDPrefix(customID, estadoReanudarPref); ok {
		if _, err := d.mutateJob(ctx, userID, "reanudar", strconv.FormatInt(id, 10), false); err != nil {
			return InteractionResponse{}, err
		}
		return d.estadoUserView(ctx, userID, id, true)
	}
	if id, ok := parseJobIDPrefix(customID, estadoDetenerPrefix); ok {
		if _, err := d.mutateJob(ctx, userID, "detener", strconv.FormatInt(id, 10), false); err != nil {
			return InteractionResponse{}, err
		}
		return d.estadoUserView(ctx, userID, 0, true)
	}
	if id, ok := parseJobIDPrefix(customID, silenciarButtonPrefix); ok {
		var count int
		if err := d.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE id=? AND discord_user_id=?`, id, userID).Scan(&count); err != nil {
			return InteractionResponse{}, err
		}
		if count == 0 {
			return message("No encontré esa búsqueda o no te pertenece."), nil
		}
		if d.OnSilenceJob != nil {
			d.OnSilenceJob(strconv.FormatInt(id, 10))
		}
		return card(cardSuccess, fmt.Sprintf("Alarma silenciada para la búsqueda #%d hasta el próximo cambio de cupos.", id)), nil
	}
	if id, ok := parseJobIDPrefix(customID, pausarButtonPrefix); ok {
		res, err := d.DB.ExecContext(ctx, `UPDATE jobs SET status='paused_by_user' WHERE id=? AND discord_user_id=?`, id, userID)
		if err != nil {
			return InteractionResponse{}, err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return message("No encontré esa búsqueda o no te pertenece."), nil
		}
		if d.OnJobsChanged != nil {
			d.OnJobsChanged()
		}
		return card(cardSuccess, fmt.Sprintf("Búsqueda #%d: pausada.", id)), nil
	}

	id, ok := parseJobIDPrefix(customID, detenerButtonPrefix)
	if !ok {
		return message("Boton desconocido."), nil
	}

	var label string
	var channelID sql.NullString
	err := d.DB.QueryRowContext(ctx, `SELECT COALESCE(label,''), channel_id FROM jobs WHERE id=? AND discord_user_id=?`, id, userID).Scan(&label, &channelID)
	if err == sql.ErrNoRows {
		return message("No encontré esa búsqueda o no te pertenece."), nil
	}
	if err != nil {
		return InteractionResponse{}, err
	}
	if _, err = d.DB.ExecContext(ctx, `DELETE FROM jobs WHERE id=?`, id); err != nil {
		return InteractionResponse{}, err
	}
	if d.OnJobsChanged != nil {
		d.OnJobsChanged()
	}

	confirmation := fmt.Sprintf("Búsqueda #%d: detenida.", id)
	if d.SendChannel != nil && channelID.String != "" && channelID.String != in.ChannelID {
		echo := fmt.Sprintf("Búsqueda #%d (%s): detenida.", id, label)
		if err = d.SendChannel(channelID.String, echo); err != nil {
			log.Printf("detener channel echo failed job_id=%d", id)
		}
	}
	disabledRow := map[string]any{
		"type": 1,
		"components": []any{
			map[string]any{"type": 2, "style": 2, "label": "Búsqueda detenida", "custom_id": "detener_done:" + strconv.FormatInt(id, 10), "disabled": true},
			map[string]any{"type": 2, "style": 5, "label": "Abrir UADE", "url": uadePortalLinkURL},
		},
	}
	return InteractionResponse{
		Type: 7,
		Data: map[string]any{
			"content":          confirmation,
			"components":       []any{disabledRow},
			"allowed_mentions": map[string]any{"parse": []string{}},
		},
	}, nil
}
