package discordhttp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	credentialcrypto "github.com/Ogstra/uade-bot/internal/crypto"
	"github.com/Ogstra/uade-bot/internal/sso"
	"github.com/Ogstra/uade-bot/internal/sysstats"
	"github.com/Ogstra/uade-bot/internal/uade"
)

const ephemeral = 1 << 6

// unavailableMessage is the response returned to an actor whose account has
// pause_reason='banned' (see actorBlocked) for every interaction type
// except autocomplete (which uses an empty-choices Type 8 response
// instead). It MUST stay generic and indistinguishable from a common
// failure: never add any word to this text that would reveal the account's
// blocked status (decisión 3, 260730-gvy).
const unavailableMessage = "No pude procesar tu solicitud. Volvé a intentar más tarde."

var materiaPattern = regexp.MustCompile(`^\d+(?:\.\d+){2}$`)

// Interaction is the exported, transport-agnostic contract for a Discord
// interaction. Both the HTTP-webhook JSON wrapper (Dispatch) and
// internal/discordgateway's Gateway adapter construct/populate this same
// shape before calling DispatchInteraction.
type Interaction struct {
	// ApplicationID is needed to edit a deferred response afterwards.
	ApplicationID string          `json:"application_id"`
	Type          int             `json:"type"`
	GuildID       string          `json:"guild_id"`
	ChannelID     string          `json:"channel_id"`
	Data          InteractionData `json:"data"`
	Member        Member          `json:"member"`
	User          User            `json:"user"`
}

// InteractionData mirrors Discord's interaction "data" object across slash
// commands, modal submits and autocomplete requests.
type InteractionData struct {
	Name         string          `json:"name"`
	CustomID     string          `json:"custom_id"`
	Options      []Option        `json:"options"`
	Values       json.RawMessage `json:"components"`
	SelectValues []string        `json:"values,omitempty"`
}

// Member mirrors Discord's resolved guild-member object attached to an
// interaction; Permissions is the decimal-string bitmask Discord sends.
// It is no longer used for admin authorization (see isAdmin) -- it is
// preserved only because it faithfully reflects Discord's own payload.
type Member struct {
	Permissions string `json:"permissions"`
	User        User   `json:"user"`
}

// User mirrors Discord's minimal user object.
type User struct {
	ID string `json:"id"`
}

// Option mirrors a single slash-command/autocomplete option value.
type Option struct {
	Name    string `json:"name"`
	Type    int    `json:"type"`
	Value   any    `json:"value"`
	Focused bool   `json:"focused"`
}

// InteractionResponse is the Discord interaction callback payload. Data is
// intentionally opaque so command handlers never need to serialize secrets.
type InteractionResponse struct {
	Type int `json:"type"`
	Data any `json:"data,omitempty"`
	// Deferred, when set, is the slow part of a command. The transport sends
	// this response (type 5, "thinking") within the interaction deadline,
	// then runs Deferred with a much longer one and replaces the placeholder
	// with whatever it returns. Never serialized.
	Deferred func(context.Context) (InteractionResponse, error) `json:"-"`
}

// deferred builds the "thinking" placeholder for a command whose work talks
// to UADE: an SSO relink alone takes longer than Discord's 3 seconds, and the
// old behavior was to time out and report a valid materia as invalid.
func deferred(run func(context.Context) (InteractionResponse, error)) InteractionResponse {
	return InteractionResponse{Type: 5, Data: map[string]any{"flags": ephemeral}, Deferred: run}
}

// IdentityResolver is the read-only, cache-only identity view supplied by the
// live Gateway projection. Implementations must resolve at call time.
type IdentityResolver interface {
	ResolveIdentity(guildID, userID string) string
}

// CommandDispatcher implements all global slash commands and modal submits.
// It does not accept a guild allow-list: ownership is account based.
//
// Admin authorization deliberately REPLACES an earlier design that gated
// admin-* centrally via Discord's own per-guild Administrator permission bit.
// That
// was a conscious, explicitly user-requested architecture change, not a bug
// fix: admin access is now decoupled from a per-guild Discord permission and
// instead comes from a fixed super-admin identity (SuperAdminID, sourced
// from UADE_SUPER_ADMIN_ID and never editable at runtime) plus a durable
// `admins` table that only the super-admin can mutate via
// /superadmin-agregar and /superadmin-eliminar. See isAdmin.
type CommandDispatcher struct {
	DB        *sql.DB
	MasterKey string
	// SuperAdminID is the fixed operator identity (UADE_SUPER_ADMIN_ID) that
	// always satisfies isAdmin and is the only identity allowed to mutate the
	// admins table via /superadmin-agregar and /superadmin-eliminar.
	SuperAdminID string
	OnJobCreated func(string)
	// PrepareAccount is the production post-credential seam. When present,
	// submitCredentials detaches a bounded activation from Discord's request
	// deadline, waits for UADE relink, and only then materializes a pending job.
	PrepareAccount     func(context.Context, string) error
	OnAccountActivated func(account, excludeJobID string)
	OnJobsChanged      func()
	OnSilenceJob       func(string)
	SendChannel        func(channelID, content string) error
	// ResolveMateria(ctx, userID, code, periodo) looks the materia up in the
	// catalog of the given period ("verano" or "cuatrimestre").
	ResolveMateria func(context.Context, string, string, string) (string, error)
	// TurnosDisponibles(ctx, userID, periodo) returns the turnos the listing
	// offers, read from its own form. Nil skips the check.
	TurnosDisponibles func(context.Context, string, string) ([]string, error)
	// RefreshListings(ctx, userID) relinks and returns the listings open right
	// now, storing their links, so /buscar validates against the listing that
	// was asked for. Nil skips the refresh and uses the stored links.
	RefreshListings  func(context.Context, string) ([]sso.Periodo, error)
	IdentityResolver IdentityResolver
	// DBPath is the resolved UADE_DB_PATH (see cmd/uade-bot/main.go), used to
	// measure the SQLite file's size for /admin-stats via sysStats.
	DBPath string
	// SysStats is injectable for tests; the default (sysStats) calls
	// sysstats.Collect(os.Getpid(), dbPath). Same pattern as
	// dashboard.SnapshotSource.SysStats.
	SysStats func(dbPath string) sysstats.Stats
}

// sysStats returns d.SysStats if injected, or the production default that
// measures the actual running process and dbPath. Identical in form to
// dashboard.SnapshotSource.sysStats.
func (d CommandDispatcher) sysStats() func(string) sysstats.Stats {
	if d.SysStats != nil {
		return d.SysStats
	}
	return func(dbPath string) sysstats.Stats {
		return sysstats.Collect(os.Getpid(), dbPath)
	}
}

var credentialActivationTimeout = 2 * time.Minute

// Dispatch is a thin JSON-unmarshal wrapper around DispatchInteraction, kept
// for the HTTP-webhook transport's wire format. Gateway ingress
// (internal/discordgateway) constructs an Interaction directly and calls
// DispatchInteraction to avoid a marshal/unmarshal round-trip.
func (d CommandDispatcher) Dispatch(ctx context.Context, body []byte) (InteractionResponse, error) {
	var in Interaction
	if err := json.Unmarshal(body, &in); err != nil {
		return InteractionResponse{}, err
	}
	return d.DispatchInteraction(ctx, in)
}

// DispatchInteraction contains all command/modal/autocomplete business
// logic, independent of transport (HTTP webhook or Gateway).
func (d CommandDispatcher) DispatchInteraction(ctx context.Context, in Interaction) (InteractionResponse, error) {
	userID := in.Member.User.ID
	if userID == "" {
		userID = in.User.ID
	}
	if userID == "" {
		return card(cardDanger, "No pude identificar tu cuenta."), nil
	}
	// actorBlocked gates every interaction type (modal/autocomplete/
	// component/command) alike, immediately after resolving the actor's own
	// userID and before any of them dispatches -- decisión 4, 260730-gvy.
	// This check is strictly about the ACTOR of the interaction, never
	// about the target of an admin-* command's "usuario" option: an admin
	// who is not blocked keeps operating normally on a blocked target's
	// account (admin-ban/admin-unban included, no change needed in Task 1).
	blocked, err := d.actorBlocked(ctx, userID)
	if err != nil {
		return InteractionResponse{}, err
	}
	if blocked {
		if in.Type == 4 {
			return InteractionResponse{Type: 8, Data: map[string]any{"choices": []any{}}}, nil
		}
		return message(unavailableMessage), nil
	}
	if in.Type == 5 {
		if in.Data.CustomID == "sso_manual_link" {
			return d.submitManualStartURL(ctx, userID, in.Data.Values)
		}
		return d.submitCredentials(ctx, userID, in.Data.CustomID, in.Data.Values)
	}
	if in.Type == 4 {
		return d.autocomplete(ctx, userID, in)
	}
	if in.Type == 3 {
		return d.component(ctx, userID, in)
	}
	if in.Type != 2 {
		return InteractionResponse{}, errors.New("unsupported interaction type")
	}
	if d.DB == nil {
		return InteractionResponse{}, errors.New("database unavailable")
	}
	if in.Data.Name == "superadmin-agregar" || in.Data.Name == "superadmin-eliminar" {
		if d.SuperAdminID == "" || userID != d.SuperAdminID {
			return message("Este comando requiere ser el super-admin configurado."), nil
		}
	}
	admin := strings.HasPrefix(in.Data.Name, "admin-")
	if admin {
		ok, err := d.isAdmin(ctx, userID)
		if err != nil {
			return InteractionResponse{}, err
		}
		if !ok {
			return message("Este comando requiere permisos de administrador (tabla admins o super-admin)."), nil
		}
	}
	if err := d.logCommand(ctx, userID, in.Data.Name, in.GuildID); err != nil {
		return InteractionResponse{}, err
	}
	switch in.Data.Name {
	case "credenciales":
		return d.credencialesModal(ctx, userID)
	case "buscar":
		return d.buscar(ctx, userID, in.ChannelID, in.GuildID, in.Data.Options)
	case "estado":
		return d.estado(ctx, userID, false, "")
	case "detener", "pausar", "reanudar":
		return d.mutateJob(ctx, userID, in.Data.Name, stringOption(in.Data.Options, "busqueda"), false)
	case "admin-estado":
		return d.estado(ctx, userID, true, stringOption(in.Data.Options, "usuario"))
	case "admin-detener", "admin-pausar", "admin-reanudar":
		action := strings.TrimPrefix(in.Data.Name, "admin-")
		return d.mutateJob(ctx, userID, action, stringOption(in.Data.Options, "busqueda"), true)
	case "admin-stats":
		return d.adminStats(ctx)
	case "admin-user-stats":
		return d.adminUserStats(ctx, in.GuildID, stringOption(in.Data.Options, "usuario"))
	case "admin-ban":
		return d.adminBan(ctx, stringOption(in.Data.Options, "usuario"))
	case "admin-unban":
		return d.adminUnban(ctx, stringOption(in.Data.Options, "usuario"))
	case "superadmin-agregar":
		return d.superadminAgregar(ctx, userID, stringOption(in.Data.Options, "usuario"))
	case "superadmin-eliminar":
		return d.superadminEliminar(ctx, userID, stringOption(in.Data.Options, "usuario"))
	default:
		return message("Comando desconocido."), nil
	}
}

// message is the neutral card every command reply defaults to. Call card()
// directly with a different style when the reply is a confirmation or a
// refusal and the color carries real information.
func message(content string) InteractionResponse {
	return card(cardInfo, content)
}

func credentialsModal() InteractionResponse {
	fields := []any{}
	add := func(id, label string, style int) {
		fields = append(fields, map[string]any{"type": 1, "components": []any{map[string]any{
			"type": 4, "custom_id": id, "label": label, "style": style, "required": true,
		}}})
	}
	add("uade_username", "Usuario UADE", 1)
	add("uade_password", "Password UADE", 1)
	return InteractionResponse{Type: 9, Data: map[string]any{
		"custom_id": "credentials", "title": "Credenciales UADE", "components": fields,
	}}
}

// manualLinkModal is the ephemeral (type 9, D-06) fallback modal used only
// for an account marked needs_new_start_url after the automatic SSO relink
// hit an MFA challenge (03.3-15). It never uses a DM.
// manualLinkFields is one optional field per enrollment listing. The custom
// ids of the first two predate MRI and stay unchanged.
var manualLinkFields = []struct {
	customID, label string
	periodo         sso.Periodo
}{
	{"start_url", "Link de inscripción (cuatrimestre)", sso.PeriodoCuatrimestre},
	{"start_url_verano", "Link de inscripción de verano (opcional)", sso.PeriodoVerano},
	{"start_url_mri", "Link de MRI, cursos intensivos (opcional)", sso.PeriodoMRI},
}

func manualLinkModal() InteractionResponse {
	fields := make([]any, 0, len(manualLinkFields))
	for _, field := range manualLinkFields {
		fields = append(fields, map[string]any{"type": 1, "components": []any{map[string]any{
			"type": 4, "custom_id": field.customID, "label": field.label, "style": 1, "required": false,
		}}})
	}
	return InteractionResponse{Type: 9, Data: map[string]any{
		"custom_id": "sso_manual_link", "title": "Link de inscripción UADE", "components": fields,
	}}
}

// credencialesModal picks which ephemeral modal /credenciales opens: the
// normal username/password modal by default, or the manual-link fallback
// only when the account is currently paused because the automatic SSO
// relink hit MFA (pause_reason='needs_new_start_url', set by 03.3-15).
func (d CommandDispatcher) credencialesModal(ctx context.Context, userID string) (InteractionResponse, error) {
	var reason sql.NullString
	err := d.DB.QueryRowContext(ctx, `SELECT pause_reason FROM users WHERE discord_user_id=?`, userID).Scan(&reason)
	if err != nil && err != sql.ErrNoRows {
		return InteractionResponse{}, err
	}
	if reason.String == "needs_new_start_url" {
		return manualLinkModal(), nil
	}
	return credentialsModal(), nil
}

func (d CommandDispatcher) submitCredentials(ctx context.Context, userID, customID string, raw json.RawMessage) (InteractionResponse, error) {
	if customID != "credentials" {
		return message("Formulario desconocido."), nil
	}
	values := modalValues(raw)
	creds, err := d.readCredentials(ctx, userID)
	if err != nil && err != sql.ErrNoRows {
		return InteractionResponse{}, err
	}
	creds.UADEUsername = values["uade_username"]
	creds.UADEPassword = values["uade_password"]
	if creds.UADEUsername == "" || creds.UADEPassword == "" || d.MasterKey == "" {
		return card(cardWarning, "Faltan datos para guardar las credenciales."), nil
	}
	encrypted, err := credentialcrypto.Encrypt(d.MasterKey, userID, creds)
	if err != nil {
		return InteractionResponse{}, err
	}
	now := time.Now().UnixMilli()
	tx, err := d.DB.BeginTx(ctx, nil)
	if err != nil {
		return InteractionResponse{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO users(discord_user_id, created_at, updated_at) VALUES(?,?,?) ON CONFLICT(discord_user_id) DO UPDATE SET pause_reason=NULL,pause_until=NULL,backoff_attempt=0,updated_at=excluded.updated_at`, userID, now, now); err != nil {
		return InteractionResponse{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO credentials(discord_user_id,ciphertext,iv,auth_tag,updated_at) VALUES(?,?,?,?,?) ON CONFLICT(discord_user_id) DO UPDATE SET ciphertext=excluded.ciphertext,iv=excluded.iv,auth_tag=excluded.auth_tag,updated_at=excluded.updated_at`, userID, encrypted.Ciphertext, encrypted.IV, encrypted.AuthTag, now); err != nil {
		return InteractionResponse{}, err
	}
	if err = tx.Commit(); err != nil {
		return InteractionResponse{}, err
	}
	if d.PrepareAccount != nil {
		go d.activateCredentials(userID)
		return card(cardSuccess, "Credenciales guardadas de forma cifrada. La activación de tus búsquedas está en curso."), nil
	}
	activation, jobErr := d.materializePendingSearchResult(ctx, userID)
	if jobErr != nil {
		return card(cardDanger, "Credenciales guardadas, pero no pude validar la materia pendiente en UADE. No creé la búsqueda; volvé a intentar."), nil
	}
	if activation.id != "" {
		if activation.created && d.OnJobCreated != nil {
			d.OnJobCreated(activation.id)
		}
		var label, rawFilters string
		if err := d.DB.QueryRowContext(ctx, `SELECT COALESCE(label,''),filtros_json FROM jobs WHERE id=? AND discord_user_id=?`, activation.id, userID).Scan(&label, &rawFilters); err != nil {
			return InteractionResponse{}, err
		}
		filters := parseJobFilters(rawFilters)
		summary := filterSummaryBlock(label, filters.MateriaCodigo, lookupMateriaNombre(ctx, d.DB, filters.MateriaCodigo), filters.Turno, filters.Ofrecimiento, filters.Dias, filters.SedesExcluidas)
		return card(cardSuccess, "Credenciales guardadas de forma cifrada. Ya creé la búsqueda que habías pedido con /buscar.\n\n"+summary), nil
	}
	return card(cardSuccess, "Credenciales guardadas de forma cifrada. Todavía no creé ninguna búsqueda: volvé a usar /buscar para crearla."), nil
}

func (d CommandDispatcher) activateCredentials(userID string) {
	defer func() { _ = recover() }()
	ctx, cancel := context.WithTimeout(context.Background(), credentialActivationTimeout)
	defer cancel()
	if err := d.PrepareAccount(ctx, userID); err != nil {
		return
	}
	activation, err := d.materializePendingSearchResult(ctx, userID)
	if err != nil {
		if d.OnAccountActivated != nil {
			d.OnAccountActivated(userID, "")
		}
		return
	}
	if activation.created && d.OnJobCreated != nil {
		d.OnJobCreated(activation.id)
	}
	if d.OnAccountActivated != nil {
		exclude := ""
		if activation.created {
			exclude = activation.id
		}
		d.OnAccountActivated(userID, exclude)
	}
}

// savePendingSearch persists the exact filters/channel/guild/label of a
// /buscar request made while the user has no saved credentials yet, so
// submitCredentials can materialize it later instead of losing it. Upserts
// by discord_user_id: a second /buscar before the modal is completed
// overwrites the previous pending row rather than accumulating rows.
func (d CommandDispatcher) savePendingSearch(ctx context.Context, userID, channelID, guildID, label, filtersJSON string) error {
	_, err := d.DB.ExecContext(ctx, `INSERT INTO pending_searches(discord_user_id,filtros_json,channel_id,guild_id,label,created_at) VALUES(?,?,?,?,?,?) ON CONFLICT(discord_user_id) DO UPDATE SET filtros_json=excluded.filtros_json,channel_id=excluded.channel_id,guild_id=excluded.guild_id,label=excluded.label,created_at=CASE WHEN excluded.created_at <= pending_searches.created_at THEN pending_searches.created_at + 1 ELSE excluded.created_at END`, userID, filtersJSON, nullable(channelID), nullable(guildID), label, time.Now().UnixMilli())
	return err
}

type jobCreation struct {
	id      string
	created bool
}

// materializePendingSearch converts a saved pending_searches row (if any)
// into an active job with the exact filters originally requested, then
// deletes the pending row. Returns "" (no error) when there is nothing
// pending -- that's the normal case, not a failure.
func (d CommandDispatcher) materializePendingSearchResult(ctx context.Context, userID string) (jobCreation, error) {
	for {
		var filtersJSON, label string
		var channelID, guildID sql.NullString
		var version int64
		err := d.DB.QueryRowContext(ctx, `SELECT filtros_json,channel_id,guild_id,label,created_at FROM pending_searches WHERE discord_user_id=?`, userID).Scan(&filtersJSON, &channelID, &guildID, &label, &version)
		if err == sql.ErrNoRows {
			return jobCreation{}, nil
		}
		if err != nil {
			return jobCreation{}, err
		}
		filters := parseJobFilters(filtersJSON)
		materiaName, err := d.resolveMateriaName(ctx, userID, filters.MateriaCodigo, filters.Periodo)
		if err != nil {
			return jobCreation{}, err
		}
		tx, err := d.DB.BeginTx(ctx, nil)
		if err != nil {
			return jobCreation{}, err
		}
		deleted, err := tx.ExecContext(ctx, `DELETE FROM pending_searches WHERE discord_user_id=? AND created_at=?`, userID, version)
		if err != nil {
			tx.Rollback()
			return jobCreation{}, err
		}
		matched, err := deleted.RowsAffected()
		if err != nil {
			tx.Rollback()
			return jobCreation{}, err
		}
		if matched == 0 {
			tx.Rollback()
			continue
		}
		now := time.Now().UnixMilli()
		if materiaName != "" {
			if _, err = tx.ExecContext(ctx, `INSERT INTO materias(codigo,nombre,updated_at) VALUES(?,?,?) ON CONFLICT(codigo) DO UPDATE SET nombre=excluded.nombre,updated_at=excluded.updated_at`, filters.MateriaCodigo, materiaName, now); err != nil {
				tx.Rollback()
				return jobCreation{}, err
			}
		}
		periodo := string(sso.ParsePeriodo(filters.Periodo))
		inserted, err := tx.ExecContext(ctx, `INSERT INTO jobs(discord_user_id,filtros_json,materia_code,periodo,channel_id,guild_id,label,status,created_at) VALUES(?,?,?,?,?,?,?,'active',?)`, userID, filtersJSON, filters.MateriaCodigo, periodo, channelID, guildID, label, now)
		if err != nil {
			tx.Rollback()
			existing, findErr := d.findExistingJob(ctx, userID, guildID.String, filters.MateriaCodigo, periodo)
			if findErr != nil || existing == "" {
				return jobCreation{}, err
			}
			_, deleteErr := d.DB.ExecContext(ctx, `DELETE FROM pending_searches WHERE discord_user_id=? AND created_at=?`, userID, version)
			if deleteErr != nil {
				return jobCreation{}, deleteErr
			}
			return jobCreation{id: existing}, nil
		}
		id, err := inserted.LastInsertId()
		if err != nil {
			tx.Rollback()
			return jobCreation{}, err
		}
		if err = tx.Commit(); err != nil {
			return jobCreation{}, err
		}
		return jobCreation{id: strconv.FormatInt(id, 10), created: true}, nil
	}
}

func duplicateSearchMessage(code, periodo, existing string) string {
	return fmt.Sprintf("La materia `%s` ya está siendo monitoreada en esta ubicación para %s (búsqueda #%s).", code, sso.ParsePeriodo(periodo).Label(), existing)
}

// findExistingJob looks up the search with the same identity: user, server,
// materia and period. The period is part of it because a materia can be
// searched in the regular term and in summer at the same time.
func (d CommandDispatcher) findExistingJob(ctx context.Context, userID, guildID, code, periodo string) (string, error) {
	var id string
	err := d.DB.QueryRowContext(ctx, `SELECT id FROM jobs WHERE discord_user_id=? AND COALESCE(guild_id,'')=? AND materia_code=? AND periodo=? ORDER BY id LIMIT 1`, userID, guildID, code, string(sso.ParsePeriodo(periodo))).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return id, err
}

func (d CommandDispatcher) readCredentials(ctx context.Context, userID string) (credentialcrypto.Credentials, error) {
	var c credentialcrypto.Ciphertext
	err := d.DB.QueryRowContext(ctx, `SELECT ciphertext,iv,auth_tag FROM credentials WHERE discord_user_id=?`, userID).Scan(&c.Ciphertext, &c.IV, &c.AuthTag)
	if err != nil {
		return credentialcrypto.Credentials{}, err
	}
	return credentialcrypto.Decrypt(d.MasterKey, userID, c)
}

// submitManualStartURL validates and persists a manually-pasted enrollment
// link submitted through manualLinkModal, then clears the account's
// needs_new_start_url pause so the next scheduled poll uses the fresh link.
// Deliberately does NOT call PrepareAccount: its SSO relink could
// immediately re-mark needs_new_start_url and undo the manual reactivation
// the user just performed. OnJobsChanged reconciles the scheduler instead.
func (d CommandDispatcher) submitManualStartURL(ctx context.Context, userID string, raw json.RawMessage) (InteractionResponse, error) {
	values := modalValues(raw)
	// Every field is optional, but at least one link is required and every
	// link given must be valid: a half-applied submission would leave the
	// user believing all of them were saved.
	links := map[sso.Periodo]string{}
	for _, field := range manualLinkFields {
		if link := strings.TrimSpace(values[field.customID]); link != "" {
			if !sso.ValidStartURL(link) {
				return card(cardWarning, "Ese link no parece válido. Tiene que ser el link completo de inscripcionespia.uade.edu.ar con param=."), nil
			}
			links[field.periodo] = link
		}
	}
	if len(links) == 0 {
		return card(cardWarning, "Ese link no parece válido. Tiene que ser el link completo de inscripcionespia.uade.edu.ar con param=."), nil
	}
	creds, err := d.readCredentials(ctx, userID)
	if err != nil {
		return InteractionResponse{}, err
	}
	for periodo, link := range links {
		creds.SetStartURL(string(periodo), link)
	}
	encrypted, err := credentialcrypto.Encrypt(d.MasterKey, userID, creds)
	if err != nil {
		return InteractionResponse{}, err
	}
	now := time.Now().UnixMilli()
	tx, err := d.DB.BeginTx(ctx, nil)
	if err != nil {
		return InteractionResponse{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE credentials SET ciphertext=?,iv=?,auth_tag=?,updated_at=? WHERE discord_user_id=?`, encrypted.Ciphertext, encrypted.IV, encrypted.AuthTag, now, userID); err != nil {
		return InteractionResponse{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE users SET pause_reason=NULL, pause_until=NULL, backoff_attempt=0, updated_at=? WHERE discord_user_id=?`, now, userID); err != nil {
		return InteractionResponse{}, err
	}
	if err = tx.Commit(); err != nil {
		return InteractionResponse{}, err
	}
	if d.OnJobsChanged != nil {
		d.OnJobsChanged()
	}
	return card(cardSuccess, "Link guardado. Reactivé tus búsquedas."), nil
}

func modalValues(raw json.RawMessage) map[string]string {
	var rows []struct {
		Components []struct {
			CustomID string `json:"custom_id"`
			Value    string `json:"value"`
		} `json:"components"`
	}
	_ = json.Unmarshal(raw, &rows)
	out := make(map[string]string)
	for _, row := range rows {
		for _, field := range row.Components {
			out[field.CustomID] = strings.TrimSpace(field.Value)
		}
	}
	return out
}

func (d CommandDispatcher) buscar(ctx context.Context, userID, channelID, guildID string, options []Option) (InteractionResponse, error) {
	code := strings.TrimSpace(stringOption(options, "cod_materia"))
	if !materiaPattern.MatchString(code) {
		return card(cardWarning, "El código de materia no es válido (ejemplo: 3.1.050)."), nil
	}
	// No days means every day the listing offers. Writing something that is
	// not a day is still a mistake, so only an empty field means "all".
	rawDias := strings.TrimSpace(stringOption(options, "dias"))
	dias := filterValidDias(rawDias)
	if rawDias != "" && len(dias) == 0 {
		return card(cardWarning, "Los dias tienen que ser alguno de LU, MA, MI, JU, VI, SA, o dejalo vacío para buscar en todos."), nil
	}
	turno := stringOption(options, "turno")
	ofrecimiento := stringOption(options, "ofrecimiento")
	sedes := csvValues(stringOption(options, "sedes_excluidas"), false)
	// "periodo" was this option's name before it became the required
	// "listado"; a Discord client with the old definition cached still sends
	// it for a few minutes after a deploy.
	rawListado := stringOption(options, "listado")
	if rawListado == "" {
		rawListado = stringOption(options, "periodo")
	}
	periodo := string(sso.ParsePeriodo(rawListado))
	notificacion := normalizeNotifyMode(stringOption(options, "notificacion"))
	filterMap := map[string]any{"materiaCodigo": code, "turno": turno, "ofrecimiento": ofrecimiento, "dias": dias, "sedesExcluidas": sedes, "periodo": periodo}
	if notificacion == "insistente" {
		filterMap["notificacion"] = notificacion
	}
	filters, _ := json.Marshal(filterMap)
	label := stringOption(options, "etiqueta")
	if label == "" {
		label = code
	}
	var credentials int
	if err := d.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM credentials WHERE discord_user_id=?`, userID).Scan(&credentials); err != nil {
		return InteractionResponse{}, err
	}
	if credentials == 0 {
		// Abrir el modal directamente evita que el usuario tenga que descubrir y
		// tipear /credenciales. La búsqueda pedida se persiste en
		// pending_searches (upsert por discord_user_id) para que
		// submitCredentials pueda materializarla apenas se guarden las
		// credenciales, en vez de perderla.
		if err := d.savePendingSearch(ctx, userID, channelID, guildID, label, string(filters)); err != nil {
			return InteractionResponse{}, err
		}
		return credentialsModal(), nil
	}
	var active int
	if err := d.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE discord_user_id=? AND status IN ('active','paused_by_user')`, userID).Scan(&active); err != nil {
		return InteractionResponse{}, err
	}
	if active >= 10 {
		return card(cardWarning, "Ya tenés 10 búsquedas activas o pausadas."), nil
	}
	if existing, err := d.findExistingJob(ctx, userID, guildID, code, periodo); err != nil {
		return InteractionResponse{}, err
	} else if existing != "" {
		return message(duplicateSearchMessage(code, periodo, existing)), nil
	}
	// Everything above is local and answers within Discord's deadline. What
	// follows talks to UADE -- a relink, the catalog, the turno combo -- which
	// together take longer, so it runs deferred behind a "thinking" answer.
	return deferred(func(ctx context.Context) (InteractionResponse, error) {
		return d.createSearch(ctx, userID, channelID, guildID, code, turno, ofrecimiento, periodo, notificacion, label, string(filters), dias, sedes)
	}), nil
}

// createSearch is the slow part of /buscar.
func (d CommandDispatcher) createSearch(ctx context.Context, userID, channelID, guildID, code, turno, ofrecimiento, periodo, notificacion, label, filters string, dias, sedes []string) (InteractionResponse, error) {
	if refused, ok := d.checkListingOpen(ctx, userID, periodo); !ok {
		return refused, nil
	}
	if refused, ok := d.checkTurno(ctx, userID, turno, periodo); !ok {
		return refused, nil
	}
	materiaName, resolveErr := d.resolveMateriaName(ctx, userID, code, periodo)
	if resolveErr != nil {
		if errors.Is(resolveErr, sso.ErrPeriodClosed) {
			return card(cardWarning, fmt.Sprintf("UADE no tiene abierta la inscripción de %s en este momento, así que no pude validar la materia. No creé la búsqueda.", sso.ParsePeriodo(periodo).Label())), nil
		}
		return card(cardDanger, "No pude validar esa materia en UADE. No creé la búsqueda; volvé a intentar."), nil
	}
	now := time.Now().UnixMilli()
	tx, err := d.DB.BeginTx(ctx, nil)
	if err != nil {
		return InteractionResponse{}, err
	}
	defer tx.Rollback()
	if materiaName != "" {
		if _, err = tx.ExecContext(ctx, `INSERT INTO materias(codigo,nombre,updated_at) VALUES(?,?,?) ON CONFLICT(codigo) DO UPDATE SET nombre=excluded.nombre,updated_at=excluded.updated_at`, code, materiaName, now); err != nil {
			return InteractionResponse{}, err
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO jobs(discord_user_id,filtros_json,materia_code,periodo,channel_id,guild_id,label,status,created_at) VALUES(?,?,?,?,?,?,?,'active',?)`, userID, filters, code, periodo, nullable(channelID), nullable(guildID), label, now)
	if err != nil {
		tx.Rollback()
		existing, findErr := d.findExistingJob(ctx, userID, guildID, code, periodo)
		if findErr == nil && existing != "" {
			return message(duplicateSearchMessage(code, periodo, existing)), nil
		}
		return InteractionResponse{}, err
	}
	if err = tx.Commit(); err != nil {
		return InteractionResponse{}, err
	}
	id, idErr := result.LastInsertId()
	if d.OnJobCreated != nil {
		if idErr == nil {
			d.OnJobCreated(strconv.FormatInt(id, 10))
		}
	}
	materiaLine := fmt.Sprintf("`%s`", code)
	if materiaName != "" {
		materiaLine += " — " + materiaName
	}
	desc := "**" + materiaLine + "**"
	if label != "" && label != code {
		desc = "**" + label + "**\n" + materiaLine
	}
	diasText := "Todos los días"
	if len(dias) > 0 {
		diasText = strings.Join(dias, ", ")
	}
	notifyLabel := "Por cambios"
	if notificacion == "insistente" {
		notifyLabel = "🔔 Insistente"
	}
	fields := []embedField{
		{Name: "Listado", Value: sso.ParsePeriodo(periodo).Label(), Inline: true},
		{Name: "Turno", Value: turno, Inline: true},
		{Name: "Ofrecimiento", Value: capitalizeFirst(ofrecimiento), Inline: true},
		{Name: "Días", Value: diasText, Inline: true},
		{Name: "Notificación", Value: notifyLabel, Inline: true},
		{Name: "Monitoreo", Value: "Activo", Inline: true},
	}
	if len(sedes) > 0 {
		fields = append(fields, embedField{Name: "Sedes excluidas", Value: strings.Join(sedes, ", "), Inline: true})
	}
	var components []any
	if idErr == nil && id > 0 {
		components = []any{map[string]any{
			"type": 1,
			"components": []any{map[string]any{
				"type":      2,
				"style":     4,
				"label":     "Detener búsqueda",
				"custom_id": detenerButtonPrefix + strconv.FormatInt(id, 10),
			}},
		}}
	}
	return cardWithFields("Búsqueda creada", cardSuccess.Color, desc, fields, "", components...), nil
}

// resolveMateriaName returns the materia's name and, when it has to ask UADE,
// confirms the materia is offered in periodo.
//
// The materias cache is keyed by code alone. A name is the same in every
// period, but being offered is not: the cache is only trusted for the regular
// term, where it has always been used. A summer search always goes to the
// summer catalog, otherwise a code cached from a regular-term search would
// create a summer search for a materia not taught in summer, which then
// fails silently on every poll.
// checkListingOpen asks the portal which listings are open before anything
// is validated. Without it, a stored link that silently opens another
// listing's form gets used, and a valid materia is reported as invalid
// against the wrong catalog.
//
// Only definitive answers stop the search: everything closed, the requested
// listing closed, or credentials UADE rejects. A relink that cannot run --
// MFA accounts on a manual link, a transient failure -- falls back to the
// stored links, exactly as before.
func (d CommandDispatcher) checkListingOpen(ctx context.Context, userID, periodo string) (InteractionResponse, bool) {
	if d.RefreshListings == nil {
		return InteractionResponse{}, true
	}
	listing := sso.ParsePeriodo(periodo)
	open, err := d.RefreshListings(ctx, userID)
	switch {
	case errors.Is(err, sso.ErrEnrollmentClosed):
		return card(cardWarning, "UADE no tiene inscripciones abiertas en ningún listado en este momento. No creé la búsqueda."), false
	case errors.Is(err, sso.ErrInvalidCredentials):
		return card(cardDanger, "UADE rechazó tus credenciales. Actualizalas con /credenciales y volvé a intentar."), false
	case err != nil:
		return InteractionResponse{}, true
	}
	for _, p := range open {
		if p == listing {
			return InteractionResponse{}, true
		}
	}
	names := make([]string, 0, len(open))
	for _, p := range open {
		names = append(names, p.Label())
	}
	return card(cardWarning, fmt.Sprintf("UADE no tiene abierta la inscripción de %s en este momento. Ahora están abiertos: %s. Elegilo en la opción `listado`. No creé la búsqueda.", listing.Label(), strings.Join(names, ", "))), false
}

// checkTurno refuses a turno the listing does not offer. The search form is
// built by matching the turno against that listing's combo, so a turno it
// does not offer would make every later poll fail silently (search_failed);
// refusing it here is the only point where someone is there to be told.
//
// Not being able to check is not the same as the turno not existing: a
// network failure, or a form that did not render, lets the search through.
func (d CommandDispatcher) checkTurno(ctx context.Context, userID, turno, periodo string) (InteractionResponse, bool) {
	if d.TurnosDisponibles == nil {
		return InteractionResponse{}, true
	}
	listing := sso.ParsePeriodo(periodo)
	offered, err := d.TurnosDisponibles(ctx, userID, string(listing))
	if errors.Is(err, sso.ErrPeriodClosed) {
		return card(cardWarning, fmt.Sprintf("UADE no tiene abierta la inscripción de %s en este momento, así que no pude validar la materia. No creé la búsqueda.", listing.Label())), false
	}
	if err != nil || len(offered) == 0 {
		return InteractionResponse{}, true
	}
	if uade.TurnoOffered(offered, turno) {
		return InteractionResponse{}, true
	}
	return card(cardWarning, fmt.Sprintf("El turno **%s** no existe en el listado de %s. Turnos disponibles: %s. No creé la búsqueda.", turno, listing.Label(), strings.Join(offered, ", "))), false
}

func (d CommandDispatcher) resolveMateriaName(ctx context.Context, userID, code, periodo string) (string, error) {
	var cached string
	var err error = sql.ErrNoRows
	if sso.ParsePeriodo(periodo) == sso.PeriodoCuatrimestre {
		err = d.DB.QueryRowContext(ctx, `SELECT nombre FROM materias WHERE codigo=?`, code).Scan(&cached)
	}
	if err != nil && err != sql.ErrNoRows {
		return "", err
	}
	if err == nil {
		clean := uade.NormalizeMateriaName(cached)
		if clean != "" {
			if clean != strings.TrimSpace(cached) {
				_, updateErr := d.DB.ExecContext(ctx, `UPDATE materias SET nombre=?,updated_at=? WHERE codigo=?`, clean, time.Now().UnixMilli(), code)
				if updateErr != nil {
					return "", updateErr
				}
			}
			return clean, nil
		}
	}
	if d.ResolveMateria == nil {
		return "", nil
	}
	name, err := d.ResolveMateria(ctx, userID, code, periodo)
	if err != nil {
		return "", err
	}
	name = uade.NormalizeMateriaName(name)
	if name == "" {
		return "", errors.New("materia resolver returned empty name")
	}
	return name, nil
}

func (d CommandDispatcher) estado(ctx context.Context, userID string, admin bool, filter string) (InteractionResponse, error) {
	if !admin {
		return d.estadoUserView(ctx, userID, 0, false)
	}
	return d.estadoAdminView(ctx, filter)
}

type estadoJobRow struct {
	id                 int64
	owner, label       string
	status, rawFilters string
	channelID, guildID sql.NullString
	lastPolled         sql.NullInt64
	lastOutcome        string
	lastNotifiedState  string
	accountPauseReason sql.NullString
}

func (d CommandDispatcher) loadEstadoJobs(ctx context.Context, userID string, admin bool, filter string) ([]estadoJobRow, error) {
	query := `SELECT j.id,j.discord_user_id,COALESCE(j.label,''),j.status,j.filtros_json,j.channel_id,j.guild_id,j.last_polled_at,COALESCE(j.last_outcome,''),COALESCE(j.last_notified_state,''),u.pause_reason FROM jobs j LEFT JOIN users u ON u.discord_user_id=j.discord_user_id`
	args := []any{}
	if !admin {
		query += ` WHERE j.discord_user_id=?`
		args = append(args, userID)
	} else if filter != "" {
		query += ` WHERE j.discord_user_id=?`
		args = append(args, filter)
	}
	query += ` ORDER BY j.id LIMIT 25`
	rows, err := d.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	jobs := make([]estadoJobRow, 0, 25)
	for rows.Next() {
		var job estadoJobRow
		if err = rows.Scan(&job.id, &job.owner, &job.label, &job.status, &job.rawFilters, &job.channelID, &job.guildID, &job.lastPolled, &job.lastOutcome, &job.lastNotifiedState, &job.accountPauseReason); err != nil {
			rows.Close()
			return nil, err
		}
		jobs = append(jobs, job)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	return jobs, nil
}

func (d CommandDispatcher) estadoAdminView(ctx context.Context, filter string) (InteractionResponse, error) {
	jobs, err := d.loadEstadoJobs(ctx, "", true, filter)
	if err != nil {
		return InteractionResponse{}, err
	}
	lines := []string{}
	for _, job := range jobs {
		filters := parseJobFilters(job.rawFilters)
		materia := filters.MateriaCodigo
		if name := lookupMateriaNombre(ctx, d.DB, filters.MateriaCodigo); name != "" {
			materia += " - " + name
		}
		lastOutcome := lastOutcomeLine(ctx, d.DB, job.id, job.lastOutcome)
		label := job.label
		if label == "" {
			label = "sin etiqueta"
		}
		identity := materia
		if label != filters.MateriaCodigo {
			identity = label + " - " + materia
		}
		status := formatJobStatusText(job.status, sql.NullString{})
		lines = append(lines, fmt.Sprintf("**#%d** %s · %s · %s %s · %s · %s · %s", job.id, d.adminIdentity(job.guildID.String, job.owner), identity, filters.Turno, diasLabel(filters.Dias, "/"), status, formatJobLocation(job.guildID, job.channelID), lastOutcome))
	}
	pending, err := d.pendingSearchLine(ctx, true, "", filter)
	if err != nil {
		return InteractionResponse{}, err
	}
	if pending != "" {
		lines = append(lines, pending)
	}
	if len(lines) == 0 {
		return message("No hay búsquedas para mostrar."), nil
	}
	return message(truncateAdminList(lines)), nil
}

func (d CommandDispatcher) estadoUserView(ctx context.Context, userID string, selectedJobID int64, updateInPlace bool) (InteractionResponse, error) {
	jobs, err := d.loadEstadoJobs(ctx, userID, false, "")
	if err != nil {
		return InteractionResponse{}, err
	}
	pending, err := d.pendingSearchLine(ctx, false, userID, "")
	if err != nil {
		return InteractionResponse{}, err
	}
	if len(jobs) == 0 && pending == "" {
		resp := message("No hay búsquedas para mostrar.")
		if updateInPlace {
			resp.Type = 7
			if data, ok := resp.Data.(map[string]any); ok {
				data["components"] = []any{}
			}
		}
		return resp, nil
	}

	const maxVacancyBullets = 5
	fields := make([]embedField, 0, len(jobs))
	selectOptions := make([]any, 0, len(jobs))
	var selectedJob *estadoJobRow
	activeCount, pausedCount, foundCount := 0, 0, 0
	accountPauseReason := ""

	for i := range jobs {
		job := jobs[i]
		filters := parseJobFilters(job.rawFilters)
		periodo := sso.ParsePeriodo(filters.Periodo)
		showCursada := periodo == sso.PeriodoVerano || periodo == sso.PeriodoMRI
		materiaName := lookupMateriaNombre(ctx, d.DB, filters.MateriaCodigo)
		materia := filters.MateriaCodigo
		if materiaName != "" {
			materia += " — " + materiaName
		}
		if accountPauseReason == "" && job.accountPauseReason.Valid && job.accountPauseReason.String != "" {
			accountPauseReason = job.accountPauseReason.String
		}

		isPaused := job.status == "paused_by_user" || (job.accountPauseReason.Valid && job.accountPauseReason.String != "")
		if isPaused {
			pausedCount++
		} else {
			activeCount++
			if job.lastOutcome == "found" {
				foundCount++
			}
		}

		icon := "⚪"
		switch {
		case isPaused:
			icon = "⏸️"
		case job.lastOutcome == "found":
			icon = "🟢"
		case job.lastOutcome == "periodo_cerrado" || job.lastOutcome == "inscripciones_cerradas":
			icon = "🕒"
		case job.lastOutcome == "search_failed" || job.lastOutcome == "invalid_credentials":
			icon = "⚠️"
		}

		title := materia
		if job.label != "" && job.label != filters.MateriaCodigo {
			title = job.label + " · " + materia
		}
		if periodo != sso.PeriodoCuatrimestre {
			title += " · " + periodo.Label()
		}
		fieldName := icon + " " + title

		lastOutcome := lastOutcomeLine(ctx, d.DB, job.id, job.lastOutcome)
		valueLines := []string{}
		switch {
		case job.status == "paused_by_user" && job.accountPauseReason.Valid && job.accountPauseReason.String != "":
			valueLines = append(valueLines, fmt.Sprintf("Pausada (%s)", formatPauseReason(job.accountPauseReason.String)))
		case job.status == "paused_by_user":
			valueLines = append(valueLines, "Pausada manualmente")
		case job.accountPauseReason.Valid && job.accountPauseReason.String != "":
			valueLines = append(valueLines, fmt.Sprintf("Pausada (%s)", formatPauseReason(job.accountPauseReason.String)))
		case job.lastOutcome == "found":
			valueLines = append(valueLines, "**"+capitalizeFirst(lastOutcome)+"**")
		default:
			valueLines = append(valueLines, capitalizeFirst(lastOutcome))
		}

		if job.lastOutcome == "found" {
			vacancies := parseNotifiedVacancies(job.lastNotifiedState)
			shown := len(vacancies)
			if shown > maxVacancyBullets {
				shown = maxVacancyBullets
			}
			for _, v := range vacancies[:shown] {
				valueLines = append(valueLines, formatNotifiedVacancyBullet(v, showCursada))
			}
			if len(vacancies) > maxVacancyBullets {
				valueLines = append(valueLines, fmt.Sprintf("• _…y %d comisiones más_", len(vacancies)-maxVacancyBullets))
			}
		}

		diasText := "Todos los días"
		if len(filters.Dias) > 0 {
			diasText = strings.Join(filters.Dias, ", ")
		}
		meta := []string{filters.Turno, diasText, formatJobLocation(job.guildID, job.channelID)}
		if filters.Notificacion == "insistente" {
			meta = append(meta, "🔔 Insistente")
		}
		if len(filters.SedesExcluidas) > 0 {
			meta = append(meta, "Sin: "+strings.Join(filters.SedesExcluidas, ", "))
		}
		meta = append(meta, formatLastPollRelative(job.lastPolled))
		valueLines = append(valueLines, strings.Join(meta, " · "))

		fields = append(fields, embedField{
			Name:  fieldName,
			Value: strings.Join(valueLines, "\n"),
		})

		optLabel := truncateChoiceName(formatJobChoiceLabel(job.label, filters, materiaName))
		opt := map[string]any{
			"label": optLabel,
			"value": strconv.FormatInt(job.id, 10),
		}
		if job.id == selectedJobID {
			opt["default"] = true
			copyJob := job
			selectedJob = &copyJob
		}
		selectOptions = append(selectOptions, opt)
	}

	summaryParts := []string{}
	if activeCount > 0 {
		if activeCount == 1 {
			summaryParts = append(summaryParts, "1 activa")
		} else {
			summaryParts = append(summaryParts, fmt.Sprintf("%d activas", activeCount))
		}
	}
	if pausedCount > 0 {
		if pausedCount == 1 {
			summaryParts = append(summaryParts, "1 pausada")
		} else {
			summaryParts = append(summaryParts, fmt.Sprintf("%d pausadas", pausedCount))
		}
	}
	if foundCount > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("%d con vacantes", foundCount))
	}

	descParts := []string{}
	if len(summaryParts) > 0 {
		descParts = append(descParts, strings.Join(summaryParts, " · "))
	}
	if accountPauseReason != "" {
		descParts = append(descParts, "⚠️ Cuenta en pausa: "+formatPauseReason(accountPauseReason)+".")
	}
	if pending != "" {
		descParts = append(descParts, pending)
	}

	color := cardInfo.Color
	switch {
	case accountPauseReason == "needs_credentials" || accountPauseReason == "needs_new_start_url":
		color = cardDanger.Color
	case foundCount > 0:
		color = cardSuccess.Color
	case accountPauseReason != "" || (activeCount == 0 && pausedCount > 0):
		color = cardWarning.Color
	}

	var components []any
	if len(selectOptions) > 0 {
		components = append(components, map[string]any{
			"type": 1,
			"components": []any{map[string]any{
				"type":        3,
				"custom_id":   "estado_select",
				"placeholder": "Elegí una búsqueda para gestionar…",
				"options":     selectOptions,
			}},
		})
		actionButtons := []any{}
		if selectedJob != nil {
			idStr := strconv.FormatInt(selectedJob.id, 10)
			if selectedJob.status == "paused_by_user" {
				actionButtons = append(actionButtons, map[string]any{
					"type": 2, "style": 3, "label": "Reanudar", "custom_id": "estado_reanudar:" + idStr,
				})
			} else {
				actionButtons = append(actionButtons, map[string]any{
					"type": 2, "style": 2, "label": "Pausar", "custom_id": "estado_pausar:" + idStr,
				})
			}
			actionButtons = append(actionButtons, map[string]any{
				"type": 2, "style": 4, "label": "Detener", "custom_id": "estado_detener:" + idStr,
			})
		}
		actionButtons = append(actionButtons, map[string]any{
			"type": 2, "style": 2, "label": "Actualizar", "custom_id": "estado_refresh",
		})
		components = append(components, map[string]any{
			"type":       1,
			"components": actionButtons,
		})
	}

	resp := cardWithFields("Tus búsquedas", color, strings.Join(descParts, "\n"), fields, "", components...)
	if updateInPlace {
		resp.Type = 7
	}
	return resp, nil
}

func capitalizeFirst(s string) string {
	if s == "" {
		return ""
	}
	runes := []rune(s)
	return strings.ToUpper(string(runes[:1])) + string(runes[1:])
}

func (d CommandDispatcher) pendingSearchLine(ctx context.Context, admin bool, userID, filter string) (string, error) {
	query := `SELECT discord_user_id,COALESCE(label,''),guild_id FROM pending_searches`
	args := []any{}
	if !admin {
		query += ` WHERE discord_user_id=?`
		args = append(args, userID)
	} else if filter != "" {
		query += ` WHERE discord_user_id=?`
		args = append(args, filter)
	}
	query += ` ORDER BY created_at`
	rows, err := d.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return "", err
	}
	lines := []string{}
	for rows.Next() {
		var owner, label string
		var guildID sql.NullString
		if err = rows.Scan(&owner, &label, &guildID); err != nil {
			rows.Close()
			return "", err
		}
		if label == "" {
			label = "sin etiqueta"
		}
		if admin {
			lines = append(lines, fmt.Sprintf("⏳ %s · %s · pendiente de credenciales", d.adminIdentity(guildID.String, owner), label))
		} else {
			lines = append(lines, fmt.Sprintf("⏳ **%s** — pendiente: todavía no completaste el modal de credenciales para esta búsqueda. Volvé a intentar con `/credenciales`.", label))
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return "", err
	}
	if err = rows.Close(); err != nil {
		return "", err
	}
	separator := "\n\n"
	if admin {
		separator = "\n"
	}
	return strings.Join(lines, separator), nil
}

func (d CommandDispatcher) mutateJob(ctx context.Context, userID, action, idText string, admin bool) (InteractionResponse, error) {
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil {
		return message("Seleccioná una búsqueda válida."), nil
	}
	status := ""
	if action == "pausar" {
		status = "paused_by_user"
	}
	if action == "reanudar" {
		status = "active"
	}
	query := `UPDATE jobs SET status=? WHERE id=?`
	args := []any{status, id}
	if action == "detener" {
		query = `DELETE FROM jobs WHERE id=?`
		args = []any{id}
	}
	if !admin {
		query += ` AND discord_user_id=?`
		args = append(args, userID)
	}
	result, err := d.DB.ExecContext(ctx, query, args...)
	if err != nil {
		return InteractionResponse{}, err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return card(cardDanger, "No encontré esa búsqueda o no te pertenece."), nil
	}
	if d.OnJobsChanged != nil {
		d.OnJobsChanged()
	}
	if action == "reanudar" && d.OnJobCreated != nil {
		d.OnJobCreated(strconv.FormatInt(id, 10))
	}
	if action == "detener" {
		status = "detenida"
	}
	return message(fmt.Sprintf("Búsqueda #%d: %s.", id, status)), nil
}

func (d CommandDispatcher) adminStats(ctx context.Context) (InteractionResponse, error) {
	var users, jobs, paused, history int
	for _, item := range []struct {
		q string
		v *int
	}{{`SELECT COUNT(*) FROM users`, &users}, {`SELECT COUNT(*) FROM jobs`, &jobs}, {`SELECT COUNT(*) FROM users WHERE pause_reason IS NOT NULL`, &paused}, {`SELECT COUNT(*) FROM poll_outcome_history`, &history}} {
		if err := d.DB.QueryRowContext(ctx, item.q).Scan(item.v); err != nil {
			return InteractionResponse{}, err
		}
	}
	stats := d.sysStats()(d.DBPath)
	fields := []embedField{
		{Name: "Usuarios", Value: strconv.Itoa(users), Inline: true},
		{Name: "Búsquedas", Value: strconv.Itoa(jobs), Inline: true},
		{Name: "Cuentas pausadas", Value: strconv.Itoa(paused), Inline: true},
		{Name: "Resultados registrados", Value: strconv.Itoa(history), Inline: true},
		{Name: "RAM del proceso", Value: sysstats.FormatOrUnavailable(stats.RSSAvailable, stats.RSSBytes), Inline: true},
		{Name: "Swap del proceso", Value: sysstats.FormatOrUnavailable(stats.SwapAvailable, stats.SwapBytes), Inline: true},
		{Name: "Tamaño de la base de datos", Value: sysstats.FormatOrUnavailable(stats.DBSizeAvailable, stats.DBSizeBytes), Inline: true},
	}
	return cardWithFields("Estadísticas del bot", cardInfo.Color, "", fields, ""), nil
}

func (d CommandDispatcher) adminUserStats(ctx context.Context, guildID, userID string) (InteractionResponse, error) {
	if userID == "" {
		return message("Seleccioná un usuario."), nil
	}
	var jobs, commands int
	var reason sql.NullString
	err := d.DB.QueryRowContext(ctx, `SELECT pause_reason FROM users WHERE discord_user_id=?`, userID).Scan(&reason)
	if err == sql.ErrNoRows {
		return message("La cuenta no está registrada."), nil
	}
	if err != nil {
		return InteractionResponse{}, err
	}
	_ = d.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE discord_user_id=?`, userID).Scan(&jobs)
	_ = d.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM command_log WHERE discord_user_id=?`, userID).Scan(&commands)
	pause := "Sin pausa"
	color := cardInfo.Color
	if reason.Valid && reason.String != "" {
		pause = formatPauseReason(reason.String)
		color = cardWarning.Color
	}
	fields := []embedField{
		{Name: "Búsquedas", Value: strconv.Itoa(jobs), Inline: true},
		{Name: "Comandos", Value: strconv.Itoa(commands), Inline: true},
		{Name: "Pausa", Value: pause, Inline: true},
	}
	return cardWithFields("Estadísticas de cuenta", color, "**Usuario:** "+d.adminIdentity(guildID, userID), fields, ""), nil
}

// superadminAgregar grants admin-* access to targetID by upserting a row in
// the admins table (added_by is always the super-admin authenticated by
// DispatchInteraction's earlier gate, never a client-supplied value -- see
// T-260730-gav-03). Rejects targetID == d.SuperAdminID: the super-admin's
// access never depends on this table, so a row for it would be redundant
// (T-260730-gav-05).
func (d CommandDispatcher) superadminAgregar(ctx context.Context, superAdminID, targetID string) (InteractionResponse, error) {
	if targetID == "" {
		return message("Seleccioná un usuario."), nil
	}
	if targetID == d.SuperAdminID {
		return message("El super-admin ya tiene acceso de administrador siempre; no hace falta ni se permite agregarlo a la tabla admins."), nil
	}
	_, err := d.DB.ExecContext(ctx, `INSERT INTO admins(discord_user_id,added_by,created_at) VALUES(?,?,?) ON CONFLICT(discord_user_id) DO UPDATE SET added_by=excluded.added_by,created_at=excluded.created_at`, targetID, superAdminID, time.Now().UnixMilli())
	if err != nil {
		return InteractionResponse{}, err
	}
	return message(fmt.Sprintf("Agregué a <@%s> como admin.", targetID)), nil
}

// superadminEliminar revokes targetID's row in the admins table, if any.
// Rejects targetID == d.SuperAdminID for the same reason as
// superadminAgregar: the super-admin's access is never sourced from this
// table.
func (d CommandDispatcher) superadminEliminar(ctx context.Context, _, targetID string) (InteractionResponse, error) {
	if targetID == "" {
		return message("Seleccioná un usuario."), nil
	}
	if targetID == d.SuperAdminID {
		return message("El super-admin ya tiene acceso de administrador siempre; no hace falta ni se permite eliminarlo de la tabla admins."), nil
	}
	result, err := d.DB.ExecContext(ctx, `DELETE FROM admins WHERE discord_user_id=?`, targetID)
	if err != nil {
		return InteractionResponse{}, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return InteractionResponse{}, err
	}
	if n == 0 {
		return message(fmt.Sprintf("<@%s> no estaba en la tabla de admins.", targetID)), nil
	}
	return message(fmt.Sprintf("<@%s> ya no es admin.", targetID)), nil
}

// adminBan pauses every active search of targetID by upserting
// users.pause_reason='banned', reusing the exact same column
// needs_credentials/needs_new_start_url/rate_limited already use to exclude
// an account from scheduler polling (accountPaused, scheduler.go). It never
// touches jobs or credentials, so the target's searches and stored
// credentials survive untouched, and it works even when targetID has never
// had a row in users (never saved credentials).
func (d CommandDispatcher) adminBan(ctx context.Context, targetID string) (InteractionResponse, error) {
	if targetID == "" {
		return message("Seleccioná un usuario."), nil
	}
	now := time.Now().UnixMilli()
	_, err := d.DB.ExecContext(ctx, `INSERT INTO users(discord_user_id,pause_reason,pause_until,created_at,updated_at) VALUES(?,'banned',NULL,?,?) ON CONFLICT(discord_user_id) DO UPDATE SET pause_reason='banned',pause_until=NULL,updated_at=excluded.updated_at`, targetID, now, now)
	if err != nil {
		return InteractionResponse{}, err
	}
	return message(fmt.Sprintf("Bloqueé a <@%s>. Sus búsquedas quedaron pausadas, sin borrarse.", targetID)), nil
}

// adminUnban clears users.pause_reason for targetID only when its current
// value is exactly 'banned' (WHERE pause_reason='banned', same
// reversibility guard submitManualStartURL uses for needs_new_start_url):
// if the account's pause reason changed to a real one (e.g.
// needs_credentials) after the ban, adminUnban must not silently clobber
// it -- see decisión 2, 260730-gvy.
func (d CommandDispatcher) adminUnban(ctx context.Context, targetID string) (InteractionResponse, error) {
	if targetID == "" {
		return message("Seleccioná un usuario."), nil
	}
	now := time.Now().UnixMilli()
	result, err := d.DB.ExecContext(ctx, `UPDATE users SET pause_reason=NULL,updated_at=? WHERE discord_user_id=? AND pause_reason='banned'`, now, targetID)
	if err != nil {
		return InteractionResponse{}, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return InteractionResponse{}, err
	}
	if affected > 0 {
		return message(fmt.Sprintf("Desbloqueé a <@%s>. Sus búsquedas se reanudan en el próximo sondeo.", targetID)), nil
	}
	var reason sql.NullString
	err = d.DB.QueryRowContext(ctx, `SELECT pause_reason FROM users WHERE discord_user_id=?`, targetID).Scan(&reason)
	if err == sql.ErrNoRows {
		return message(fmt.Sprintf("<@%s> no está registrado.", targetID)), nil
	}
	if err != nil {
		return InteractionResponse{}, err
	}
	if reason.Valid && reason.String != "" {
		return message(fmt.Sprintf("<@%s> no estaba bloqueado por admin-ban; su pausa actual es por otro motivo (%s) y no la modifiqué.", targetID, reason.String)), nil
	}
	return message(fmt.Sprintf("<@%s> no estaba bloqueado.", targetID)), nil
}

func (d CommandDispatcher) autocomplete(ctx context.Context, userID string, in Interaction) (InteractionResponse, error) {
	admin := strings.HasPrefix(in.Data.Name, "admin-")
	if admin {
		ok, err := d.isAdmin(ctx, userID)
		if err != nil {
			return InteractionResponse{}, err
		}
		if !ok {
			return InteractionResponse{Type: 8, Data: map[string]any{"choices": []any{}}}, nil
		}
	}
	choices := []any{}
	for _, option := range in.Data.Options {
		if option.Name == "cod_materia" && (option.Focused || in.Data.Name == "buscar") {
			queryText := foldSearchText(fmt.Sprint(option.Value))
			if option.Value == nil {
				queryText = ""
			}
			rows, err := d.DB.QueryContext(ctx, `SELECT codigo, nombre FROM materias ORDER BY codigo`)
			if err != nil {
				return InteractionResponse{}, err
			}
			defer rows.Close()
			for rows.Next() {
				var codigo, nombre string
				if err = rows.Scan(&codigo, &nombre); err != nil {
					return InteractionResponse{}, err
				}
				if queryText != "" {
					haystack := foldSearchText(codigo + " " + nombre)
					if !strings.Contains(haystack, queryText) {
						continue
					}
				}
				label := codigo
				if strings.TrimSpace(nombre) != "" {
					label = codigo + " - " + strings.TrimSpace(nombre)
				}
				choices = append(choices, map[string]any{"name": truncateChoiceName(label), "value": codigo})
				if len(choices) >= 25 {
					break
				}
			}
			return InteractionResponse{Type: 8, Data: map[string]any{"choices": choices}}, rows.Err()
		}
		if option.Name == "usuario" {
			rows, err := d.DB.QueryContext(ctx, `SELECT discord_user_id FROM users ORDER BY discord_user_id LIMIT 25`)
			if err != nil {
				return InteractionResponse{}, err
			}
			defer rows.Close()
			for rows.Next() {
				var account string
				if err = rows.Scan(&account); err != nil {
					return InteractionResponse{}, err
				}
				choices = append(choices, map[string]any{"name": truncateChoiceName(d.adminIdentity(in.GuildID, account)), "value": account})
			}
			return InteractionResponse{Type: 8, Data: map[string]any{"choices": choices}}, rows.Err()
		}
	}
	type jobChoiceRow struct {
		id           int
		owner, label string
		guildID      sql.NullString
		rawFilters   string
	}

	query := `SELECT id,discord_user_id,COALESCE(label,''),guild_id,filtros_json FROM jobs`
	args := []any{}
	if !admin {
		query += ` WHERE discord_user_id=?`
		args = append(args, userID)
	}
	query += ` ORDER BY id DESC LIMIT 25`
	rows, err := d.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return InteractionResponse{}, err
	}
	jobs := make([]jobChoiceRow, 0, 25)
	for rows.Next() {
		var job jobChoiceRow
		if err = rows.Scan(&job.id, &job.owner, &job.label, &job.guildID, &job.rawFilters); err != nil {
			rows.Close()
			return InteractionResponse{}, err
		}
		jobs = append(jobs, job)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return InteractionResponse{}, err
	}
	if err = rows.Close(); err != nil {
		return InteractionResponse{}, err
	}

	// rows is drained to memory and closed above, BEFORE this loop's nested
	// lookupMateriaNombre query -- same single-connection pattern estado()
	// already resolved (store.Open's SetMaxOpenConns(1) hangs forever on a
	// nested query while the outer *sql.Rows is still open).
	for _, job := range jobs {
		filters := parseJobFilters(job.rawFilters)
		materiaNombre := lookupMateriaNombre(ctx, d.DB, filters.MateriaCodigo)
		detail := formatJobChoiceLabel(job.label, filters, materiaNombre)
		var name string
		if admin {
			name = fmt.Sprintf("#%d %s · %s", job.id, detail, d.adminIdentity(job.guildID.String, job.owner))
		} else {
			name = detail
		}
		choices = append(choices, map[string]any{"name": truncateChoiceName(name), "value": strconv.Itoa(job.id)})
	}
	return InteractionResponse{Type: 8, Data: map[string]any{"choices": choices}}, nil
}

func (d CommandDispatcher) adminIdentity(guildID, userID string) string {
	name := userID
	if d.IdentityResolver != nil {
		name = strings.TrimSpace(d.IdentityResolver.ResolveIdentity(guildID, userID))
	}
	if name == "" || name == userID {
		return escapeDiscordIdentity(userID)
	}
	return fmt.Sprintf("%s (%s)", escapeDiscordIdentity(name), escapeDiscordIdentity(userID))
}

func escapeDiscordIdentity(value string) string {
	return strings.NewReplacer(
		`\`, `\\`, "*", `\*`, "_", `\_`, "~", `\~`, "`", "\\`",
		"|", `\|`, ">", `\>`, "<", `\<`,
	).Replace(value)
}

func truncateChoiceName(value string) string {
	if utf8.RuneCountInString(value) <= 100 {
		return value
	}
	return string([]rune(value)[:99]) + "…"
}

// foldSearchText lowercases and strips common Spanish diacritics so typing
// "algebra" or "programacion" matches "ÁLGEBRA" and "PROGRAMACIÓN".
func foldSearchText(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.NewReplacer(
		"á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u",
	).Replace(s)
}

func (d CommandDispatcher) logCommand(ctx context.Context, userID, name, guild string) error {
	_, err := d.DB.ExecContext(ctx, `INSERT INTO command_log(discord_user_id,command_name,guild_id,created_at) VALUES(?,?,?,?)`, userID, name, nullable(guild), time.Now().UnixMilli())
	return err
}
func nullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func stringOption(options []Option, name string) string {
	for _, o := range options {
		if o.Name == name {
			return fmt.Sprint(o.Value)
		}
	}
	return ""
}
func csvValues(value string, upper bool) []string {
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if upper {
			part = strings.ToUpper(part)
		}
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// isAdmin is the sole authorization mechanism for the admin-* commands
// (see CommandDispatcher's doc comment). userID satisfies it either by
// being the fixed super-admin (SuperAdminID, compared exactly -- an empty
// SuperAdminID never matches an empty userID) or by having a row in the
// admins table. It never reads Member.Permissions or any other
// Discord-supplied permission bit.
func (d CommandDispatcher) isAdmin(ctx context.Context, userID string) (bool, error) {
	if d.SuperAdminID != "" && userID == d.SuperAdminID {
		return true, nil
	}
	var count int
	if err := d.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM admins WHERE discord_user_id=?`, userID).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// actorBlocked reports whether userID's own account currently has
// pause_reason='banned' (set only by adminBan). A missing row (never
// registered) or a nil DB is treated as "not blocked" -- there is nothing
// to gate for an account that was never banned. Only the exact value
// 'banned' blocks: any other pause reason (needs_credentials, rate_limited,
// etc.) is an unrelated scheduler pause and must not silence the actor.
func (d CommandDispatcher) actorBlocked(ctx context.Context, userID string) (bool, error) {
	if d.DB == nil {
		return false, nil
	}
	var reason sql.NullString
	err := d.DB.QueryRowContext(ctx, `SELECT pause_reason FROM users WHERE discord_user_id=?`, userID).Scan(&reason)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return reason.String == "banned", nil
}
