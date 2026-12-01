package scheduler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Clock keeps scheduling and throttling deterministic in tests.
type Clock interface {
	Now() time.Time
	Sleep(context.Context, time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }
func (realClock) Sleep(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type Vacancy struct {
	Materia, Turno, Sede, Horario, FechaCursada string
	Dias                                        []string
	Cupos                                       int
	PriorCupos                                  int
}

type Outcome struct {
	Code          string
	Vacancies     []Vacancy
	MateriaCodigo string
	MateriaNombre string
}

const (
	NotifyModeChanges       = "cambios"
	NotifyModeInsistent     = "insistente"
	InsistentRepeatInterval = time.Minute
	MaxInsistentReminders   = 180
)

type Job struct {
	Account       string
	ID            string
	Channel       string
	MateriaCodigo string
	Label         string
	Periodo       string
	NotifyMode    string
	Run           func(context.Context) (Outcome, error)
}

type PersistedJob struct {
	Account string
	ID      string
	Channel string
}

type AccountState struct {
	Reason                  string
	PauseUntil              time.Time
	BackoffAttempt          int
	LastPauseNotifiedReason string
}

type NotificationState struct {
	VacancyKey string
	MaxCupos   int
}

// Store is the scheduler's complete write boundary. Shadow mode may read it,
// but never invokes any Save/Mark method.
type Store interface {
	ActiveJobs(context.Context) ([]PersistedJob, error)
	AccountState(context.Context, string) (AccountState, error)
	SaveAccountState(context.Context, string, AccountState) error
	NotificationState(context.Context, string) (NotificationState, error)
	SaveNotificationState(context.Context, string, NotificationState) error
	DeliveredNotificationFragments(context.Context, string, string) ([]NotificationFragment, error)
	MarkNotificationFragmentDelivered(context.Context, string, string, NotificationFragment) error
	CommitNotificationDelivery(context.Context, string, string, NotificationState) error
	SaveOutcome(context.Context, string, Outcome, time.Time) error
	MarkPauseNotification(context.Context, string, string) error
}

type Event struct {
	Kind          string
	Job           Job
	Outcome       Outcome
	Reason        string
	DeliveryKey   string
	Updated       bool
	ReminderIndex int
	ReminderTotal int
}

type Notifier interface {
	Notify(context.Context, Event) error
}

type Option func(*Scheduler)

func WithClock(clock Clock) Option {
	return func(s *Scheduler) {
		if clock != nil {
			s.clock = clock
		}
	}
}
func WithStore(store Store) Option          { return func(s *Scheduler) { s.store = store } }
func WithNotifier(notifier Notifier) Option { return func(s *Scheduler) { s.notifier = notifier } }

type insistentState struct {
	VacancyKey string
	LastSentAt time.Time
	SentCount  int
	Silenced   bool
}

// Scheduler selects one job per account on each tick, serializes work within
// an account, and applies one global concurrency cap across overlapping ticks.
type Scheduler struct {
	mu        sync.Mutex
	jobs      map[string][]Job
	byID      map[string]Job
	pointer   map[string]int
	inFlight  map[string]bool
	immediate map[string][]string
	queued    map[string]bool
	sem       chan struct{}
	clock     Clock
	store     Store
	notifier  Notifier
	memory    map[string]AccountState
	notifyMem map[string]NotificationState
	insistent map[string]insistentState
	wg        sync.WaitGroup
}

func New(limit int, options ...Option) *Scheduler {
	if limit < 1 {
		limit = 1
	}
	s := &Scheduler{
		jobs: map[string][]Job{}, byID: map[string]Job{}, pointer: map[string]int{},
		inFlight: map[string]bool{}, immediate: map[string][]string{}, queued: map[string]bool{},
		sem: make(chan struct{}, limit), clock: realClock{}, memory: map[string]AccountState{},
		notifyMem: map[string]NotificationState{}, insistent: map[string]insistentState{},
	}
	for _, option := range options {
		option(s)
	}
	return s
}

// Add is idempotent by job ID, which makes reconstruction safe to repeat.
func (s *Scheduler) Add(job Job) bool {
	if job.ID == "" || job.Account == "" || job.Run == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.byID[job.ID]; exists {
		return false
	}
	s.byID[job.ID] = job
	s.jobs[job.Account] = append(s.jobs[job.Account], job)
	return true
}

func (s *Scheduler) Accounts() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.jobs) }
func (s *Scheduler) Jobs() int     { s.mu.Lock(); defer s.mu.Unlock(); return len(s.byID) }

// Reconcile makes the in-memory schedule match durable storage: active jobs
// not yet scheduled are added (each exactly once, so it is safe at startup and
// on every later change), and scheduled jobs no longer active are dropped.
// It returns how many jobs were added.
func (s *Scheduler) Reconcile(ctx context.Context, factory func(PersistedJob) (Job, error)) (int, error) {
	if s.store == nil {
		return 0, errors.New("scheduler: store is required for reconciliation")
	}
	records, err := s.store.ActiveJobs(ctx)
	if err != nil {
		return 0, err
	}
	desired := make(map[string]Job, len(records))
	for _, record := range records {
		job, buildErr := factory(record)
		if buildErr != nil {
			return 0, fmt.Errorf("reconcile job %s: %w", record.ID, buildErr)
		}
		if job.ID == "" || job.Account == "" || job.Run == nil {
			return 0, fmt.Errorf("reconcile job %s: invalid job", record.ID)
		}
		desired[job.ID] = job
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	added := 0
	for id, job := range desired {
		if _, exists := s.byID[id]; !exists {
			added++
		}
		s.byID[id] = job
	}
	for id := range s.byID {
		if _, keep := desired[id]; !keep {
			delete(s.byID, id)
			delete(s.queued, id)
			delete(s.insistent, id)
		}
	}
	s.jobs = make(map[string][]Job)
	for _, record := range records {
		job := desired[record.ID]
		s.jobs[job.Account] = append(s.jobs[job.Account], job)
	}
	for account, pointer := range s.pointer {
		if count := len(s.jobs[account]); count == 0 {
			delete(s.pointer, account)
		} else if pointer >= count {
			s.pointer[account] = pointer % count
		}
	}
	return added, nil
}

func (s *Scheduler) accountState(ctx context.Context, account string) (AccountState, error) {
	if s.store != nil {
		return s.store.AccountState(ctx, account)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.memory[account], nil
}

func (s *Scheduler) accountPaused(ctx context.Context, account string) (bool, error) {
	state, err := s.accountState(ctx, account)
	if err != nil {
		return false, err
	}
	if state.Reason == "" {
		return false, nil
	}
	return state.PauseUntil.IsZero() || state.PauseUntil.After(s.clock.Now()), nil
}

// RunOnce performs one deterministic round-robin tick and waits for its work,
// including any immediate requests queued behind those account polls.
func (s *Scheduler) RunOnce(ctx context.Context) error {
	s.mu.Lock()
	accounts := make([]string, 0, len(s.jobs))
	for account := range s.jobs {
		accounts = append(accounts, account)
	}
	sort.Strings(accounts)
	s.mu.Unlock()

	var jobs []Job
	var errs []error
	for _, account := range accounts {
		paused, err := s.accountPaused(ctx, account)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if paused {
			continue
		}
		s.mu.Lock()
		accountJobs := s.jobs[account]
		if len(accountJobs) > 0 && !s.inFlight[account] {
			index := s.pointer[account] % len(accountJobs)
			s.pointer[account]++
			s.inFlight[account] = true
			jobs = append(jobs, accountJobs[index])
		}
		s.mu.Unlock()
	}

	results := make(chan error, len(jobs))
	for _, job := range jobs {
		job := job
		s.wg.Add(1)
		go func() { defer s.wg.Done(); results <- s.runAccount(ctx, job) }()
	}
	for range jobs {
		if err := <-results; err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// PollNow starts an immediate poll. If the account is busy, distinct job IDs
// are queued in insertion order and duplicates are suppressed.
func (s *Scheduler) PollNow(ctx context.Context, jobID string) bool {
	s.mu.Lock()
	job, exists := s.byID[jobID]
	if !exists {
		s.mu.Unlock()
		return false
	}
	if s.inFlight[job.Account] {
		if s.queued[jobID] {
			s.mu.Unlock()
			return false
		}
		s.immediate[job.Account] = append(s.immediate[job.Account], jobID)
		s.queued[jobID] = true
		s.mu.Unlock()
		return true
	}
	s.inFlight[job.Account] = true
	s.wg.Add(1)
	s.mu.Unlock()
	go func() { defer s.wg.Done(); _ = s.runAccount(ctx, job) }()
	return true
}

func (s *Scheduler) Wait() { s.wg.Wait() }

func (s *Scheduler) runAccount(ctx context.Context, first Job) (err error) {
	job := first
	var errs []error
	panicked := false
	defer func() {
		if recover() != nil {
			panicked = true
			log.Print("scheduler account pipeline panic recovered")
			errs = append(errs, fmt.Errorf("job %s account pipeline panic recovered", job.ID))
		}
		s.finishAccount(first.Account, panicked)
		err = errors.Join(errs...)
	}()

	for {
		if pipelineErr := s.runJobPipelineSafely(ctx, job); pipelineErr != nil {
			errs = append(errs, pipelineErr)
		}

		next, ok := s.nextImmediate(job.Account)
		if !ok {
			return
		}
		job = next
	}
}

// runJobPipelineSafely owns one semaphore token for one complete job pipeline.
// Its fixed recovery contract deliberately excludes panic values, outcomes,
// credentials, and URLs while still allowing runAccount to drain queued work.
func (s *Scheduler) runJobPipelineSafely(ctx context.Context, job Job) (err error) {
	acquired := false
	defer func() {
		if acquired {
			<-s.sem
		}
		if recover() != nil {
			log.Print("scheduler job pipeline panic recovered")
			err = fmt.Errorf("job %s pipeline panic recovered", job.ID)
		}
	}()

	select {
	case s.sem <- struct{}{}:
		acquired = true
	case <-ctx.Done():
		return ctx.Err()
	}

	outcome, err := s.runJobSafely(ctx, job)
	if err != nil {
		return err
	}
	if err = s.handleOutcome(ctx, job, outcome); err != nil {
		return fmt.Errorf("job %s outcome: %w", job.ID, err)
	}
	return nil
}

// runJobSafely protects only job.Run. Its returned error may include the
// non-sensitive job ID, but the recovered panic value is never formatted,
// returned, logged, or passed to another helper.
func (s *Scheduler) runJobSafely(ctx context.Context, job Job) (outcome Outcome, err error) {
	defer func() {
		if recover() != nil {
			log.Print("scheduler job run panic recovered")
			err = fmt.Errorf("job %s run panic recovered", job.ID)
		}
	}()
	return job.Run(ctx)
}

// nextImmediate consumes accepted immediate polls in FIFO order. It removes
// every consumed ID from queued while holding the same lock used by PollNow.
func (s *Scheduler) nextImmediate(account string) (Job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.immediate[account]) > 0 {
		nextID := s.immediate[account][0]
		s.immediate[account] = s.immediate[account][1:]
		delete(s.queued, nextID)
		if job, ok := s.byID[nextID]; ok {
			return job, true
		}
	}
	delete(s.immediate, account)
	return Job{}, false
}

// finishAccount centralizes terminal bookkeeping. Unexpected panics outside
// the per-job boundary discard residual queue markers so later PollNow calls
// can accept those jobs again; normal completion has already drained FIFO.
func (s *Scheduler) finishAccount(account string, discardQueued bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if discardQueued {
		for _, id := range s.immediate[account] {
			delete(s.queued, id)
		}
		delete(s.immediate, account)
	}
	s.inFlight[account] = false
}

func (s *Scheduler) handleOutcome(ctx context.Context, job Job, outcome Outcome) error {
	now := s.clock.Now()
	if s.store != nil {
		if err := s.store.SaveOutcome(ctx, job.ID, outcome, now); err != nil {
			return err
		}
	}
	state, err := s.accountState(ctx, job.Account)
	if err != nil {
		return err
	}
	next := NextBackoff(state, signalFor(outcome.Code), now)
	if s.store != nil {
		err = s.store.SaveAccountState(ctx, job.Account, next)
	} else {
		s.mu.Lock()
		s.memory[job.Account] = next
		s.mu.Unlock()
	}
	if err != nil {
		return err
	}
	if err = s.dispatchPause(ctx, job, state, next); err != nil {
		return err
	}
	return s.dispatchVacancy(ctx, job, outcome)
}

func signalFor(code string) string {
	switch code {
	case "invalid_credentials", "rate_limited", "stale_start_url", "inscripciones_cerradas":
		return code
	case "periodo_cerrado":
		return signalHold
	default:
		return "success"
	}
}

// signalHold leaves the account state exactly as it was. periodo_cerrado is
// about one search's period, not the account: treating it as success would
// clear a closed-enrollment pause and announce a reopening to a user whose
// only searches are still waiting, and treating it as a failure would park
// the account's searches for periods that are open.
const signalHold = "hold"

var backoffSequence = [...]time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute}

// ClosedEnrollmentRetry is how long an account sits parked while UADE runs no
// enrollment period. It is deliberately flat rather than escalating like
// backoffSequence: a closure lasts months, so an exponential curve would end
// up checking once a week and miss the reopening by days. A fixed window
// bounds that miss to the window itself while keeping the portal traffic
// negligible.
const ClosedEnrollmentRetry = 6 * time.Hour

func NextBackoff(current AccountState, signal string, now time.Time) AccountState {
	switch signal {
	case signalHold:
		return current
	case "invalid_credentials":
		return AccountState{Reason: "needs_credentials", LastPauseNotifiedReason: current.LastPauseNotifiedReason}
	case "stale_start_url":
		return AccountState{Reason: "needs_new_start_url", LastPauseNotifiedReason: current.LastPauseNotifiedReason}
	case "inscripciones_cerradas":
		// No BackoffAttempt: this is not a failure escalating toward
		// something, it is a wait for UADE to open a period. Keeping the
		// counter at zero also means a later real failure starts its own
		// backoff from the first step instead of inheriting months of
		// closed-period cycles.
		return AccountState{Reason: "inscripciones_cerradas", PauseUntil: now.Add(ClosedEnrollmentRetry), LastPauseNotifiedReason: current.LastPauseNotifiedReason}
	case "rate_limited":
		attempt := 1
		if current.Reason == "rate_limited" {
			attempt = current.BackoffAttempt + 1
		}
		index := attempt - 1
		if index >= len(backoffSequence) {
			index = len(backoffSequence) - 1
		}
		return AccountState{Reason: "rate_limited", PauseUntil: now.Add(backoffSequence[index]), BackoffAttempt: attempt, LastPauseNotifiedReason: current.LastPauseNotifiedReason}
	default:
		return AccountState{}
	}
}

func (s *Scheduler) dispatchPause(ctx context.Context, job Job, previous, next AccountState) error {
	// Two kinds of pause are worth a message. The actionable ones ask the
	// user to do something; inscripciones_cerradas asks for nothing and
	// exists precisely so the account stops being told to fix an unfixable
	// thing -- but staying silent while every search goes quiet for months
	// reads as the bot being broken, so it is announced once too.
	announce := next.Reason == "needs_credentials" || next.Reason == "needs_new_start_url" || next.Reason == "inscripciones_cerradas"
	if !announce {
		if previous.LastPauseNotifiedReason != "" && s.store != nil {
			// Only a closure was framed as "this will come back", so only a
			// closure earns the matching all-clear. Announcing the end of a
			// pause nobody was told about would be the first the user ever
			// heard of it.
			if previous.LastPauseNotifiedReason == "inscripciones_cerradas" && next.Reason == "" && s.notifier != nil {
				if err := s.notifier.Notify(ctx, Event{Kind: "account_resumed", Job: job, Reason: previous.LastPauseNotifiedReason}); err != nil {
					return err
				}
			}
			return s.store.MarkPauseNotification(ctx, job.Account, "")
		}
		return nil
	}
	if previous.LastPauseNotifiedReason == next.Reason || s.notifier == nil {
		return nil
	}
	if err := s.notifier.Notify(ctx, Event{Kind: "account_pause", Job: job, Outcome: Outcome{Code: next.Reason}, Reason: next.Reason}); err != nil {
		return err
	}
	if s.store != nil {
		return s.store.MarkPauseNotification(ctx, job.Account, next.Reason)
	}
	s.mu.Lock()
	state := s.memory[job.Account]
	state.LastPauseNotifiedReason = next.Reason
	s.memory[job.Account] = state
	s.mu.Unlock()
	return nil
}

func vacancyIdentity(vacancy Vacancy) string {
	days := append([]string(nil), vacancy.Dias...)
	return strings.Join([]string{vacancy.Turno, vacancy.Sede, vacancy.Horario, strings.Join(days, ","), vacancy.FechaCursada}, "|")
}

func vacancyFingerprint(vacancies []Vacancy) (string, int) {
	keys := make([]string, 0, len(vacancies))
	max := 0
	for _, vacancy := range vacancies {
		keys = append(keys, vacancyIdentity(vacancy)+"|"+strconv.Itoa(vacancy.Cupos))
		if vacancy.Cupos > max {
			max = vacancy.Cupos
		}
	}
	sort.Strings(keys)
	return strings.Join(keys, "\n"), max
}

func parsePriorCupos(vacancyKey string) map[string]int {
	if vacancyKey == "" {
		return nil
	}
	prior := make(map[string]int)
	for _, line := range strings.Split(vacancyKey, "\n") {
		parts := strings.Split(line, "|")
		if len(parts) != 6 {
			continue
		}
		cupos, err := strconv.Atoi(parts[5])
		if err != nil || cupos <= 0 {
			continue
		}
		prior[strings.Join(parts[:5], "|")] = cupos
	}
	return prior
}

func notificationDeliveryKey(job Job, outcome Outcome) string {
	var payload bytes.Buffer
	payload.WriteString("uade-notification-delivery-v1")
	writeDeliveryString(&payload, job.ID)
	writeDeliveryString(&payload, job.Account)
	writeDeliveryString(&payload, job.Channel)
	writeDeliveryString(&payload, job.MateriaCodigo)
	writeDeliveryString(&payload, job.Label)
	writeDeliveryString(&payload, job.Periodo)
	writeDeliveryString(&payload, outcome.Code)
	writeDeliveryUint64(&payload, uint64(len(outcome.Vacancies)))
	for _, vacancy := range outcome.Vacancies {
		writeDeliveryString(&payload, vacancy.Materia)
		writeDeliveryString(&payload, vacancy.Turno)
		writeDeliveryString(&payload, vacancy.Sede)
		writeDeliveryString(&payload, vacancy.Horario)
		writeDeliveryString(&payload, vacancy.FechaCursada)
		writeDeliveryUint64(&payload, uint64(len(vacancy.Dias)))
		for _, day := range vacancy.Dias {
			writeDeliveryString(&payload, day)
		}
		writeDeliveryUint64(&payload, uint64(int64(vacancy.Cupos)))
		writeDeliveryUint64(&payload, uint64(int64(vacancy.PriorCupos)))
	}
	sum := sha256.Sum256(payload.Bytes())
	return hex.EncodeToString(sum[:])
}

func writeDeliveryString(payload *bytes.Buffer, value string) {
	writeDeliveryUint64(payload, uint64(len(value)))
	payload.WriteString(value)
}

func writeDeliveryUint64(payload *bytes.Buffer, value uint64) {
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], value)
	payload.Write(encoded[:])
}

func (s *Scheduler) notificationState(ctx context.Context, id string) (NotificationState, error) {
	if s.store != nil {
		return s.store.NotificationState(ctx, id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notifyMem[id], nil
}

func (s *Scheduler) saveNotificationState(ctx context.Context, id string, state NotificationState) error {
	if s.store != nil {
		return s.store.SaveNotificationState(ctx, id, state)
	}
	s.mu.Lock()
	s.notifyMem[id] = state
	s.mu.Unlock()
	return nil
}

// SilenceJob stops insistent reminders for jobID until the vacancy state changes.
func (s *Scheduler) SilenceJob(jobID string) {
	s.mu.Lock()
	st := s.insistent[jobID]
	st.Silenced = true
	s.insistent[jobID] = st
	s.mu.Unlock()
}

func (s *Scheduler) clearInsistent(jobID string) {
	s.mu.Lock()
	delete(s.insistent, jobID)
	s.mu.Unlock()
}

func (s *Scheduler) dispatchVacancy(ctx context.Context, job Job, outcome Outcome) error {
	prior, err := s.notificationState(ctx, job.ID)
	if err != nil {
		return err
	}
	if outcome.Code == "no_vacancies" {
		if prior.VacancyKey == "" {
			s.clearInsistent(job.ID)
			return nil
		}
		if s.notifier == nil {
			s.clearInsistent(job.ID)
			return s.saveNotificationState(ctx, job.ID, NotificationState{})
		}
		deliveryKey := notificationDeliveryKey(job, outcome)
		if err = s.notifier.Notify(ctx, Event{Kind: "vacancy_gone", Job: job, Outcome: outcome, DeliveryKey: deliveryKey}); err != nil {
			return err
		}
		s.clearInsistent(job.ID)
		if s.store != nil {
			return s.store.CommitNotificationDelivery(ctx, job.ID, deliveryKey, NotificationState{})
		}
		return s.saveNotificationState(ctx, job.ID, NotificationState{})
	}
	if outcome.Code != "found" || len(outcome.Vacancies) == 0 {
		return nil
	}
	key, max := vacancyFingerprint(outcome.Vacancies)
	if prior.VacancyKey == key {
		if job.NotifyMode != NotifyModeInsistent || s.notifier == nil {
			return nil
		}
		now := s.clock.Now()
		s.mu.Lock()
		st := s.insistent[job.ID]
		if st.VacancyKey != key {
			s.insistent[job.ID] = insistentState{VacancyKey: key, LastSentAt: now}
			s.mu.Unlock()
			return nil
		}
		if st.Silenced || st.SentCount >= MaxInsistentReminders || now.Sub(st.LastSentAt) < InsistentRepeatInterval {
			s.mu.Unlock()
			return nil
		}
		nextIndex := st.SentCount + 1
		s.mu.Unlock()

		deliveryKey := fmt.Sprintf("%s:r%d", notificationDeliveryKey(job, outcome), nextIndex)
		if err = s.notifier.Notify(ctx, Event{
			Kind:          "vacancy_reminder",
			Job:           job,
			Outcome:       outcome,
			DeliveryKey:   deliveryKey,
			ReminderIndex: nextIndex,
			ReminderTotal: MaxInsistentReminders,
		}); err != nil {
			return err
		}
		s.mu.Lock()
		st = s.insistent[job.ID]
		if st.VacancyKey == key {
			st.LastSentAt = now
			st.SentCount = nextIndex
			s.insistent[job.ID] = st
		}
		s.mu.Unlock()
		if s.store != nil {
			if err = s.store.CommitNotificationDelivery(ctx, job.ID, deliveryKey, prior); err != nil {
				return err
			}
		}
		return nil
	}
	if s.notifier == nil {
		return nil
	}
	eventOutcome := outcome
	updated := prior.VacancyKey != ""
	if priorCupos := parsePriorCupos(prior.VacancyKey); len(priorCupos) > 0 {
		vacancies := make([]Vacancy, len(outcome.Vacancies))
		copy(vacancies, outcome.Vacancies)
		for i := range vacancies {
			if prev, ok := priorCupos[vacancyIdentity(vacancies[i])]; ok && prev != vacancies[i].Cupos {
				vacancies[i].PriorCupos = prev
			}
		}
		eventOutcome.Vacancies = vacancies
	}
	deliveryKey := notificationDeliveryKey(job, eventOutcome)
	if err = s.notifier.Notify(ctx, Event{Kind: "vacancy", Job: job, Outcome: eventOutcome, DeliveryKey: deliveryKey, Updated: updated}); err != nil {
		return err
	}
	if job.NotifyMode == NotifyModeInsistent {
		s.mu.Lock()
		s.insistent[job.ID] = insistentState{VacancyKey: key, LastSentAt: s.clock.Now()}
		s.mu.Unlock()
	} else {
		s.clearInsistent(job.ID)
	}
	state := NotificationState{VacancyKey: key, MaxCupos: max}
	if s.store != nil {
		// This commit records only locally durable confirmations. A process crash
		// after a successful REST call but before its fragment mark remains an
		// honest at-least-once window and may cause a later duplicate.
		return s.store.CommitNotificationDelivery(ctx, job.ID, deliveryKey, state)
	}
	return s.saveNotificationState(ctx, job.ID, state)
}

// ThrottledNotifier serializes outbound REST calls and applies the delay even
// after a failed call; one rejection never poisons later notifications.
type ThrottledNotifier struct {
	Next  Notifier
	Clock Clock
	Delay time.Duration
	mu    sync.Mutex
}

func (n *ThrottledNotifier) Notify(ctx context.Context, event Event) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	clock := n.Clock
	if clock == nil {
		clock = realClock{}
	}
	if n.Delay > 0 {
		if err := clock.Sleep(ctx, n.Delay); err != nil {
			return err
		}
	}
	if n.Next == nil {
		return errors.New("scheduler: notifier is required")
	}
	return n.Next.Notify(ctx, event)
}
