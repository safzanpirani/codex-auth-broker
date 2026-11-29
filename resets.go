package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	resetArmed      = "armed"
	resetProcessing = "processing"
	resetRedeemed   = "redeemed"
	resetFailed     = "failed"
	resetMissed     = "missed"
	resetCancelled  = "cancelled"

	resetEventLimit    = 500
	resetTerminalLimit = 200
	resetRetryDelay    = 20 * time.Second
	resetRetrySlack    = 5 * time.Second
	resetMaxAttempts   = 3
	resetMinLead       = 30 * time.Second
	resetStateVersion  = 2
)

var (
	errResetNotFound     = errors.New("schedule not found")
	errResetActive       = errors.New("this credit already has an active schedule")
	errResetDispatched   = errors.New("this credit already has an unexpired dispatch; it will not be retried")
	errResetLocked       = errors.New("only an armed schedule with zero attempts can be cancelled or moved")
	errResetDurability   = errors.New("reset change was saved but its durability is uncertain")
	errResetStateVersion = errors.New("unsupported reset state version")
)

type resetSchedule struct {
	ID              string             `json:"id"`
	AccountIDHint   string             `json:"account_id_hint"`
	AccountHandle   string             `json:"account_handle"`
	CreditID        string             `json:"credit_id"`
	CreditExpiresAt time.Time          `json:"credit_expires_at"`
	ScheduledFor    time.Time          `json:"scheduled_for"`
	NextAttemptAt   *time.Time         `json:"next_attempt_at"`
	OffsetMinutes   float64            `json:"offset_minutes"`
	Status          string             `json:"status"`
	Attempts        int                `json:"attempts"`
	CreatedAt       time.Time          `json:"created_at"`
	UpdatedAt       time.Time          `json:"updated_at"`
	CompletedAt     *time.Time         `json:"completed_at"`
	LastError       string             `json:"last_error,omitempty"`
	Verification    *resetVerification `json:"verification"`
}

type resetVerification struct {
	VerifiedAt     time.Time `json:"verified_at"`
	TargetPresent  bool      `json:"target_present"`
	AvailableCount *int      `json:"available_count"`
	Recovered      bool      `json:"recovered,omitempty"`
}

type resetJob struct {
	resetSchedule
	AccountID       string     `json:"account_id"`
	RedeemRequestID string     `json:"redeem_request_id"`
	DispatchedAt    *time.Time `json:"dispatched_at,omitempty"`
	DispatchAttempt int        `json:"dispatch_attempt,omitempty"`
	VerifyAttempts  int        `json:"verify_attempts,omitempty"`
	RetryPending    bool       `json:"retry_pending,omitempty"`
	interrupted     bool
}

func (job resetJob) active() bool {
	return job.Status == resetArmed || job.Status == resetProcessing
}

func (job resetJob) holdsDispatch(now time.Time) bool {
	return job.DispatchedAt != nil && now.Before(job.CreditExpiresAt)
}

func (job resetJob) dueAt() time.Time {
	if job.NextAttemptAt != nil {
		return *job.NextAttemptAt
	}
	return job.ScheduledFor
}

func (job resetJob) terminalAt() time.Time {
	if job.CompletedAt != nil {
		return *job.CompletedAt
	}
	return job.UpdatedAt
}

type resetEvent struct {
	At         time.Time `json:"at"`
	Kind       string    `json:"kind"`
	Message    string    `json:"message"`
	ScheduleID string    `json:"schedule_id"`
}

type resetState struct {
	Version   int          `json:"version"`
	Schedules []resetJob   `json:"schedules"`
	Events    []resetEvent `json:"events"`
}

type resetManager struct {
	upstream     *resetUpstream
	path         string
	now          func() time.Time
	unlock       func()
	syncStateDir func(string) error

	mu    sync.Mutex
	state resetState
}

func newResetManager(path string, upstream *resetUpstream, authPaths ...string) (_ *resetManager, err error) {
	path, err = canonicalResetStatePath(path)
	if err != nil {
		return nil, fmt.Errorf("resolve reset state path: %w", err)
	}
	for _, authPath := range authPaths {
		resolved, err := canonicalResetStatePath(authPath)
		if err != nil {
			return nil, fmt.Errorf("resolve auth path for reset scheduler: %w", err)
		}
		if path == resolved {
			return nil, errors.New("reset-state-file must not be an auth file")
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create reset state directory: %w", err)
	}
	unlock, err := tryLockResetState(path + ".lock")
	if err != nil {
		return nil, fmt.Errorf("lock reset state: %w", err)
	}
	defer func() {
		if err != nil {
			unlock()
		}
	}()
	m := &resetManager{
		upstream: upstream, path: path, now: time.Now, unlock: unlock,
		syncStateDir: syncDir,
		state:        resetState{Version: resetStateVersion, Schedules: []resetJob{}, Events: []resetEvent{}},
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read reset state: %w", err)
	}
	if err := json.Unmarshal(data, &m.state); err != nil {
		return nil, fmt.Errorf("decode reset state: %w", err)
	}
	if m.state.Version != resetStateVersion {
		return nil, fmt.Errorf("%w: found %d, expected %d", errResetStateVersion, m.state.Version, resetStateVersion)
	}
	ids := make(map[string]bool)
	active := make(map[[2]string]bool)
	for i, job := range m.state.Schedules {
		if job.active() && job.DispatchedAt != nil {
			job.Status, job.interrupted, job.RetryPending = resetProcessing, true, false
		}
		switch job.Status {
		case resetArmed, resetProcessing, resetRedeemed, resetFailed, resetMissed, resetCancelled:
		default:
			return nil, fmt.Errorf("reset state schedule %d has an invalid status", i+1)
		}
		key := [2]string{job.AccountID, job.CreditID}
		if job.ID == "" || ids[job.ID] || job.AccountID == "" || job.CreditID == "" || job.RedeemRequestID == "" ||
			job.ScheduledFor.IsZero() || !job.ScheduledFor.Before(job.CreditExpiresAt) || (job.active() && active[key]) ||
			job.Attempts < 0 || job.Attempts > resetMaxAttempts || job.VerifyAttempts < 0 ||
			(job.DispatchedAt == nil && job.DispatchAttempt != 0) ||
			(job.DispatchedAt != nil && (job.Attempts == 0 || job.DispatchAttempt != job.Attempts)) {
			return nil, fmt.Errorf("reset state schedule %d is invalid or duplicated", i+1)
		}
		ids[job.ID] = true
		if job.active() {
			active[key] = true
		}
		job.AccountIDHint = resetAccountHint(job.AccountID)
		job.AccountHandle = resetAccountHandle(job.AccountID)
		m.state.Schedules[i] = job
	}
	if m.pruneHistoryLocked(m.now()) {
		if err := m.saveLocked(); err != nil {
			return nil, fmt.Errorf("update reset state history: %w", err)
		}
	}
	return m, nil
}

func canonicalResetStatePath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return resolveResetPath(path, 255)
}

// Resolve existing components and dangling symlinks without creating files or
// directories, so the state path can be compared with auth paths first.
func resolveResetPath(path string, linksLeft int) (string, error) {
	if resolved, err := filepath.EvalSymlinks(path); !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	dir := filepath.Dir(path)
	if dir == path {
		return path, nil
	}
	dir, err := resolveResetPath(dir, linksLeft)
	if err != nil {
		return "", err
	}
	path = filepath.Join(dir, filepath.Base(path))
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return path, nil
	}
	if linksLeft == 0 {
		return "", errors.New("too many reset state symlinks")
	}
	target, err := os.Readlink(path)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	return resolveResetPath(filepath.Clean(target), linksLeft-1)
}

func (m *resetManager) close() {
	if m.unlock != nil {
		m.unlock()
		m.unlock = nil
	}
}

func (m *resetManager) saveLocked() error {
	dir := filepath.Dir(m.path)
	f, err := os.CreateTemp(dir, ".reset-schedules.*.tmp") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(m.state); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), m.path); err != nil {
		return err
	}
	if err := m.syncStateDir(dir); err != nil {
		return fmt.Errorf("%w: %w", errResetDurability, err)
	}
	return nil
}

// A state transition and its event are one commit. In particular, never send
// consume if either the processing claim or the dispatch marker failed to save.
func (m *resetManager) commitLocked(index int, job resetJob, kind, message string) error {
	priorSchedules, priorEvents := m.state.Schedules, m.state.Events
	var previous resetJob
	if index == len(priorSchedules) {
		m.state.Schedules = append(priorSchedules, job)
	} else {
		previous = priorSchedules[index]
		m.state.Schedules[index] = job
	}
	if kind != "" {
		m.state.Events = append(priorEvents, resetEvent{job.UpdatedAt, kind, message, job.ID})
	}
	m.pruneHistoryLocked(job.UpdatedAt)
	if err := m.saveLocked(); err != nil {
		if errors.Is(err, errResetDurability) {
			// Rename installed the new state. Keep memory matching the visible
			// file even though a crash might roll back the directory entry.
			return err
		}
		if index < len(priorSchedules) {
			priorSchedules[index] = previous
		}
		m.state.Schedules, m.state.Events = priorSchedules, priorEvents
		return fmt.Errorf("save reset state: %w", err)
	}
	return nil
}

func (m *resetManager) pruneHistoryLocked(now time.Time) bool {
	changed := false
	if n := len(m.state.Events) - resetEventLimit; n > 0 {
		m.state.Events = m.state.Events[n:]
		changed = true
	}
	jobs := m.state.Schedules
	terminal := 0
	for _, job := range jobs {
		if !job.active() {
			terminal++
		}
	}
	if terminal <= resetTerminalLimit {
		return changed
	}
	indices := make([]int, 0, terminal)
	for i, job := range jobs {
		if !job.active() {
			indices = append(indices, i)
		}
	}
	slices.SortFunc(indices, func(a, b int) int {
		if order := jobs[b].terminalAt().Compare(jobs[a].terminalAt()); order != 0 {
			return order
		}
		return cmp.Compare(b, a)
	})
	drop := indices[resetTerminalLimit:]
	drop = slices.DeleteFunc(drop, func(i int) bool { return jobs[i].holdsDispatch(now) })
	if len(drop) == 0 {
		return changed
	}
	slices.Sort(drop)
	// Preserve display order. Do not rewrite the old backing array: it is
	// still needed if persistence fails before the atomic rename.
	kept := make([]resetJob, 0, len(jobs)-len(drop))
	for i, job := range jobs {
		if len(drop) > 0 && i == drop[0] {
			drop = drop[1:]
			continue
		}
		kept = append(kept, job)
	}
	m.state.Schedules = kept
	return true
}

func (m *resetManager) snapshot() ([]resetSchedule, []resetEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	schedules := make([]resetSchedule, len(m.state.Schedules))
	for i, job := range m.state.Schedules {
		schedules[i] = job.resetSchedule
	}
	events := make([]resetEvent, len(m.state.Events))
	for i, event := range m.state.Events {
		events[len(events)-1-i] = event
	}
	return schedules, events
}

func (m *resetManager) scheduleIndex(id string) int {
	for i, job := range m.state.Schedules {
		if job.ID == id {
			return i
		}
	}
	return -1
}

func newResetID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (m *resetManager) arm(accountID, creditID string, expiry, when time.Time) (resetSchedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now().UTC()
	if err := validateResetTime(now, expiry, when); err != nil {
		return resetSchedule{}, err
	}
	for _, job := range m.state.Schedules {
		if job.AccountID != accountID || job.CreditID != creditID {
			continue
		}
		if job.holdsDispatch(now) {
			return resetSchedule{}, errResetDispatched
		}
		if job.active() {
			return resetSchedule{}, errResetActive
		}
	}
	job := resetJob{
		AccountID: accountID, RedeemRequestID: newResetID(),
		resetSchedule: resetSchedule{
			ID: newResetID(), AccountIDHint: resetAccountHint(accountID), CreditID: creditID,
			AccountHandle:   resetAccountHandle(accountID),
			CreditExpiresAt: expiry.UTC(), ScheduledFor: when.UTC(), Status: resetArmed,
			CreatedAt: now, UpdatedAt: now, OffsetMinutes: resetOffset(expiry, when),
		},
	}
	return job.resetSchedule, m.commitLocked(len(m.state.Schedules), job, resetArmed, "Schedule armed")
}

func (m *resetManager) change(id string, when *time.Time) (resetSchedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.scheduleIndex(id)
	if i < 0 {
		return resetSchedule{}, errResetNotFound
	}
	job := m.state.Schedules[i]
	if job.Status != resetArmed || job.Attempts != 0 {
		return resetSchedule{}, errResetLocked
	}
	now := m.now().UTC()
	job.UpdatedAt = now
	if when == nil {
		job.Status = resetCancelled
		job.CompletedAt = &now
		return job.resetSchedule, m.commitLocked(i, job, resetCancelled, "Schedule cancelled")
	}
	if err := validateResetTime(now, job.CreditExpiresAt, *when); err != nil {
		return resetSchedule{}, err
	}
	job.ScheduledFor = when.UTC()
	job.OffsetMinutes = resetOffset(job.CreditExpiresAt, *when)
	return job.resetSchedule, m.commitLocked(i, job, "rescheduled", "Schedule moved")
}

func resetOffset(expiry, when time.Time) float64 {
	return math.Round(expiry.Sub(when).Minutes()*100) / 100
}

func (m *resetManager) run(ctx context.Context) {
	start := m.now()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		m.tick(ctx, start)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Only the executor runs tick. HTTP mutations share the claim's lock, so an
// in-flight job cannot be cancelled, moved, or superseded.
func (m *resetManager) tick(ctx context.Context, start time.Time) {
	now := m.now()
	var ids []string
	m.mu.Lock()
	for _, job := range m.state.Schedules {
		if job.active() && !job.dueAt().After(now) {
			ids = append(ids, job.ID)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if err := m.runJob(ctx, id, start); err != nil {
			log.Printf("reset scheduler: %v", err)
		}
	}
}

func (m *resetManager) runJob(ctx context.Context, id string, start time.Time) error {
	job, recovering, err := m.claim(id, start)
	if err != nil || job.Status != resetProcessing {
		return err
	}
	if recovering {
		return m.recoverJob(ctx, job)
	}
	return m.execute(ctx, job)
}

func (m *resetManager) claim(id string, start time.Time) (resetJob, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.scheduleIndex(id)
	if i < 0 {
		slog.Debug("reset scheduler skipped a missing schedule", "schedule_id", id)
		return resetJob{}, false, nil
	}
	job := m.state.Schedules[i]
	now := m.now().UTC()
	if job.Status == resetProcessing {
		if job.dueAt().After(now) {
			return resetJob{}, false, nil
		}
		return job, true, nil
	}
	due := job.dueAt()
	if job.Status != resetArmed || due.After(now) {
		return resetJob{}, false, nil
	}
	job.UpdatedAt = now
	job.NextAttemptAt = nil
	if !now.Before(job.CreditExpiresAt) {
		job.Status, job.CompletedAt = resetMissed, &now
		job.LastError = "target credit expired before redemption could start"
		return job, false, m.commitLocked(i, job, resetMissed, job.LastError)
	}
	job.Status = resetProcessing
	kind, message := resetProcessing, "Redemption started"
	if due.Before(start) {
		kind = "late"
		message = fmt.Sprintf("Redemption started %s after its scheduled attempt", now.Sub(due).Round(time.Second))
	}
	return job, false, m.commitLocked(i, job, kind, message)
}

func (m *resetManager) recordJob(job resetJob, kind, msg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	job.UpdatedAt = m.now().UTC()
	return m.commitLocked(m.scheduleIndex(job.ID), job, kind, msg)
}

func (m *resetManager) finish(job resetJob, status, reason string, verification *resetVerification) error {
	now := m.now().UTC()
	job.Status, job.LastError, job.CompletedAt, job.Verification = status, reason, &now, verification
	job.NextAttemptAt = nil
	message := reason
	if status == resetRedeemed {
		message = "Redemption verified"
		if verification.Recovered {
			message = "Redemption verified after interruption"
		}
	}
	return m.recordJob(job, status, message)
}

func (m *resetManager) retryOrFail(ctx context.Context, job resetJob, err error) error {
	if ctx.Err() != nil {
		return nil // Leave the processing claim intact for read-only recovery.
	}
	if retry := m.now().UTC().Add(resetRetryDelay); resetRetryable(err) && retry.Before(job.CreditExpiresAt.Add(-resetRetrySlack)) {
		job.Status, job.NextAttemptAt, job.LastError = resetArmed, &retry, err.Error()
		return m.recordJob(job, "retry", "Retrying in 20 seconds: "+job.LastError)
	}
	return m.finish(job, resetFailed, err.Error(), nil)
}

func (m *resetManager) execute(ctx context.Context, job resetJob) error {
	// No consume POST may start after the credit expires.
	consumeCtx, cancel := context.WithDeadline(ctx, job.CreditExpiresAt)
	defer cancel()
	acct, err := m.upstream.findAccount(consumeCtx, job.AccountID)
	if err != nil {
		return m.retryOrFail(ctx, job, err)
	}
	before, err := m.upstream.inventory(consumeCtx, acct)
	if err != nil {
		return m.retryOrFail(ctx, job, err)
	}
	acct, err = loadResetAccess(consumeCtx, acct.acct)
	if err != nil {
		return m.retryOrFail(ctx, job, err)
	}
	if acct.access.AccountID != job.AccountID {
		return m.finish(job, resetFailed, "the scheduled Codex account changed before redemption", nil)
	}
	if reason := before.rejectReason(job.CreditID, job.CreditExpiresAt); reason != "" {
		return m.finish(job, resetFailed, reason, nil)
	}
	return m.dispatch(consumeCtx, ctx, acct, job)
}

func (m *resetManager) dispatch(consumeCtx, ctx context.Context, acct resetAccess, job resetJob) error {
	now := m.now().UTC()
	if !now.Before(job.CreditExpiresAt) {
		if job.DispatchedAt != nil {
			return m.finish(job, resetFailed, "outcome unknown; no further attempts", nil)
		}
		return m.finish(job, resetMissed, "target credit expired before redemption could start", nil)
	}
	job.Attempts++
	job.DispatchedAt, job.DispatchAttempt = &now, job.Attempts
	job.NextAttemptAt, job.RetryPending = nil, false
	// Keep the original credit and request IDs on every dispatch. The marker
	// and both IDs are persisted together before sending the request.
	if err := m.recordJob(job, "", ""); err != nil {
		return err
	}
	err := m.upstream.consume(consumeCtx, acct, job)
	if ctx.Err() != nil {
		return nil // The dispatch marker survives shutdown for read-only verification.
	}
	message := "Consume accepted; checking inventory"
	if err != nil {
		message = err.Error()
		if response, ok := errors.AsType[resetUpstreamHTTPError](err); ok {
			canRetry := job.Attempts < resetMaxAttempts && m.now().Add(resetRetryDelay*time.Duration(job.Attempts)).Before(job.CreditExpiresAt)
			if response.status == http.StatusUnauthorized {
				// A completed, recognizable token rejection is the sole 401
				// exception. Never touch credentials if a retry cannot fit.
				if !canRetry || !response.tokenRejected || consumeCtx.Err() != nil {
					return m.finish(job, resetFailed, message, nil)
				}
				fresh, refreshErr := acct.acct.mgr.forceRefresh(consumeCtx, acct.access.AccessToken)
				if refreshErr != nil || fresh.AccountID != job.AccountID {
					return m.finish(job, resetFailed, message+"; token refresh did not enable a retry", nil)
				}
				job.RetryPending = true
			} else {
				job.RetryPending = canRetry && response.bodyComplete && response.status >= 400 && response.status < 500
			}
		}
	}
	pending := job.RetryPending
	job.RetryPending = false
	if err := m.recordJob(job, "verifying", message); err != nil {
		return err
	}
	job.RetryPending = pending
	return m.verifyDispatch(ctx, job, false)
}

func (m *resetManager) verifyDispatch(ctx context.Context, job resetJob, afterBackoff bool) error {
	if !m.now().Before(job.CreditExpiresAt) {
		return m.finish(job, resetFailed, "outcome unknown, not retried", nil)
	}
	verifyCtx, cancel := context.WithDeadline(ctx, job.CreditExpiresAt)
	defer cancel()
	a, err := m.upstream.findAccount(verifyCtx, job.AccountID)
	var retry bool
	if err == nil {
		inv, err := m.upstream.inventory(verifyCtx, a)
		if err == nil && m.now().Before(job.CreditExpiresAt) {
			if _, matches := inv.find(job.CreditID); matches == 0 {
				m.upstream.usageCache.Delete(job.AccountID)
				return m.finish(job, resetRedeemed, "", &resetVerification{
					VerifiedAt: m.now().UTC(), AvailableCount: inv.AvailableCount, Recovered: job.interrupted,
				})
			}
			retry = job.RetryPending && !job.interrupted && job.Attempts < resetMaxAttempts && inv.canRetry(job.CreditID, job.CreditExpiresAt)
			if retry && afterBackoff {
				// Inventory may have refreshed the token. Never dispatch with a
				// stale credential or to a replacement account.
				fresh, err := loadResetAccess(verifyCtx, a.acct)
				if err == nil && fresh.access.AccountID == job.AccountID {
					return m.dispatch(verifyCtx, ctx, fresh, job)
				}
				retry = false
			}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	now := m.now().UTC()
	if !now.Before(job.CreditExpiresAt) {
		return m.finish(job, resetFailed, "outcome unknown, not retried", nil)
	}
	job.RetryPending = retry
	backoff := [...]time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second}
	delay := backoff[min(job.VerifyAttempts, len(backoff)-1)]
	if retry {
		delay = resetRetryDelay * time.Duration(job.Attempts)
	}
	next := now.Add(delay)
	if !next.Before(job.CreditExpiresAt) {
		next = job.CreditExpiresAt
		job.RetryPending = false
	}
	job.NextAttemptAt, job.VerifyAttempts = &next, job.VerifyAttempts+1
	job.LastError = "outcome not yet confirmed; checking inventory without replay"
	if job.RetryPending {
		job.LastError = "credit still unused; will recheck inventory before retrying"
		return m.recordJob(job, "retry", job.LastError)
	}
	return m.recordJob(job, "", "")
}

func (m *resetManager) recoverJob(ctx context.Context, job resetJob) error {
	if job.DispatchedAt == nil {
		return m.finish(job, resetFailed, "redemption was interrupted before dispatch", nil)
	}
	return m.verifyDispatch(ctx, job, true)
}
