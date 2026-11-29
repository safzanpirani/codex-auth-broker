package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

const resetAPIPath = "/dashboard/api/resets"

const resetMutationHeader = "X-Reset-Scheduler"
const resetMutationValue = "dashboard-v1"

type resetAccountStatus struct {
	AccountIDHint         string                   `json:"account_id_hint"`
	AccountHandle         string                   `json:"account_handle"`
	PlanType              string                   `json:"plan_type"`
	AvailableCount        *int                     `json:"available_count"`
	Credits               []resetCredit            `json:"credits"`
	RateLimit             *resetUsageRateLimit     `json:"rate_limit"`
	CodexCredits          *resetUsageCredits       `json:"codex_credits,omitempty"`
	RateLimitResetCredits *resetUsageCreditSummary `json:"rate_limit_reset_credits,omitempty"`
	Error                 string                   `json:"error,omitempty"`
}

type resetDashboardStatus struct {
	Enabled   bool                 `json:"enabled"`
	Accounts  []resetAccountStatus `json:"accounts"`
	Schedules []resetSchedule      `json:"schedules"`
	Events    []resetEvent         `json:"events"`
}

type resetCreateInput struct {
	CreditID      string     `json:"credit_id"`
	AccountHandle string     `json:"account_handle,omitempty"`
	ExpiresAt     time.Time  `json:"expires_at"`
	ScheduledFor  *time.Time `json:"scheduled_for"`
	OffsetMinutes *float64   `json:"offset_minutes"`
}

type resetInputError string

func (e resetInputError) Error() string { return string(e) }

type resetGatewayError struct{ error }

func validateResetTime(now, expiry, when time.Time) error {
	if !when.After(now) {
		return resetInputError("scheduled time must be in the future")
	}
	if !when.Before(expiry.Add(-resetMinLead)) {
		return resetInputError("scheduled time must be more than 30 seconds before expiry")
	}
	return nil
}

func (in resetCreateInput) time() (time.Time, error) {
	if (in.ScheduledFor == nil) == (in.OffsetMinutes == nil) {
		return time.Time{}, resetInputError("provide exactly one of scheduled_for and offset_minutes")
	}
	if in.ScheduledFor != nil {
		return *in.ScheduledFor, nil
	}
	if *in.OffsetMinutes < 1 || *in.OffsetMinutes > 1440 {
		return time.Time{}, resetInputError("offset_minutes must be between 1 and 1440")
	}
	return in.ExpiresAt.Add(-time.Duration(*in.OffsetMinutes * float64(time.Minute))), nil
}

func (m *resetManager) create(ctx context.Context, in resetCreateInput) (resetSchedule, error) {
	in.CreditID = strings.TrimSpace(in.CreditID)
	if in.CreditID == "" || in.ExpiresAt.IsZero() {
		return resetSchedule{}, resetInputError("credit_id and expires_at are required")
	}
	when, err := in.time()
	if err != nil {
		return resetSchedule{}, err
	}
	if err := validateResetTime(m.now(), in.ExpiresAt, when); err != nil {
		return resetSchedule{}, err
	}
	accountID, err := m.upstream.accountForCredit(ctx, in)
	if err != nil {
		return resetSchedule{}, err
	}
	return m.arm(accountID, in.CreditID, in.ExpiresAt, when)
}

func (m *resetManager) move(ctx context.Context, id string, when time.Time) (resetSchedule, error) {
	m.mu.Lock()
	i := m.scheduleIndex(id)
	if i < 0 {
		m.mu.Unlock()
		return resetSchedule{}, errResetNotFound
	}
	job := m.state.Schedules[i]
	m.mu.Unlock()
	if job.Status != resetArmed || job.Attempts != 0 {
		return resetSchedule{}, errResetLocked
	}
	if err := validateResetTime(m.now(), job.CreditExpiresAt, when); err != nil {
		return resetSchedule{}, err
	}
	a, err := m.upstream.findAccount(ctx, job.AccountID)
	if err != nil {
		return resetSchedule{}, resetGatewayError{err}
	}
	inv, err := m.upstream.inventory(ctx, a)
	if err != nil {
		return resetSchedule{}, resetGatewayError{err}
	}
	if reason := inv.rejectReason(job.CreditID, job.CreditExpiresAt); reason != "" {
		return resetSchedule{}, resetInputError(reason)
	}
	return m.change(id, &when)
}

func (u *resetUpstream) accountForCredit(ctx context.Context, in resetCreateInput) (string, error) {
	if len(u.proxy.pool.accounts) > 1 && in.AccountHandle == "" {
		return "", resetInputError("account_handle is required for an account pool")
	}
	var selected resetAccess
	var authErr error
	for _, acct := range u.proxy.pool.accounts {
		a, err := loadResetAccess(ctx, acct)
		if err != nil {
			authErr = err
			continue
		}
		id := a.access.AccountID
		if in.AccountHandle != "" && in.AccountHandle != resetAccountHandle(id) {
			continue
		}
		if selected.acct != nil && selected.access.AccountID != id {
			return "", resetInputError("account_handle matches more than one account")
		}
		selected = a
	}
	if selected.acct == nil {
		if in.AccountHandle == "" && authErr != nil {
			return "", resetGatewayError{authErr}
		}
		return "", resetInputError("the selected Codex account is not available")
	}
	inv, err := u.inventory(ctx, selected)
	if err != nil {
		return "", resetGatewayError{err}
	}
	if reason := inv.rejectReason(in.CreditID, in.ExpiresAt); reason != "" {
		return "", resetInputError(reason)
	}
	return selected.access.AccountID, nil
}

func (u *resetUpstream) listAccounts(ctx context.Context) []resetAccountStatus {
	accounts := make([]resetAccountStatus, 0, len(u.proxy.pool.accounts))
	seen := make(map[string]bool)
	for _, acct := range u.proxy.pool.accounts {
		row := resetAccountStatus{Credits: []resetCredit{}}
		a, err := loadResetAccess(ctx, acct)
		if err != nil {
			row.Error = err.Error()
			accounts = append(accounts, row)
			continue
		}
		id := a.access.AccountID
		if seen[id] {
			continue
		}
		seen[id] = true
		row.AccountIDHint = resetAccountHint(id)
		row.AccountHandle = resetAccountHandle(id)
		if inv, err := u.inventory(ctx, a); err == nil {
			row.Credits, row.AvailableCount = inv.Credits, inv.AvailableCount
		} else {
			row.Error = err.Error()
		}
		if usage, err := u.usage(ctx, a); err == nil {
			row.PlanType, row.RateLimit = usage.PlanType, usage.RateLimit
			row.CodexCredits, row.RateLimitResetCredits = usage.Credits, usage.RateLimitResetCredits
		} else if row.Error == "" {
			row.Error = err.Error()
		}
		accounts = append(accounts, row)
	}
	return accounts
}

func (p *responsesProxy) authorizeResets(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if p.resets == nil {
		http.NotFound(w, r)
		return false
	}
	if !p.requireDashboardAdmin(w, r) {
		return false
	}
	// The API does not grant cross-origin preflights, so a foreign page cannot
	// send this header with a browser's dashboard credentials.
	if r.Method == http.MethodPost && r.Header.Get(resetMutationHeader) != resetMutationValue {
		writeProxyError(w, http.StatusForbidden, "missing same-origin mutation header")
		return false
	}
	return true
}

func (p *responsesProxy) handleResets(w http.ResponseWriter, r *http.Request) {
	if !p.authorizeResets(w, r) {
		return
	}
	accounts := p.resets.upstream.listAccounts(r.Context())
	schedules, events := p.resets.snapshot()
	writeJSON(w, http.StatusOK, resetDashboardStatus{true, accounts, schedules, events})
}

func decodeResetInput(w http.ResponseWriter, r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil || dec.Decode(new(any)) != io.EOF {
		return resetInputError("invalid JSON request; use RFC3339 timestamps")
	}
	return nil
}

func (p *responsesProxy) handleResetMutation(w http.ResponseWriter, r *http.Request) {
	if !p.authorizeResets(w, r) {
		return
	}
	var schedule resetSchedule
	var err error
	status := http.StatusOK
	id := r.PathValue("id")
	switch {
	case id == "":
		var in resetCreateInput
		if err = decodeResetInput(w, r, &in); err == nil {
			schedule, err = p.resets.create(r.Context(), in)
		}
		status = http.StatusCreated
	case strings.HasSuffix(r.Pattern, "/reschedule"):
		var in struct {
			ScheduledFor time.Time `json:"scheduled_for"`
		}
		if err = decodeResetInput(w, r, &in); err == nil {
			schedule, err = p.resets.move(r.Context(), id, in.ScheduledFor)
		}
	default:
		schedule, err = p.resets.change(id, nil)
	}
	if err != nil {
		message := err.Error()
		switch {
		case errors.Is(err, errResetNotFound):
			status = http.StatusNotFound
		case errors.Is(err, errResetActive), errors.Is(err, errResetLocked), errors.Is(err, errResetDispatched):
			status = http.StatusConflict
		case errors.Is(err, errResetDurability):
			log.Printf("reset scheduler: %v", err)
			status, message = http.StatusServiceUnavailable, errResetDurability.Error()
		default:
			if _, badInput := errors.AsType[resetInputError](err); badInput {
				status = http.StatusBadRequest
			} else if _, gateway := errors.AsType[resetGatewayError](err); gateway {
				status = http.StatusBadGateway
			} else {
				log.Printf("reset scheduler: %v", err)
				status, message = http.StatusInternalServerError, "reset schedule could not be saved"
			}
		}
		writeProxyError(w, status, message)
		return
	}
	writeJSON(w, status, struct {
		Schedule resetSchedule `json:"schedule"`
	}{schedule})
}
