package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	credentialcrypto "github.com/Ogstra/uade-bot/internal/crypto"
	"github.com/Ogstra/uade-bot/internal/discordrest"
	"github.com/Ogstra/uade-bot/internal/scheduler"
	"github.com/Ogstra/uade-bot/internal/sso"
	"github.com/Ogstra/uade-bot/internal/uade"
	"github.com/disgoorg/disgo/discord"
)

type Runtime struct {
	DB           *sql.DB
	MasterKey    string
	SSOPortalURL string
	Scheduler    *scheduler.Scheduler
	ctx          context.Context
	cancel       context.CancelFunc
	interval     time.Duration
	// relink is injectable so tests can substitute a fake without hitting a
	// real UADE/Microsoft host; production wiring defaults it to sso.Relink.
	relink          func(ctx context.Context, client *http.Client, portalURL, user, password string) (sso.Result, error)
	catalogResolver func(context.Context, credentialcrypto.Credentials, string) (string, error)
	// turnosFetcher reads a listing's turno combo. Injectable like
	// catalogResolver; production wiring defaults it to fetchTurnos.
	turnosFetcher func(context.Context, credentialcrypto.Credentials) ([]string, error)

	// closedPeriods remembers, per account and period, until when a relink
	// found enrollment open for another period but not this one. Searches
	// for that period skip the portal until then instead of relinking on
	// every poll. In memory only: a restart simply relinks once.
	closedMu      sync.Mutex
	closedPeriods map[string]time.Time
	// now is the clock for the closed-period window. Nil means time.Now;
	// tests inject one so the window can be exercised without waiting.
	now func() time.Time
}

func (r *Runtime) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

type filters struct {
	MateriaCodigo  string   `json:"materiaCodigo"`
	Ofrecimiento   string   `json:"ofrecimiento"`
	Turno          string   `json:"turno"`
	Dias           []string `json:"dias"`
	SedesExcluidas []string `json:"sedesExcluidas"`
	// Periodo is "verano" for the summer listing; empty or "cuatrimestre"
	// for the regular term (every search created before periods existed).
	Periodo      string `json:"periodo,omitempty"`
	Notificacion string `json:"notificacion,omitempty"`
}

type discordSender interface {
	SendDM(user, content, nonce string, components ...discord.LayoutComponent) error
	SendMention(channel, owner, content, nonce string, components ...discord.LayoutComponent) error
	SendDMCard(user string, card discordrest.Card, content, nonce string, components ...discord.LayoutComponent) error
	SendMentionCard(channel, owner string, card discordrest.Card, content, nonce string, components ...discord.LayoutComponent) error
}

// eventCard picks the frame an event arrives in. The color is the whole
// point: a green card in a DM list is a vacancy worth acting on right now,
// yellow is the bot waiting on UADE, red is something only the user can fix.
func eventCard(event scheduler.Event) discordrest.Card {
	switch event.Kind {
	case "vacancy":
		if event.Updated {
			return discordrest.CardVacancyUpdate
		}
		return discordrest.CardVacancy
	case "vacancy_reminder":
		return discordrest.CardVacancyReminder
	case "vacancy_gone":
		return discordrest.CardVacancyGone
	case "account_resumed":
		return discordrest.CardResumed
	case "account_pause":
		if event.Reason == "inscripciones_cerradas" {
			return discordrest.CardPaused
		}
		return discordrest.CardAction
	default:
		return discordrest.CardInfo
	}
}

// stripLeadingMention removes the "<@id>\n" prefix notificationMessages puts
// at the head of a channel fragment. The mention has to move out of the
// embed to still ping (Discord does not notify from embed bodies), and
// SendMentionCard re-adds it as the message content. The fragment's stored
// content -- and therefore its fingerprint and nonce -- is deliberately left
// untouched, so switching to cards does not invalidate deliveries already
// recorded against the old format.
func stripLeadingMention(content, account string) string {
	return strings.TrimPrefix(content, "<@"+account+">\n")
}

type notificationProgressStore interface {
	DeliveredNotificationFragments(context.Context, string, string) ([]scheduler.NotificationFragment, error)
	MarkNotificationFragmentDelivered(context.Context, string, string, scheduler.NotificationFragment) error
}

type outboundNotifier struct {
	discord  discordSender
	progress notificationProgressStore
}

const discordContentLimit = 2000

type notificationRoute string

const (
	notificationRouteDM      notificationRoute = "dm"
	notificationRouteChannel notificationRoute = "channel"
)

type notificationMessage struct {
	Content             string
	Components          []discord.LayoutComponent
	FragmentIndex       int
	FragmentCount       int
	FragmentFingerprint string
	Nonce               string
}

func (n outboundNotifier) Notify(ctx context.Context, event scheduler.Event) error {
	if event.Kind == "vacancy" || event.Kind == "vacancy_gone" || event.Kind == "vacancy_reminder" {
		if n.progress != nil && event.DeliveryKey == "" {
			return errors.New("notification delivery key is required")
		}
		delivered := make(map[string]scheduler.NotificationFragment)
		if n.progress != nil {
			fragments, err := n.progress.DeliveredNotificationFragments(ctx, event.Job.ID, event.DeliveryKey)
			if err != nil {
				log.Printf("notification progress unavailable job=%s", event.Job.ID)
				return errors.New("notification progress unavailable")
			}
			for _, fragment := range fragments {
				delivered[notificationFragmentKey(notificationRoute(fragment.Route), fragment.FragmentIndex)] = fragment
			}
		}

		routes := []notificationRoute{notificationRouteDM}
		if event.Job.Channel != "" {
			routes = append(routes, notificationRouteChannel)
		}
		var routeErrors []error
		for _, route := range routes {
			messages := notificationMessages(event, route)
			for _, message := range messages {
				key := notificationFragmentKey(route, message.FragmentIndex)
				if previous, ok := delivered[key]; ok {
					if previous.FragmentCount != message.FragmentCount || previous.FragmentFingerprint != message.FragmentFingerprint {
						log.Printf("notification delivery conflict job=%s route=%s", event.Job.ID, route)
						routeErrors = append(routeErrors, fmt.Errorf("notification delivery conflict route=%s", route))
						break
					}
					continue
				}
				var sendErr error
				card := eventCard(event)
				if route == notificationRouteChannel {
					sendErr = n.discord.SendMentionCard(event.Job.Channel, event.Job.Account, card, stripLeadingMention(message.Content, event.Job.Account), message.Nonce, message.Components...)
				} else {
					sendErr = n.discord.SendDMCard(event.Job.Account, card, message.Content, message.Nonce, message.Components...)
				}
				if sendErr != nil {
					log.Printf("notification delivery failed job=%s route=%s", event.Job.ID, route)
					routeErrors = append(routeErrors, fmt.Errorf("notification delivery failed route=%s", route))
					break
				}
				fragment := scheduler.NotificationFragment{
					Route:               string(route),
					FragmentIndex:       message.FragmentIndex,
					FragmentCount:       message.FragmentCount,
					FragmentFingerprint: message.FragmentFingerprint,
					DeliveredAt:         time.Now().UTC(),
				}
				if n.progress != nil {
					if err := n.progress.MarkNotificationFragmentDelivered(ctx, event.Job.ID, event.DeliveryKey, fragment); err != nil {
						log.Printf("notification progress mark failed job=%s route=%s", event.Job.ID, route)
						routeErrors = append(routeErrors, fmt.Errorf("notification progress mark failed route=%s", route))
						break
					}
				}
				delivered[key] = fragment
			}
		}
		return errors.Join(routeErrors...)
	}
	content := notificationText(event)
	return n.discord.SendDMCard(event.Job.Account, eventCard(event), content, "")
}

func notificationMessages(event scheduler.Event, route notificationRoute) []notificationMessage {
	mention := ""
	if route == notificationRouteChannel {
		mention = "<@" + event.Job.Account + ">\n"
	}
	contents := splitNotificationContent(notificationText(event), mention)
	messages := make([]notificationMessage, len(contents))
	for i, content := range contents {
		target := event.Job.Account
		if route == notificationRouteChannel {
			target = event.Job.Channel
		}
		var components []discord.LayoutComponent
		if i == len(contents)-1 {
			if event.Kind == "vacancy_reminder" || (event.Kind == "vacancy" && event.Job.NotifyMode == scheduler.NotifyModeInsistent) {
				components = []discord.LayoutComponent{discordrest.VacancyInsistentActionRow(event.Job.ID)}
			} else {
				components = []discord.LayoutComponent{discordrest.VacancyActionRow(event.Job.ID)}
			}
		}
		fingerprint := sha256.Sum256([]byte(content))
		messages[i] = notificationMessage{
			Content:             content,
			Components:          components,
			FragmentIndex:       i,
			FragmentCount:       len(contents),
			FragmentFingerprint: hex.EncodeToString(fingerprint[:]),
			Nonce:               notificationFragmentNonce(event, route, target, i, len(contents), content, components),
		}
	}
	return messages
}

func notificationFragmentKey(route notificationRoute, index int) string {
	return fmt.Sprintf("%s/%d", route, index)
}

func notificationFragmentNonce(event scheduler.Event, route notificationRoute, target string, index, count int, content string, components []discord.LayoutComponent) string {
	hash := sha256.New()
	writeNotificationIdentityString(hash, "uade-notification-fragment-nonce-v2")
	writeNotificationIdentityString(hash, event.Kind)
	writeNotificationIdentityString(hash, event.DeliveryKey)
	writeNotificationIdentityString(hash, event.Job.ID)
	writeNotificationIdentityString(hash, string(route))
	writeNotificationIdentityString(hash, target)
	writeNotificationIdentityString(hash, strconv.Itoa(index))
	writeNotificationIdentityString(hash, strconv.Itoa(count))
	writeNotificationIdentityString(hash, content)
	writeNotificationIdentityString(hash, strconv.Itoa(len(components)))
	for _, component := range components {
		encoded, err := json.Marshal(component)
		if err != nil {
			panic("notification component is not serializable")
		}
		writeNotificationIdentityBytes(hash, encoded)
	}
	return "uade-" + hex.EncodeToString(hash.Sum(nil))[:20]
}

type notificationIdentityWriter interface {
	Write([]byte) (int, error)
}

func writeNotificationIdentityString(writer notificationIdentityWriter, value string) {
	writeNotificationIdentityBytes(writer, []byte(value))
}

func writeNotificationIdentityBytes(writer notificationIdentityWriter, value []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = writer.Write(length[:])
	_, _ = writer.Write(value)
}

func splitNotificationContent(payload, firstPrefix string) []string {
	if utf8.RuneCountInString(firstPrefix)+utf8.RuneCountInString(payload) <= discordContentLimit {
		return []string{firstPrefix + payload}
	}
	runes := []rune(payload)
	for expectedCount := 1; ; {
		contents := make([]string, 0, expectedCount)
		position := 0
		for index := 1; position < len(runes) || (len(runes) == 0 && index == 1); index++ {
			prefix := fmt.Sprintf("⟦parte %d/%d⟧\n", index, expectedCount)
			if index == 1 {
				prefix = firstPrefix + prefix
			}
			capacity := discordContentLimit - utf8.RuneCountInString(prefix)
			if capacity <= 0 {
				panic("notification fragment prefix exceeds Discord content limit")
			}
			end := position + capacity
			if end > len(runes) {
				end = len(runes)
			}
			contents = append(contents, prefix+string(runes[position:end]))
			position = end
		}
		if len(contents) == expectedCount {
			return contents
		}
		expectedCount = len(contents)
	}
}

func notificationText(event scheduler.Event) string {
	if event.Kind == "account_resumed" {
		return "Las inscripciones de UADE volvieron a abrir. Tus búsquedas ya están corriendo de nuevo, no tenés que hacer nada."
	}
	if event.Kind == "account_pause" {
		switch event.Reason {
		case "needs_credentials":
			return "Pausé tus búsquedas: UADE rechazó las credenciales. Actualizalas con /credenciales."
		case "needs_new_start_url":
			return "Pausé tus búsquedas: no pude renovar automáticamente tu link de inscripción (puede requerir verificación adicional de tu cuenta). Volvé a correr /credenciales para reintentarlo."
		case "inscripciones_cerradas":
			// Deliberately asks for nothing: during a closed period there is
			// no action that would help, and the previous behavior (telling
			// everyone to relink) was the bug this replaces.
			return "UADE no tiene inscripciones abiertas en este momento, así que puse tus búsquedas en espera. Quedan guardadas y las reactivo sola cuando el período vuelva a abrir: te aviso ahí mismo."
		default:
			return "Pausé temporalmente tus búsquedas de UADE."
		}
	}
	identity := notificationIdentity(event.Job, event.Outcome)
	periodo := sso.ParsePeriodo(event.Job.Periodo)
	periodoSuffix := ""
	if periodo != sso.PeriodoCuatrimestre {
		periodoSuffix = " (" + periodo.Label() + ")"
	}
	if event.Kind == "vacancy_gone" {
		return fmt.Sprintf("Se agotaron las vacantes para **%s**%s (0 cupos). Sigo buscando y te aviso si vuelven a aparecer.", identity, periodoSuffix)
	}
	header := fmt.Sprintf("Se encontro una vacante para **%s**%s.", identity, periodoSuffix)
	if event.Kind == "vacancy_reminder" {
		header = fmt.Sprintf("🔔 Recordatorio (%d/%d): siguen disponibles las vacantes para **%s**%s.", event.ReminderIndex, event.ReminderTotal, identity, periodoSuffix)
	} else if event.Updated {
		header = fmt.Sprintf("Cambiaron las vacantes para **%s**%s.", identity, periodoSuffix)
	}
	showFechaCursada := periodo == sso.PeriodoVerano || periodo == sso.PeriodoMRI
	lines := []string{header}
	for _, vacancy := range event.Outcome.Vacancies {
		lines = append(lines, "")
		days := make([]string, 0, len(vacancy.Dias))
		for _, day := range vacancy.Dias {
			days = append(days, escapeDiscordText(day))
		}
		lines = append(lines,
			fmt.Sprintf("**Materia:** %s", escapeDiscordText(vacancy.Materia)),
			fmt.Sprintf("**Turno:** %s", escapeDiscordText(vacancy.Turno)),
			fmt.Sprintf("**Sede:** %s", escapeDiscordText(vacancy.Sede)),
			fmt.Sprintf("**Horario:** %s", escapeDiscordText(vacancy.Horario)),
			fmt.Sprintf("**Dias:** %s", strings.Join(days, ", ")),
		)
		if showFechaCursada && strings.TrimSpace(vacancy.FechaCursada) != "" {
			lines = append(lines, fmt.Sprintf("**Cursada:** %s", escapeDiscordText(vacancy.FechaCursada)))
		}
		cuposLine := fmt.Sprintf("**%d cupos**", vacancy.Cupos)
		if vacancy.PriorCupos > 0 && vacancy.PriorCupos != vacancy.Cupos {
			arrow := "📈"
			if vacancy.Cupos < vacancy.PriorCupos {
				arrow = "📉"
			}
			cuposLine = fmt.Sprintf("%s **%d cupos** (antes %d)", arrow, vacancy.Cupos, vacancy.PriorCupos)
		}
		lines = append(lines, cuposLine)
	}
	return strings.Join(lines, "\n")
}

func notificationIdentity(job scheduler.Job, outcome scheduler.Outcome) string {
	code := escapeDiscordText(job.MateriaCodigo)
	materia := code
	foundName := false
	for _, vacancy := range outcome.Vacancies {
		if name := strings.TrimSpace(vacancy.Materia); name != "" {
			materia += " - " + escapeDiscordText(name)
			foundName = true
			break
		}
	}
	if !foundName {
		if name := strings.TrimSpace(outcome.MateriaNombre); name != "" {
			materia += " - " + escapeDiscordText(name)
		}
	}
	label := strings.TrimSpace(job.Label)
	if label == "" || label == job.MateriaCodigo {
		return materia
	}
	return escapeDiscordText(label) + " - " + materia
}

// escapeDiscordText keeps user/UADE-controlled values readable while making
// Discord mentions and Markdown delimiters inert. Structural Markdown in the
// formatter itself is intentionally added only after each value is escaped.
func escapeDiscordText(value string) string {
	replacer := strings.NewReplacer(
		`\`, `\\`,
		`*`, `\*`,
		`_`, `\_`,
		`~`, `\~`,
		"`", "\\`",
		`|`, `\|`,
		`>`, `\>`,
		`[`, `\[`,
		`]`, `\]`,
		"@", "@\u200b",
	)
	return replacer.Replace(value)
}

func NewRuntime(parent context.Context, db *sql.DB, masterKey, discordToken, ssoPortalURL string, interval time.Duration, concurrency int) (*Runtime, error) {
	if db == nil || masterKey == "" {
		return nil, errors.New("runtime requires database and credentials master key")
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ctx, cancel := context.WithCancel(parent)
	store := scheduler.SQLStore{DB: db}
	options := []scheduler.Option{scheduler.WithStore(store)}
	if discordToken != "" {
		options = append(options, scheduler.WithNotifier(&scheduler.ThrottledNotifier{Next: outboundNotifier{discord: discordrest.New(discordToken), progress: store}, Delay: 250 * time.Millisecond}))
	}
	runtime := &Runtime{DB: db, MasterKey: masterKey, SSOPortalURL: ssoPortalURL, Scheduler: scheduler.New(concurrency, options...), ctx: ctx, cancel: cancel, interval: interval, relink: sso.Relink}
	runtime.catalogResolver = runtime.resolveMateriaCatalog
	if _, err := runtime.Scheduler.Reconcile(ctx, runtime.job); err != nil {
		cancel()
		return nil, err
	}
	return runtime, nil
}

// ResolveMateria decrypts the account credentials and performs the bounded
// UADE catalog lookup used by /buscar before the job becomes scheduler-visible.
func (r *Runtime) ResolveMateria(ctx context.Context, account, code, periodo string) (string, error) {
	credentials, err := r.listingCredentials(ctx, account, periodo)
	if err != nil {
		return "", err
	}
	resolver := r.catalogResolver
	if resolver == nil {
		resolver = r.resolveMateriaCatalog
	}
	return resolver(ctx, credentials, code)
}

// TurnosDisponibles returns the turnos the account's listing for periodo
// offers, read from that listing's own form. /buscar checks the requested
// turno against it, because a turno the combo does not offer makes every
// later poll fail to build the search form -- silently, as search_failed.
func (r *Runtime) TurnosDisponibles(ctx context.Context, account, periodo string) ([]string, error) {
	credentials, err := r.listingCredentials(ctx, account, periodo)
	if err != nil {
		return nil, err
	}
	fetch := r.turnosFetcher
	if fetch == nil {
		fetch = r.fetchTurnos
	}
	return fetch(ctx, credentials)
}

// listingCredentials decrypts the account's credentials and points
// UADEStartURL at periodo's listing, relinking first when that listing has
// no usable link stored. Both the catalog lookup and the turno lookup read
// UADEStartURL, so they always see the listing that was asked for.
func (r *Runtime) listingCredentials(ctx context.Context, account, periodo string) (credentialcrypto.Credentials, error) {
	var encrypted credentialcrypto.Ciphertext
	if err := r.DB.QueryRowContext(ctx, `SELECT ciphertext,iv,auth_tag FROM credentials WHERE discord_user_id=?`, account).Scan(&encrypted.Ciphertext, &encrypted.IV, &encrypted.AuthTag); err != nil {
		return credentialcrypto.Credentials{}, err
	}
	credentials, err := credentialcrypto.Decrypt(r.MasterKey, account, encrypted)
	if err != nil {
		return credentialcrypto.Credentials{}, err
	}
	selected := sso.ParsePeriodo(periodo)
	if _, err = parseStartURL(credentials.StartURLFor(string(selected))); err != nil {
		healed, healErr := r.healStartURL(ctx, account, credentials, selected)
		if healErr != nil {
			return credentialcrypto.Credentials{}, healErr
		}
		credentials.SetStartURL(string(selected), healed)
	}
	credentials.UADEStartURL = credentials.StartURLFor(string(selected))
	return credentials, nil
}

func (r *Runtime) fetchTurnos(ctx context.Context, credentials credentialcrypto.Credentials) ([]string, error) {
	start, err := parseStartURL(credentials.UADEStartURL)
	if err != nil {
		return nil, err
	}
	client, err := uade.NewClient(start.Scheme + "://" + start.Host)
	if err != nil {
		return nil, err
	}
	return client.Turnos(ctx, credentials.UADEStartURL, credentials.UADEUsername, credentials.UADEPassword)
}

func (r *Runtime) resolveMateriaCatalog(ctx context.Context, credentials credentialcrypto.Credentials, code string) (string, error) {
	start, err := parseStartURL(credentials.UADEStartURL)
	if err != nil {
		return "", err
	}
	client, err := uade.NewClient(start.Scheme + "://" + start.Host)
	if err != nil {
		return "", err
	}
	return client.ResolveMateria(ctx, credentials.UADEStartURL, credentials.UADEUsername, credentials.UADEPassword, code)
}

// recoverGoroutine converts a panic in the current goroutine into a log line
// instead of letting it crash the process. Callers defer it as the first
// statement of a goroutine body (or, for Start's ticker loop, of safeTick --
// scoped to one tick, never the whole outer goroutine, so a recovered panic
// does not silently stop all future ticks). See CR-01 in 03.3-REVIEW.md.
//
// The value returned by recover() is used only to decide whether a panic
// occurred; it is never formatted, wrapped, returned, or logged. A panic
// can originate from dependencies handling UADE credentials, Discord
// tokens, or start URLs, so the recovered value itself must never reach a
// log sink (D-06/GO-02, T-03.3-13-01). Only a fixed marker plus the
// caller's static stage name is logged.
func recoverGoroutine(name string) {
	if recover() != nil {
		log.Printf("runtime goroutine panic recovered stage=%s", name)
	}
}

// safeTick runs one scheduler tick (reconcile + RunOnce). It is extracted out
// of Start's ticker case so a panic here is recovered without ever stopping
// the ticker's outer for/select loop -- the next tick still fires.
func (r *Runtime) safeTick() {
	defer recoverGoroutine("runtime.tick")
	if _, err := r.Scheduler.Reconcile(r.ctx, r.job); err != nil {
		log.Printf("scheduler reconcile failed: %v", err)
		return
	}
	if err := r.Scheduler.RunOnce(r.ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("scheduler tick failed: %v", err)
	}
}

func (r *Runtime) Start() {
	go func() {
		ticker := time.NewTicker(r.interval)
		defer ticker.Stop()
		for {
			select {
			case <-r.ctx.Done():
				return
			case <-ticker.C:
				r.safeTick()
			}
		}
	}()
}

func (r *Runtime) Close() {
	r.cancel()
	r.Scheduler.Wait()
}

func (r *Runtime) JobCreated(id string) {
	go func() {
		defer recoverGoroutine("runtime.JobCreated")
		if _, err := r.Scheduler.Reconcile(r.ctx, r.job); err != nil {
			log.Printf("scheduler reconcile after job creation failed: %v", err)
			return
		}
		r.Scheduler.PollNow(r.ctx, id)
	}()
}

// PrepareAccount completes the remote UADE relink before callers resolve a
// pending materia. The caller owns a bounded context; shutdown is also folded
// in so detached credential activation cannot outlive Runtime.Close.
func (r *Runtime) PrepareAccount(ctx context.Context, account string) error {
	combined, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(r.ctx, cancel)
	defer func() {
		stop()
		cancel()
	}()
	var encrypted credentialcrypto.Ciphertext
	if err := r.DB.QueryRowContext(combined, `SELECT ciphertext,iv,auth_tag FROM credentials WHERE discord_user_id=?`, account).Scan(&encrypted.Ciphertext, &encrypted.IV, &encrypted.AuthTag); err != nil {
		return err
	}
	credentials, err := credentialcrypto.Decrypt(r.MasterKey, account, encrypted)
	if err != nil {
		return err
	}
	_, err = r.relinkAndPersist(combined, account, credentials)
	return err
}

// AccountActivated reconciles the durable schedule and polls pre-existing
// active jobs once. A newly materialized job is excluded because JobCreated
// owns its one immediate poll.
func (r *Runtime) AccountActivated(account, excludeJobID string) {
	if _, err := r.Scheduler.Reconcile(r.ctx, r.job); err != nil {
		log.Printf("scheduler reconcile after credential update failed: %v", err)
		return
	}
	r.pollAllActiveJobsExcept(r.ctx, account, excludeJobID)
}

func (r *Runtime) pollAllActiveJobsExcept(ctx context.Context, account, excludeJobID string) {
	rows, err := r.DB.QueryContext(ctx, `SELECT id FROM jobs WHERE discord_user_id=? AND status='active' ORDER BY id`, account)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && id != excludeJobID {
			r.Scheduler.PollNow(ctx, id)
		}
	}
}

func (r *Runtime) SilenceJob(id string) {
	r.Scheduler.SilenceJob(id)
}

func (r *Runtime) JobsChanged() {
	go func() {
		defer recoverGoroutine("runtime.JobsChanged")
		if _, err := r.Scheduler.Reconcile(r.ctx, r.job); err != nil {
			log.Printf("scheduler reconcile after command failed: %v", err)
		}
	}()
}

func (r *Runtime) job(record scheduler.PersistedJob) (scheduler.Job, error) {
	var rawFilters, label string
	if err := r.DB.QueryRowContext(context.Background(), `SELECT filtros_json, COALESCE(label, '') FROM jobs WHERE id=? AND discord_user_id=?`, record.ID, record.Account).Scan(&rawFilters, &label); err != nil {
		return scheduler.Job{}, err
	}
	var selected filters
	if err := json.Unmarshal([]byte(rawFilters), &selected); err != nil {
		return scheduler.Job{}, errors.New("invalid stored filters")
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = selected.MateriaCodigo
	}
	return scheduler.Job{Account: record.Account, ID: record.ID, Channel: record.Channel, MateriaCodigo: selected.MateriaCodigo, Label: label, Periodo: string(sso.ParsePeriodo(selected.Periodo)), NotifyMode: selected.Notificacion, Run: func(ctx context.Context) (scheduler.Outcome, error) {
		return r.poll(ctx, record.ID, record.Account)
	}}, nil
}

func (r *Runtime) poll(ctx context.Context, jobID, account string) (scheduler.Outcome, error) {
	var rawFilters string
	var encrypted credentialcrypto.Ciphertext
	err := r.DB.QueryRowContext(ctx, `SELECT j.filtros_json,c.ciphertext,c.iv,c.auth_tag FROM jobs j JOIN credentials c ON c.discord_user_id=j.discord_user_id WHERE j.id=? AND j.discord_user_id=? AND j.status='active'`, jobID, account).Scan(&rawFilters, &encrypted.Ciphertext, &encrypted.IV, &encrypted.AuthTag)
	if err != nil {
		return scheduler.Outcome{}, err
	}
	var selected filters
	if err = json.Unmarshal([]byte(rawFilters), &selected); err != nil {
		return scheduler.Outcome{}, errors.New("invalid stored filters")
	}
	periodo := sso.ParsePeriodo(selected.Periodo)
	if r.periodClosed(account, periodo) {
		return scheduler.Outcome{Code: "periodo_cerrado", MateriaCodigo: selected.MateriaCodigo}, nil
	}
	credentials, err := credentialcrypto.Decrypt(r.MasterKey, account, encrypted)
	if err != nil {
		return scheduler.Outcome{Code: "invalid_credentials"}, nil
	}
	startURL := credentials.StartURLFor(string(periodo))
	start, err := parseStartURL(startURL)
	if err != nil {
		healed, healErr := r.healStartURL(ctx, account, credentials, periodo)
		if healErr != nil {
			// sso.ErrInvalidCredentials means Microsoft rejected the
			// password outright (not MFA) -- reuse the exact same
			// Outcome.Code ("invalid_credentials") the normal poll path uses
			// for a UADE 401 (see the decrypt-failure branch above and
			// uade/outcome.go's OutcomeAuthError) so NextBackoff
			// (scheduler.go) maps it to pause_reason="needs_credentials",
			// matching what healStartURL's own markNeedsCredentials call
			// already wrote. This must NOT fall through to the
			// stale_start_url branch below: handleOutcome always runs after
			// this Run() returns (scheduler.go's runJobPipelineSafely) and
			// recomputes pause_reason purely from Outcome.Code, so returning
			// "stale_start_url" here would silently overwrite the correct
			// needs_credentials reason back to needs_new_start_url on this
			// same cycle.
			if errors.Is(healErr, sso.ErrInvalidCredentials) {
				return scheduler.Outcome{Code: "invalid_credentials"}, nil
			}
			// UADE is between enrollment periods: the portal rendered fine
			// and this account is healthy, there is simply no enrollment to
			// link to. Checked before the stale_start_url fallback below
			// because that code path exists to tell the user to relink, and
			// during a closed period there is nothing to relink to -- the
			// account parks itself instead (NextBackoff) and resumes on its
			// own once the period reopens.
			if sso.EnrollmentClosed(healErr) {
				return scheduler.Outcome{Code: "inscripciones_cerradas"}, nil
			}
			// Another period is open, just not this search's one. Only
			// this search waits; the account keeps running the rest.
			if errors.Is(healErr, sso.ErrPeriodClosed) {
				return scheduler.Outcome{Code: "periodo_cerrado", MateriaCodigo: selected.MateriaCodigo}, nil
			}
			// Covers every other healStartURL failure mode, including
			// sso.ErrMFARequired -- markNeedsManualStartURL (called inside
			// healStartURL) already recorded the manual-action state; the
			// scheduler's existing stale_start_url handling still owns
			// pausing + notifying the account.
			return scheduler.Outcome{Code: "stale_start_url"}, nil
		}
		startURL = healed
		start, err = parseStartURL(startURL)
		if err != nil {
			return scheduler.Outcome{Code: "stale_start_url"}, nil
		}
	}
	client, err := uade.NewClient(start.Scheme + "://" + start.Host)
	if err != nil {
		return scheduler.Outcome{}, err
	}
	outcome := client.Search(ctx, startURL, credentials.UADEUsername, credentials.UADEPassword, uade.SearchFilters{MateriaCodigo: selected.MateriaCodigo, Ofrecimiento: selected.Ofrecimiento, Turno: selected.Turno, Dias: selected.Dias}, selected.SedesExcluidas)
	code := string(outcome.Code)
	if outcome.Code == uade.OutcomeStaleURL {
		// Search infers staleness from the page it got back (no search form
		// means no usable link), which is also exactly what a closed
		// enrollment period looks like from here. Only the portal itself can
		// tell the two apart, so ask it before blaming the user's link.
		code = r.resolveStaleOutcome(ctx, account, credentials, periodo)
	}
	converted := scheduler.Outcome{
		Code:          code,
		MateriaCodigo: selected.MateriaCodigo,
		MateriaNombre: outcome.MateriaNombre,
	}
	for _, vacancy := range outcome.Vacancies {
		converted.Vacancies = append(converted.Vacancies, scheduler.Vacancy{Materia: vacancy.Materia, Turno: vacancy.Turno, Sede: vacancy.Sede, Horario: vacancy.Horario, FechaCursada: vacancy.FechaCursada, Dias: strings.Split(vacancy.Dias, ","), Cupos: vacancy.Cupos})
	}
	return converted, nil
}

// resolveStaleOutcome decides what a Search that found no enrollment form
// actually means, by relinking against the portal and reading which of three
// worlds we are in:
//
//   - the portal has no enrollment period open -> inscripciones_cerradas, so
//     the account parks itself quietly instead of nagging the user forever
//   - the relink produced a fresh link -> the stored one had genuinely gone
//     stale and is now repaired, so this cycle is just a transient failure
//     (search_failed); pausing here would DM the user about a link that no
//     longer has a problem
//   - anything else -> stale_start_url, unchanged from before: the user has
//     to intervene and the existing pause + DM path says so
//
// The relink costs a handful of requests and only runs on the stale branch,
// which is rare outside a closed period -- and during a closed period the
// account is parked on ClosedEnrollmentRetry, so this is not a hot path.
func (r *Runtime) resolveStaleOutcome(ctx context.Context, account string, credentials credentialcrypto.Credentials, periodo sso.Periodo) string {
	if _, err := r.healStartURL(ctx, account, credentials, periodo); err != nil {
		if sso.EnrollmentClosed(err) {
			return "inscripciones_cerradas"
		}
		if errors.Is(err, sso.ErrPeriodClosed) {
			return "periodo_cerrado"
		}
		return "stale_start_url"
	}
	return "search_failed"
}

// parseStartURL validates raw against the same rules sso.Relink's own output
// must satisfy (sso.ValidStartURL: https, exact enrollment host, has a
// param= query key) and only then parses it. A single source of truth for
// "is this start URL usable" avoids poll() and healStartURL disagreeing
// about what counts as stale.
func parseStartURL(raw string) (*url.URL, error) {
	if !sso.ValidStartURL(raw) {
		return nil, errors.New("invalid or stale uade start url")
	}
	return url.Parse(raw)
}

// healStartURL attempts an SSO relink for account and, on success, persists
// the fresh start URL (encrypted) before returning it. On an
// sso.ErrInvalidCredentials failure it best-effort marks the account
// needs_credentials (Microsoft rejected the password outright -- the normal
// /credenciales password modal is the correct next step). On an
// sso.ErrMFARequired failure it best-effort marks the account
// needs_new_start_url so the pause DM and /credenciales both reflect the
// real blocker instead of a generic staleness code. Either mark* call's own
// error is intentionally swallowed so it never shadows the original relink
// error returned to the caller.
//
// The relink reads every period's link at once and persists all of them;
// when the portal has enrollment open for another period but not periodo it
// returns sso.ErrPeriodClosed and remembers that for ClosedEnrollmentRetry.
func (r *Runtime) healStartURL(ctx context.Context, account string, credentials credentialcrypto.Credentials, periodo sso.Periodo) (string, error) {
	result, err := r.relinkAndPersist(ctx, account, credentials)
	if err != nil {
		return "", err
	}
	startURL := result.For(periodo)
	if startURL == "" {
		r.markPeriodClosed(account, periodo)
		return "", sso.ErrPeriodClosed
	}
	r.clearPeriodClosed(account, periodo)
	return startURL, nil
}

// relinkAndPersist runs the SSO relink and stores what it found. See
// healStartURL for the error handling.
func (r *Runtime) relinkAndPersist(ctx context.Context, account string, credentials credentialcrypto.Credentials) (sso.Result, error) {
	return r.relinkAndPersistMarking(ctx, account, credentials, true)
}

// relinkAndPersistMarking is relinkAndPersist with control over whether a
// failed relink changes the account's pause state.
//
// A successful relink is the authority on which listings are open, so every
// slot is rewritten -- including clearing the listings the portal no longer
// offers. Keeping a link only because it is well-formed is how a slot ended
// up silently pointing at another listing's form (the regular-term slot
// opening MRI), with nothing ever correcting it.
func (r *Runtime) relinkAndPersistMarking(ctx context.Context, account string, credentials credentialcrypto.Credentials, markOnFailure bool) (sso.Result, error) {
	client, err := sso.NewClient(r.SSOPortalURL)
	if err != nil {
		return sso.Result{}, err
	}
	result, err := r.relink(ctx, client, r.SSOPortalURL, credentials.UADEUsername, credentials.UADEPassword)
	if err != nil {
		if markOnFailure {
			switch {
			case errors.Is(err, sso.ErrInvalidCredentials):
				_ = r.markNeedsCredentials(ctx, account)
			case errors.Is(err, sso.ErrMFARequired):
				_ = r.markNeedsManualStartURL(ctx, account)
			}
		}
		return sso.Result{}, err
	}
	for _, periodo := range sso.Periodos {
		startURL := result.For(periodo)
		credentials.SetStartURL(string(periodo), startURL)
		if startURL != "" {
			r.clearPeriodClosed(account, periodo)
		}
	}
	if err = r.persistStartURL(ctx, account, credentials); err != nil {
		return sso.Result{}, err
	}
	return result, nil
}

// RefreshListings relinks account and reports which enrollment listings are
// open right now, storing their links. /buscar calls it before validating
// anything, so the materia and turno are checked against the listing that
// was asked for, never against a stale link that opens another one.
//
// It never changes the account's pause state on failure: an account on MFA
// cannot relink and runs on a manually pasted link, and a search request
// must not pause it. Callers fall back to the stored links when this fails
// for any reason other than a closed enrollment period.
func (r *Runtime) RefreshListings(ctx context.Context, account string) ([]sso.Periodo, error) {
	var encrypted credentialcrypto.Ciphertext
	if err := r.DB.QueryRowContext(ctx, `SELECT ciphertext,iv,auth_tag FROM credentials WHERE discord_user_id=?`, account).Scan(&encrypted.Ciphertext, &encrypted.IV, &encrypted.AuthTag); err != nil {
		return nil, err
	}
	credentials, err := credentialcrypto.Decrypt(r.MasterKey, account, encrypted)
	if err != nil {
		return nil, err
	}
	result, err := r.relinkAndPersistMarking(ctx, account, credentials, false)
	if err != nil {
		return nil, err
	}
	var open []sso.Periodo
	for _, periodo := range sso.Periodos {
		if result.For(periodo) != "" {
			open = append(open, periodo)
		}
	}
	return open, nil
}

func periodKey(account string, periodo sso.Periodo) string {
	return account + "|" + string(periodo)
}

func (r *Runtime) periodClosed(account string, periodo sso.Periodo) bool {
	r.closedMu.Lock()
	defer r.closedMu.Unlock()
	key := periodKey(account, periodo)
	until, ok := r.closedPeriods[key]
	if !ok {
		return false
	}
	if r.clock().After(until) {
		delete(r.closedPeriods, key)
		return false
	}
	return true
}

func (r *Runtime) markPeriodClosed(account string, periodo sso.Periodo) {
	r.closedMu.Lock()
	defer r.closedMu.Unlock()
	if r.closedPeriods == nil {
		r.closedPeriods = make(map[string]time.Time)
	}
	r.closedPeriods[periodKey(account, periodo)] = r.clock().Add(scheduler.ClosedEnrollmentRetry)
}

func (r *Runtime) clearPeriodClosed(account string, periodo sso.Periodo) {
	r.closedMu.Lock()
	defer r.closedMu.Unlock()
	delete(r.closedPeriods, periodKey(account, periodo))
}

// persistStartURL re-encrypts credentials (with its freshly-healed start
// URL) and updates the stored row. Neither the Encrypt result nor
// credentials itself is ever logged.
func (r *Runtime) persistStartURL(ctx context.Context, account string, credentials credentialcrypto.Credentials) error {
	encrypted, err := credentialcrypto.Encrypt(r.MasterKey, account, credentials)
	if err != nil {
		return err
	}
	_, err = r.DB.ExecContext(ctx, `UPDATE credentials SET ciphertext=?,iv=?,auth_tag=?,updated_at=? WHERE discord_user_id=?`, encrypted.Ciphertext, encrypted.IV, encrypted.AuthTag, time.Now().UnixMilli(), account)
	return err
}

// markNeedsManualStartURL records that account's relink hit
// sso.ErrMFARequired, reusing the exact same pause_reason mechanism the
// scheduler already uses when poll() detects staleness -- same consumer in
// the pause DM (notificationText) and in /credenciales (03.3-16) -- while
// preserving any existing BackoffAttempt/LastPauseNotifiedReason instead of
// clobbering them.
func (r *Runtime) markNeedsManualStartURL(ctx context.Context, account string) error {
	repo := scheduler.SQLStore{DB: r.DB}
	current, err := repo.AccountState(ctx, account)
	if err != nil {
		return err
	}
	current.Reason = "needs_new_start_url"
	return repo.SaveAccountState(ctx, account, current)
}

// markNeedsCredentials records that account's relink hit
// sso.ErrInvalidCredentials (Microsoft rejected the password outright, not
// MFA), reusing the exact same pause_reason mechanism and consumers as
// markNeedsManualStartURL above -- the pause DM (notificationText) and
// /credenciales (credencialesModal, commands.go) -- except with the reason
// the normal (non-relink) poll path already uses for a UADE 401
// (scheduler.go's NextBackoff, case "invalid_credentials"), so /credenciales
// opens the normal password modal instead of the manual-link fallback.
// Preserves any existing BackoffAttempt/LastPauseNotifiedReason instead of
// clobbering them.
func (r *Runtime) markNeedsCredentials(ctx context.Context, account string) error {
	repo := scheduler.SQLStore{DB: r.DB}
	current, err := repo.AccountState(ctx, account)
	if err != nil {
		return err
	}
	current.Reason = "needs_credentials"
	return repo.SaveAccountState(ctx, account, current)
}
