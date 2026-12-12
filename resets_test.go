package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const resetTestAccount = "fake-reset-account-123456"
const resetTestCredit = "fake-reset-credit"

type resetFixture struct {
	t      *testing.T
	proxy  *responsesProxy
	m      *resetManager
	mux    *http.ServeMux
	now    time.Time
	expiry time.Time

	mu                sync.Mutex
	credits           map[string][]map[string]any
	consumes          []resetTestConsume
	usageCalls        int
	lastInventoryAuth string
	onInventory       func(http.ResponseWriter)
	onConsume         func(http.ResponseWriter, *http.Request) bool
	staleCount        bool
}

type resetTestConsume struct {
	AccountID       string
	CreditID        string `json:"credit_id"`
	RedeemRequestID string `json:"redeem_request_id"`
	Body            string `json:"-"`
}

func newResetFixture(t *testing.T, ids ...string) *resetFixture {
	t.Helper()
	if len(ids) == 0 {
		ids = []string{resetTestAccount}
	}
	f := &resetFixture{t: t, now: time.Now().UTC().Truncate(time.Second), credits: make(map[string][]map[string]any)}
	f.expiry = f.now.Add(time.Hour)
	var authFiles []string
	for _, id := range ids {
		authFile := filepath.Join(t.TempDir(), "auth.json")
		f.writeAuth(authFile, id, fakeAccessToken(t, id, f.now.Add(8*24*time.Hour)))
		authFiles = append(authFiles, authFile)
		f.credits[id] = []map[string]any{{
			"id": resetTestCredit, "status": "available", "expires_at": f.expiry,
			"redeem_started_at": nil, "redeemed_at": nil,
			"title": "Full reset", "profile_image_url": "private-profile-url", "profile_user_id": "private-profile-id", "description": "private-description",
		}}
	}
	upstream := httptest.NewServer(http.HandlerFunc(f.upstream))
	t.Cleanup(upstream.Close)
	f.proxy = &responsesProxy{cfg: config{usageURL: upstream.URL + "/usage", apiKey: "fake-admin-key"}, pool: newAccountPool(authFiles, time.Minute, upstream.Client())}
	m, err := newResetManager(filepath.Join(t.TempDir(), "private", "schedules.json"), newResetUpstream(f.proxy, upstream.URL+"/credits"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.close)
	m.now = func() time.Time { return f.now }
	f.m = m
	f.proxy.resets = m
	f.mux = newServerMux(f.proxy)
	return f
}

func (f *resetFixture) writeAuth(path, id, access string) {
	f.t.Helper()
	data, err := json.Marshal(map[string]any{"tokens": map[string]string{
		"account_id": id, "access_token": access, "refresh_token": "fake-refresh-token",
	}})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *resetFixture) upstream(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.Header.Get("ChatGPT-Account-Id")
	credits, ok := f.credits[id]
	if !ok || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		f.t.Error("missing or unknown upstream account authentication")
		http.Error(w, "unknown account", http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/usage":
		f.usageCalls++
		io.WriteString(w, `{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":20}},"credits":{"has_credits":true,"unlimited":false,"overage_limit_reached":false,"balance":"48712.7148375000","approx_local_messages":[1,2],"approx_cloud_messages":[3,4]},"rate_limit_reset_credits":{"available_count":1,"applicable_available_count":0}}`)
	case "/credits":
		f.lastInventoryAuth = r.Header.Get("Authorization")
		if f.onInventory != nil {
			f.onInventory(w)
			return
		}
		count := len(credits)
		if f.staleCount {
			count = 1
		}
		writeJSON(w, http.StatusOK, map[string]any{"credits": credits, "available_count": count})
	case "/credits/consume":
		if r.Method != http.MethodPost || r.Header.Get("Accept") != "application/json" || r.Header.Get("OpenAI-Beta") != "codex-1" || r.Header.Get("Originator") != "Codex Desktop" || r.Header.Get("Content-Type") != "application/json" {
			f.t.Error("incorrect consume method or headers")
		}
		var attempt resetTestConsume
		body, readErr := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &attempt); readErr != nil || err != nil || attempt.CreditID != resetTestCredit || attempt.RedeemRequestID == "" {
			f.t.Errorf("incorrect consume request: %+v (%v)", attempt, err)
		}
		attempt.AccountID = id
		attempt.Body = string(body)
		f.consumes = append(f.consumes, attempt)
		data, err := os.ReadFile(f.m.path)
		var state resetState
		if err != nil || json.Unmarshal(data, &state) != nil {
			f.t.Errorf("consume was called without readable persisted state: %v", err)
		}
		matched := false
		for _, job := range state.Schedules {
			if job.AccountID == id && job.CreditID == attempt.CreditID && job.RedeemRequestID == attempt.RedeemRequestID {
				matched = job.Status == resetProcessing && job.DispatchedAt != nil && job.DispatchAttempt == job.Attempts
			}
		}
		if !matched {
			f.t.Error("consume was called before the dispatch marker was persisted")
		}
		if f.onConsume != nil && f.onConsume(w, r) {
			return
		}
		f.credits[id] = []map[string]any{}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func (f *resetFixture) consumeCalls() []resetTestConsume {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.consumes)
}

func (f *resetFixture) request(method, path, key, mutationHeader string, data any) *httptest.ResponseRecorder {
	f.t.Helper()
	var body []byte
	if data != nil {
		var err error
		body, err = json.Marshal(data)
		if err != nil {
			f.t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, resetAPIPath+path, bytes.NewReader(body))
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	if mutationHeader != "" {
		r.Header.Set(resetMutationHeader, mutationHeader)
	}
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	return w
}

func (f *resetFixture) post(path string, body any) *httptest.ResponseRecorder {
	return f.request(http.MethodPost, path, f.proxy.cfg.apiKey, resetMutationValue, body)
}

func (f *resetFixture) get() resetDashboardStatus {
	f.t.Helper()
	w := f.request(http.MethodGet, "", f.proxy.cfg.apiKey, "", nil)
	if w.Code != http.StatusOK {
		f.t.Fatalf("status GET = %d: %s", w.Code, w.Body)
	}
	for _, private := range []string{resetTestAccount, "redeem_request_id", "private-profile-url", "private-profile-id", "private-description"} {
		if strings.Contains(w.Body.String(), private) {
			f.t.Fatalf("private field exposed: %s", private)
		}
	}
	var status resetDashboardStatus
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		f.t.Fatal(err)
	}
	return status
}

func (f *resetFixture) input() resetCreateInput {
	return resetCreateInput{CreditID: resetTestCredit, ExpiresAt: f.expiry, ScheduledFor: new(f.now.Add(time.Minute))}
}

func (f *resetFixture) arm(input resetCreateInput) resetSchedule {
	f.t.Helper()
	w := f.post("/schedules", input)
	if w.Code != http.StatusCreated {
		f.t.Fatalf("arm = %d: %s", w.Code, w.Body)
	}
	var value struct {
		Schedule resetSchedule `json:"schedule"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
		f.t.Fatal(err)
	}
	return value.Schedule
}

func (f *resetFixture) restart() {
	f.t.Helper()
	f.m.close()
	m, err := newResetManager(f.m.path, f.m.upstream)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(m.close)
	m.now = f.m.now
	f.m, f.proxy.resets = m, m
}

func TestResetSchedulerArmFireRedeem(t *testing.T) {
	f := newResetFixture(t)
	armed := f.arm(f.input())
	if armed.Status != resetArmed || armed.Attempts != 0 || armed.AccountIDHint != "123456" {
		t.Fatalf("armed = %+v", armed)
	}
	f.m.tick(t.Context(), f.now)
	if len(f.consumeCalls()) != 0 {
		t.Fatal("consumed before scheduled time")
	}
	f.now = armed.ScheduledFor
	f.m.tick(t.Context(), f.now)
	state := f.get()
	job := state.Schedules[0]
	calls := len(f.consumeCalls())
	if job.Status != resetRedeemed || job.Attempts != 1 || job.CompletedAt == nil || job.Verification == nil || job.Verification.TargetPresent || job.Verification.AvailableCount == nil || *job.Verification.AvailableCount != 0 || calls != 1 {
		t.Fatalf("result = %+v, consume calls = %d", job, calls)
	}
	if latest := state.Events[0]; latest.Kind != resetRedeemed || latest.ScheduleID != job.ID {
		t.Fatalf("latest event = %+v", latest)
	}
	info, err := os.Stat(f.m.path)
	if err != nil {
		t.Fatalf("reset state missing: %v", err)
	}
	// Windows has no POSIX permission bits; Go reports every writable file as 0666.
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("reset state is not private: mode %v", info.Mode().Perm())
	}
}

func TestResetSchedulerPoolAndOneActiveSchedule(t *testing.T) {
	const other = "fake-other-account-123456" // Same display hint, distinct opaque handle.
	f := newResetFixture(t, resetTestAccount, other)
	in := f.input()
	accounts := f.get().Accounts
	if len(accounts) != 2 || accounts[0].AccountIDHint != accounts[1].AccountIDHint || accounts[0].AccountHandle == accounts[1].AccountHandle || accounts[0].AccountHandle == "" || accounts[1].AccountHandle == "" {
		t.Fatalf("pooled identities: %+v", accounts)
	}
	if w := f.post("/schedules", in); w.Code != http.StatusBadRequest {
		t.Fatalf("missing handle accepted: %d %s", w.Code, w.Body)
	}
	in.AccountHandle = "123456"
	if w := f.post("/schedules", in); w.Code != http.StatusBadRequest {
		t.Fatalf("display hint accepted as a handle: %d %s", w.Code, w.Body)
	}
	in.AccountHandle = accounts[1].AccountHandle
	second := f.arm(in)
	if duplicate := f.post("/schedules", in); duplicate.Code != http.StatusConflict {
		t.Fatalf("duplicate arm = %d: %s", duplicate.Code, duplicate.Body)
	}
	in.AccountHandle = accounts[0].AccountHandle
	first := f.arm(in)
	if first.ID == second.ID || first.AccountHandle != accounts[0].AccountHandle || second.AccountHandle != accounts[1].AccountHandle {
		t.Fatalf("same credit ID was not scoped by account: %+v %+v", first, second)
	}
	f.now = second.ScheduledFor
	f.m.tick(t.Context(), f.now)
	if consumes := f.consumeCalls(); len(consumes) != 2 || consumes[0].AccountID != other || consumes[1].AccountID != resetTestAccount {
		t.Fatalf("consumed on wrong account(s): %+v", consumes)
	}
}

func TestResetSchedulerMoveAndCancel(t *testing.T) {
	t.Run("move", func(t *testing.T) {
		f := newResetFixture(t)
		armed := f.arm(f.input())
		moveTo := f.now.Add(20 * time.Minute)
		w := f.post("/schedules/"+armed.ID+"/reschedule", map[string]time.Time{"scheduled_for": moveTo})
		if w.Code != http.StatusOK {
			t.Fatalf("reschedule = %d: %s", w.Code, w.Body)
		}
		f.now = armed.ScheduledFor
		f.m.tick(t.Context(), f.now)
		job := f.get().Schedules[0]
		if job.ID != armed.ID || job.Attempts != 0 || !job.ScheduledFor.Equal(moveTo) || len(f.consumeCalls()) != 0 {
			t.Fatalf("moved schedule changed or fired at old time: %+v", job)
		}
		f.now = moveTo
		f.m.tick(t.Context(), f.now)
		job = f.get().Schedules[0]
		if job.ID != armed.ID || job.Status != resetRedeemed || job.Attempts != 1 || len(f.consumeCalls()) != 1 {
			t.Fatalf("moved schedule did not fire at new time: %+v", job)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		f := newResetFixture(t)
		armed := f.arm(f.input())
		if w := f.post("/schedules/"+armed.ID+"/cancel", nil); w.Code != http.StatusOK {
			t.Fatalf("cancel = %d: %s", w.Code, w.Body)
		}
		f.now = armed.ScheduledFor
		f.m.tick(t.Context(), f.now)
		if got := f.get().Schedules[0].Status; got != resetCancelled || len(f.consumeCalls()) != 0 {
			t.Fatalf("cancelled job was not left alone: %s", got)
		}
		f.arm(f.input())
	})
}

func TestResetSchedulerProcessingAndAttemptedCannotBeChanged(t *testing.T) {
	f := newResetFixture(t)
	armed := f.arm(f.input())
	f.now = armed.ScheduledFor
	job, recovering, err := f.m.claim(armed.ID, f.now)
	if err != nil || recovering || job.Status != resetProcessing {
		t.Fatalf("claim = %+v, %t, %v", job, recovering, err)
	}
	assertLocked := func() {
		for _, action := range []string{"cancel", "reschedule"} {
			w := f.post("/schedules/"+armed.ID+"/"+action, map[string]time.Time{"scheduled_for": f.now.Add(time.Minute)})
			if w.Code != http.StatusConflict {
				t.Fatalf("%s = %d: %s", action, w.Code, w.Body)
			}
		}
	}
	assertLocked()
	job.Attempts = 1
	if err := f.m.retryOrFail(t.Context(), job, resetTransient("retryable")); err != nil {
		t.Fatal(err)
	}
	assertLocked()
}

func TestResetSchedulerRestartsNativeV2DispatchWithoutReplaying(t *testing.T) {
	for _, tc := range []struct{ name, want string }{{"present", resetProcessing}, {"gone", resetRedeemed}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResetFixture(t)
			armed := f.arm(f.input())
			f.now = armed.ScheduledFor
			job, _, err := f.m.claim(armed.ID, f.now)
			if err != nil {
				t.Fatal(err)
			}
			job.Attempts, job.DispatchAttempt, job.DispatchedAt = 1, 1, new(f.now)
			job.RetryPending = true // Authorization to retry must not survive restart.
			if err := f.m.recordJob(job, "", ""); err != nil {
				t.Fatal(err)
			}
			if tc.name == "gone" {
				f.mu.Lock()
				f.credits[resetTestAccount] = []map[string]any{}
				f.mu.Unlock()
			}
			f.restart()
			f.m.tick(t.Context(), f.now)
			if tc.name == "present" {
				f.now = f.now.Add(time.Minute)
				f.m.tick(t.Context(), f.now)
			}
			got := f.get().Schedules[0]
			if calls := len(f.consumeCalls()); got.Status != tc.want || got.Attempts != 1 || calls != 0 {
				t.Fatalf("recovered job = %+v, consume calls = %d", got, calls)
			}
			if tc.want == resetRedeemed && (got.Verification == nil || !got.Verification.Recovered) {
				t.Fatalf("expected recovery verification: %+v", got)
			}
			if tc.want == resetProcessing {
				f.now = f.expiry
				f.m.tick(t.Context(), f.now)
				got := f.get().Schedules[0]
				if got.Status != resetFailed || got.LastError != "outcome unknown, not retried" || len(f.consumeCalls()) != 0 {
					t.Fatalf("interrupted dispatch at expiry = %+v", got)
				}
			}
		})
	}
}

func TestResetSchedulerStartupOverdueArmed(t *testing.T) {
	for _, tc := range []struct{ name, want string }{{"unexpired", resetRedeemed}, {"expired", resetMissed}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResetFixture(t)
			armed := f.arm(f.input())
			f.now = armed.ScheduledFor.Add(5 * time.Minute)
			if tc.name == "expired" {
				f.now = f.expiry.Add(time.Second)
			}
			f.restart()
			f.m.tick(t.Context(), f.now)
			schedules, events := f.m.snapshot()
			job := schedules[0]
			if job.Status != tc.want {
				t.Fatalf("past-due armed = %+v", job)
			}
			calls := len(f.consumeCalls())
			if tc.name == "expired" {
				if calls != 0 {
					t.Fatal("expired credit was consumed")
				}
			} else if calls != 1 || !slices.ContainsFunc(events, func(e resetEvent) bool {
				return e.Kind == "late" && strings.Contains(e.Message, "5m0s")
			}) {
				t.Fatalf("missing late fire: consumes = %d, events = %+v", calls, events)
			}
		})
	}
}

func TestResetSchedulerAuthAndDisabledRoutes(t *testing.T) {
	f := newResetFixture(t)
	for _, tc := range []struct {
		key, header string
		want        int
	}{{"", resetMutationValue, http.StatusUnauthorized}, {f.proxy.cfg.apiKey, "", http.StatusForbidden}, {f.proxy.cfg.apiKey, "wrong", http.StatusForbidden}} {
		for _, path := range []string{"/schedules", "/schedules/fake-id/cancel", "/schedules/fake-id/reschedule"} {
			if w := f.request(http.MethodPost, path, tc.key, tc.header, f.input()); w.Code != tc.want {
				t.Errorf("guard %s = %d, want %d", path, w.Code, tc.want)
			}
		}
	}
	if w := f.request(http.MethodGet, "", "", "", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated GET = %d", w.Code)
	}
	f.proxy.resets = nil
	for _, path := range []string{"", "/schedules", "/schedules/fake-id/cancel", "/schedules/fake-id/reschedule"} {
		method := http.MethodPost
		if path == "" {
			method = http.MethodGet
		}
		if w := f.request(method, path, "", "", nil); w.Code != http.StatusNotFound {
			t.Errorf("disabled %s = %d, want 404", path, w.Code)
		}
	}
}

func TestResetSchedulerConsume401ForcesRefresh(t *testing.T) {
	f := newResetFixture(t)
	old := fakeAccessToken(t, resetTestAccount, f.now.Add(8*24*time.Hour))
	fresh := fakeAccessToken(t, resetTestAccount, f.now.Add(9*24*time.Hour))
	mgr := f.proxy.pool.accounts[0].mgr
	f.writeAuth(mgr.authFile, resetTestAccount, old)
	var refreshes atomic.Int32
	mgr.client = fakeTokenEndpoint(&refreshes, http.StatusOK, fresh)
	f.onConsume = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") == "Bearer "+old {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, tokenExpiredBody)
			return true
		}
		if r.Header.Get("Authorization") != "Bearer "+fresh {
			t.Error("consume replay used the wrong token")
		}
		if f.lastInventoryAuth != "Bearer "+fresh {
			t.Error("consume replay was not preceded by inventory with the refreshed token")
		}
		return false
	}
	armed := f.arm(f.input())
	f.now = armed.ScheduledFor
	f.m.tick(t.Context(), f.now)
	got := f.get().Schedules[0]
	if got.Status != resetProcessing || got.NextAttemptAt == nil || len(f.consumeCalls()) != 1 {
		t.Fatalf("401 bypassed the backoff or verification: %+v", got)
	}
	f.now = *got.NextAttemptAt
	f.m.tick(t.Context(), f.now)
	got = f.get().Schedules[0]
	if consumes := f.consumeCalls(); got.Status != resetRedeemed || got.Attempts != 2 || len(consumes) != 2 || refreshes.Load() != 1 || consumes[0] != consumes[1] {
		t.Fatalf("consume auth recovery = %+v, calls = %+v, refreshes = %d", got, consumes, refreshes.Load())
	}
}

func TestResetSchedulerConsume401DoesNotRefreshWithoutEligibleRetry(t *testing.T) {
	for _, tc := range []struct {
		name, body           string
		truncate, nearExpiry bool
		attempts             int
	}{
		{name: "workspace rejection", body: `{"error":{"code":"workspace_access_denied"}}`, attempts: 1},
		{name: "workspace token policy", body: `{"error":{"code":"workspace_token_policy"}}`, attempts: 1},
		{name: "message alone", body: `{"error":{"message":"expired token"}}`, attempts: 1},
		{name: "unreadable token rejection", body: tokenExpiredBody, truncate: true, attempts: 1},
		{name: "attempt cap reached", body: tokenExpiredBody, attempts: resetMaxAttempts},
		{name: "no time for backoff", body: tokenExpiredBody, nearExpiry: true, attempts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResetFixture(t)
			mgr := f.proxy.pool.accounts[0].mgr
			var refreshes atomic.Int32
			mgr.client = fakeTokenEndpoint(&refreshes, http.StatusOK, fakeAccessToken(t, resetTestAccount, f.now.Add(9*24*time.Hour)))
			f.onConsume = func(w http.ResponseWriter, _ *http.Request) bool {
				if len(f.consumes) < tc.attempts {
					w.WriteHeader(http.StatusTooManyRequests)
					return true
				}
				if tc.truncate {
					w.Header().Set("Content-Length", "1024")
				}
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, tc.body)
				return true
			}
			armed := f.arm(f.input())
			f.now = armed.ScheduledFor
			if tc.nearExpiry {
				f.now = f.expiry.Add(-time.Second)
			}
			for range tc.attempts {
				f.m.tick(t.Context(), f.now)
				if scheduled := f.get().Schedules[0].NextAttemptAt; scheduled != nil {
					f.now = *scheduled
				}
			}
			job := f.get().Schedules[0]
			if job.Status != resetProcessing || !slices.ContainsFunc(f.get().Events, func(e resetEvent) bool { return strings.Contains(e.Message, "HTTP 401") }) || job.Attempts != tc.attempts || len(f.consumeCalls()) != tc.attempts || refreshes.Load() != 0 {
				t.Fatalf("ineligible 401 triggered recovery: %+v, refreshes=%d", job, refreshes.Load())
			}
			if job.NextAttemptAt == nil {
				t.Fatal("ineligible 401 did not schedule verification")
			}
			if job.NextAttemptAt.Before(f.expiry) {
				f.now = *job.NextAttemptAt
				f.m.tick(t.Context(), f.now)
				if got := f.get().Schedules[0]; got.Status != resetProcessing || len(f.consumeCalls()) != tc.attempts || refreshes.Load() != 0 {
					t.Fatalf("ineligible 401 replayed after backoff: %+v, refreshes=%d", got, refreshes.Load())
				}
			}
			data, err := os.ReadFile(f.m.path)
			var disk resetState
			if err != nil || json.Unmarshal(data, &disk) != nil || len(disk.Schedules) != 1 || disk.Schedules[0].DispatchedAt == nil {
				t.Fatalf("dispatch marker disappeared: %v", err)
			}
			f.now = f.expiry
			f.m.tick(t.Context(), f.now)
			if job := f.get().Schedules[0]; job.Status != resetFailed || job.LastError != "outcome unknown, not retried" || len(f.consumeCalls()) != tc.attempts || refreshes.Load() != 0 {
				t.Fatalf("ineligible 401 did not stay read-only: %+v, refreshes=%d", job, refreshes.Load())
			}
		})
	}
}

func TestResetSchedulerFireEligibilityAndUpstreamError(t *testing.T) {
	for _, tc := range []struct {
		name, field, reason string
	}{{"started", "redeem_started_at", "already started redeeming elsewhere"}, {"redeemed", "redeemed_at", "already started redeeming elsewhere"}, {"consume error", "", "reset upstream returned HTTP 400 (upstream_error)"}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResetFixture(t)
			armed := f.arm(f.input())
			f.mu.Lock()
			if tc.field != "" {
				f.credits[resetTestAccount][0][tc.field] = f.now
			} else {
				f.onConsume = func(w http.ResponseWriter, r *http.Request) bool {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"code": "credit_not_applicable", "message": "sensitive upstream free text"}})
					return true
				}
			}
			f.mu.Unlock()
			f.now = armed.ScheduledFor
			f.m.tick(t.Context(), f.now)
			got := f.get().Schedules[0]
			if tc.field == "" {
				if got.Status != resetProcessing || len(f.consumeCalls()) != 1 || !slices.ContainsFunc(f.get().Events, func(e resetEvent) bool { return e.Message == tc.reason }) {
					t.Fatalf("ambiguous consume failed to retain a safe status and event: %+v", got)
				}
			} else if got.Status != resetFailed || !strings.Contains(got.LastError, tc.reason) || len(f.consumeCalls()) != 0 {
				t.Fatalf("unavailable target was not rejected: %+v", got)
			}
			if tc.field == "" {
				state, err := os.ReadFile(f.m.path)
				if err != nil || bytes.Contains(state, []byte("sensitive upstream free text")) {
					t.Fatalf("upstream free text persisted: %v", err)
				}
			}
		})
	}
}

func TestResetSchedulerRetriesOnlyWithFreshUnusedInventory(t *testing.T) {
	f := newResetFixture(t)
	f.staleCount = true
	f.onConsume = func(w http.ResponseWriter, _ *http.Request) bool {
		if len(f.consumes) == 1 {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limited"})
			return true
		}
		w.WriteHeader(http.StatusNoContent) // Success, but inventory still lists the credit.
		return true
	}
	armed := f.arm(f.input())
	f.now = armed.ScheduledFor
	f.m.tick(t.Context(), f.now)
	got := f.get().Schedules[0]
	if got.Status != resetProcessing || got.Attempts != 1 || got.NextAttemptAt == nil || !got.NextAttemptAt.Equal(f.now.Add(resetRetryDelay)) {
		t.Fatalf("first retry = %+v", got)
	}
	f.now = *got.NextAttemptAt
	f.m.tick(t.Context(), f.now)
	got = f.get().Schedules[0]
	if consumes := f.consumeCalls(); got.Status != resetProcessing || got.Attempts != 2 || got.Verification != nil || len(consumes) != 2 || consumes[0] != consumes[1] {
		t.Fatalf("count verification = %+v, calls = %+v", got, consumes)
	}
	f.mu.Lock()
	f.credits[resetTestAccount] = []map[string]any{} // The inventory count may lag the item list.
	f.mu.Unlock()
	f.now = *got.NextAttemptAt
	f.m.tick(t.Context(), f.now)
	if got, calls := f.get().Schedules[0], len(f.consumeCalls()); got.Status != resetRedeemed || calls != 2 {
		t.Fatalf("should verify without an extra consume: %+v, %d", got, calls)
	}
}

func TestResetSchedulerAmbiguousRejectionsStayReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		respond func(*resetFixture, http.ResponseWriter)
	}{
		{"429 after spend started", func(f *resetFixture, w http.ResponseWriter) {
			f.credits[resetTestAccount][0]["redeem_started_at"] = f.now
			w.WriteHeader(http.StatusTooManyRequests)
		}},
		{"truncated 429 despite untouched inventory", func(f *resetFixture, w http.ResponseWriter) {
			w.Header().Set("Content-Length", "1024")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"code":`)
		}},
		{"complete 408 despite untouched inventory", func(_ *resetFixture, w http.ResponseWriter) {
			writeJSON(w, http.StatusRequestTimeout, map[string]string{"error": "request timeout"})
		}},
		{"complete 499 despite untouched inventory", func(_ *resetFixture, w http.ResponseWriter) {
			writeJSON(w, 499, map[string]string{"error": "client closed request"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResetFixture(t)
			armed := f.arm(f.input())
			f.mu.Lock()
			f.onConsume = func(w http.ResponseWriter, _ *http.Request) bool {
				tc.respond(f, w)
				return true
			}
			f.mu.Unlock()
			f.now = armed.ScheduledFor
			f.m.tick(t.Context(), f.now)
			f.now = f.now.Add(time.Minute)
			f.m.tick(t.Context(), f.now)
			if got := f.get().Schedules[0]; got.Status != resetProcessing || len(f.consumeCalls()) != 1 || got.Attempts != 1 {
				t.Fatalf("consume replayed without proof: %+v", got)
			}
			f.mu.Lock()
			f.credits[resetTestAccount] = []map[string]any{}
			f.mu.Unlock()
			f.now = f.now.Add(time.Minute)
			f.m.tick(t.Context(), f.now)
			if job := f.get().Schedules[0]; job.Status != resetRedeemed || len(f.consumeCalls()) != 1 {
				t.Fatalf("read-only verification did not complete: %+v", job)
			}
		})
	}
}

func TestResetSchedulerRetryCapsAtThreeDispatches(t *testing.T) {
	f := newResetFixture(t)
	f.onConsume = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	armed := f.arm(f.input())
	f.now = armed.ScheduledFor
	for range 4 {
		f.m.tick(t.Context(), f.now)
		job := f.get().Schedules[0]
		if job.Status != resetProcessing || job.NextAttemptAt == nil {
			t.Fatalf("expected next verification: %+v", job)
		}
		f.now = *job.NextAttemptAt
	}
	if calls := f.consumeCalls(); len(calls) != 3 || calls[0] != calls[1] || calls[0] != calls[2] {
		t.Fatalf("consume did not reuse the byte-identical request body across three attempts: %+v", calls)
	}
}

func TestResetSchedulerCreateValidatesInventoryAndTiming(t *testing.T) {
	f := newResetFixture(t)
	for _, tc := range []struct {
		name   string
		modify func(*resetCreateInput)
	}{
		{"past", func(in *resetCreateInput) { in.ScheduledFor = new(f.now.Add(-time.Second)) }},
		{"expiry", func(in *resetCreateInput) { in.ExpiresAt = f.expiry.Add(time.Second) }},
		{"late", func(in *resetCreateInput) { in.ScheduledFor = new(f.expiry.Add(-time.Second)) }},
		{"missing credit", func(in *resetCreateInput) { in.CreditID = "missing" }},
		{"both times", func(in *resetCreateInput) { in.OffsetMinutes = new(15.0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := f.input()
			tc.modify(&in)
			if w := f.post("/schedules", in); w.Code != http.StatusBadRequest {
				t.Fatalf("invalid input accepted: %d %s", w.Code, w.Body)
			}
		})
	}
	in := f.input()
	in.ScheduledFor, in.OffsetMinutes = nil, new(15.0)
	f.mu.Lock()
	credit := f.credits[resetTestAccount][0]
	credit["is_supported_by_plan"] = false
	f.mu.Unlock()
	if w := f.post("/schedules", in); w.Code != http.StatusBadRequest {
		t.Fatalf("unsupported credit accepted: %d %s", w.Code, w.Body)
	}
	f.mu.Lock()
	credit["is_supported_by_plan"] = true
	f.mu.Unlock()
	if got := f.arm(in); !got.ScheduledFor.Equal(f.expiry.Add(-15 * time.Minute)) {
		t.Fatalf("offset schedule = %+v", got)
	}
}

func TestResetSchedulerUsageBalanceAndCache(t *testing.T) {
	f := newResetFixture(t)
	for range 2 {
		account := f.get().Accounts[0]
		credits, summary := account.CodexCredits, account.RateLimitResetCredits
		if credits == nil || credits.Balance == nil || *credits.Balance != 48712.7148375 || credits.HasCredits == nil || !*credits.HasCredits || len(credits.ApproxCloudMessages) != 2 || account.Credits[0].Title != "Full reset" {
			t.Fatalf("account credits = %+v", account)
		}
		if summary == nil || summary.AvailableCount == nil || *summary.AvailableCount != 1 || summary.ApplicableAvailableCount == nil || *summary.ApplicableAvailableCount != 0 {
			t.Fatalf("reset summary = %+v", summary)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.usageCalls != 1 {
		t.Fatalf("usage calls = %d, want one", f.usageCalls)
	}
	for _, tc := range []struct {
		raw  string
		want *float64
	}{{`{"balance":"48712.7148375000"}`, new(48712.7148375)}, {`{"balance":"0E-10"}`, new(0.0)}, {`{}`, nil}, {`{"balance":null}`, nil}} {
		var credits resetUsageCredits
		if err := json.Unmarshal([]byte(tc.raw), &credits); err != nil {
			t.Fatal(err)
		}
		if (credits.Balance == nil) != (tc.want == nil) || (tc.want != nil && *credits.Balance != *tc.want) {
			t.Fatalf("%s: parsed balance = %v, want %v", tc.raw, credits.Balance, tc.want)
		}
	}
}

func TestResetSchedulerConfig(t *testing.T) {
	t.Setenv("CODEX_AUTH_FILES", "")
	t.Setenv("CODEX_AUTH_BROKER_RESET_SCHEDULER", "")
	first := filepath.Join(t.TempDir(), "auth1.json")
	second := filepath.Join(t.TempDir(), "auth2.json")
	args := []string{"--auth-files", first + "," + second}
	cfg, err := loadConfig(args)
	if err != nil || cfg.resetScheduler || cfg.resetStateFile != filepath.Join(cfg.authFiles[0], "..", "reset-schedules.json") {
		t.Fatalf("default config: enabled=%t path=%q err=%v", cfg.resetScheduler, cfg.resetStateFile, err)
	}
	t.Setenv("CODEX_AUTH_BROKER_RESET_SCHEDULER", "1")
	statePath := filepath.Join(t.TempDir(), "state.json")
	cfg, err = loadConfig(append(args, "--reset-state-file", statePath))
	if err != nil || !cfg.resetScheduler || !strings.HasSuffix(cfg.resetStateFile, string(filepath.Separator)+"state.json") {
		t.Fatalf("enabled config: enabled=%t path=%q err=%v", cfg.resetScheduler, cfg.resetStateFile, err)
	}
}

func TestResetSchedulerPersistenceFailurePreventsConsume(t *testing.T) {
	f := newResetFixture(t)
	armed := f.arm(f.input())
	f.now = armed.ScheduledFor
	f.m.path = filepath.Join(f.m.path, "not-a-directory", "schedules.json")
	if err := f.m.runJob(t.Context(), armed.ID, f.now); err == nil {
		t.Fatal("claim should fail without a writable state file")
	}
	jobs, _ := f.m.snapshot()
	if consumes := f.consumeCalls(); len(consumes) != 0 || jobs[0].Status != resetArmed {
		t.Fatalf("failed claim was not rolled back: %+v, calls = %+v", jobs[0], consumes)
	}
}

func TestResetSchedulerAmbiguousServerErrorExpiresWithoutReplay(t *testing.T) {
	f := newResetFixture(t)
	armed := f.arm(f.input())
	f.onConsume = func(w http.ResponseWriter, _ *http.Request) bool {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unknown"})
		return true
	}
	f.now = armed.ScheduledFor
	f.m.tick(t.Context(), f.now)
	got := f.get().Schedules[0]
	if got.Status != resetProcessing || got.NextAttemptAt == nil {
		t.Fatalf("unexpected schedule after 5xx: %+v", got)
	}
	if w := f.post("/schedules", f.input()); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "unexpired dispatch") {
		t.Fatalf("ambiguous dispatch did not block rearm: %d %s", w.Code, w.Body)
	}
	f.now = *got.NextAttemptAt
	f.m.tick(t.Context(), f.now)
	f.now = f.expiry
	f.m.tick(t.Context(), f.now)
	got = f.get().Schedules[0]
	if calls := len(f.consumeCalls()); got.Status != resetFailed || got.LastError != "outcome unknown, not retried" || calls != 1 || got.NextAttemptAt != nil {
		t.Fatalf("ambiguous dispatch at expiry = %+v, consume calls = %d", got, calls)
	}
}

func TestResetSchedulerTimeoutAfterSpendDoesNotReplay(t *testing.T) {
	f := newResetFixture(t)
	armed := f.arm(f.input())
	f.mu.Lock()
	f.onConsume = func(_ http.ResponseWriter, r *http.Request) bool {
		f.credits[resetTestAccount] = []map[string]any{}
		<-r.Context().Done() // The client times out after the backend applied the spend.
		return true
	}
	f.mu.Unlock()
	f.m.upstream.client.Timeout = 100 * time.Millisecond
	f.now = armed.ScheduledFor
	f.m.tick(t.Context(), f.now)
	got := f.get().Schedules[0]
	if got.Status == resetProcessing {
		f.now = *got.NextAttemptAt
		f.m.tick(t.Context(), f.now)
		got = f.get().Schedules[0]
	}
	if calls := len(f.consumeCalls()); got.Status != resetRedeemed || got.Verification == nil || calls != 1 {
		t.Fatalf("timed-out dispatch = %+v, consume calls = %d", got, calls)
	}
}

func TestResetSchedulerDoesNotReplayAcceptedOrTimedOutDispatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		respond func(http.ResponseWriter, *http.Request) bool
	}{
		{"truncated accepted body", func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Length", "1024")
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"partial":`)
			return true
		}},
		{"timeout with untouched inventory", func(_ http.ResponseWriter, r *http.Request) bool {
			<-r.Context().Done()
			return true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newResetFixture(t)
			armed := f.arm(f.input())
			f.mu.Lock()
			f.onConsume = tc.respond
			f.mu.Unlock()
			f.m.upstream.client.Timeout = 100 * time.Millisecond
			f.now = armed.ScheduledFor
			f.m.tick(t.Context(), f.now)
			f.now = f.now.Add(time.Minute)
			f.m.tick(t.Context(), f.now)
			if job := f.get().Schedules[0]; job.Status != resetProcessing || job.Attempts != 1 || len(f.consumeCalls()) != 1 {
				t.Fatalf("attempt was replayed or not verified: %+v", job)
			}
			f.mu.Lock()
			f.credits[resetTestAccount] = []map[string]any{}
			f.mu.Unlock()
			f.now = f.now.Add(time.Minute)
			f.m.tick(t.Context(), f.now)
			if job := f.get().Schedules[0]; job.Status != resetRedeemed || len(f.consumeCalls()) != 1 {
				t.Fatalf("read-only verification did not complete: %+v", job)
			}
		})
	}
}

func TestResetSchedulerRejectsBadStateVersion(t *testing.T) {
	for _, version := range []string{"1", "99"} {
		t.Run(version, func(t *testing.T) {
			f := newResetFixture(t)
			f.m.close()
			data := []byte(`{"version":` + version + `}`)
			if err := os.WriteFile(f.m.path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if m, err := newResetManager(f.m.path, nil); m != nil || !errors.Is(err, errResetStateVersion) {
				t.Fatalf("unsupported version accepted: %v", err)
			}
			f.proxy.resets = nil
			f.proxy.cfg.resetScheduler, f.proxy.cfg.resetStateFile = true, f.m.path
			if err := f.proxy.configureResetScheduler(); err != nil || f.proxy.resets != nil {
				t.Fatalf("bad state should disable only the scheduler: %v", err)
			}
			health := httptest.NewRecorder()
			f.mux.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			if w := f.request(http.MethodGet, "", f.proxy.cfg.apiKey, "", nil); w.Code != http.StatusNotFound || health.Code != http.StatusOK {
				t.Fatalf("scheduler = %d, broker health = %d", w.Code, health.Code)
			}
			if got, err := os.ReadFile(f.m.path); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("incompatible state was changed: %v", err)
			}
		})
	}
}

func TestResetSchedulerStateLockRefusesSecondOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "schedules.json")
	first, err := newResetManager(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first.close)
	if second, err := newResetManager(path, nil); !errors.Is(err, errResetStateLocked) {
		if second != nil {
			second.close()
		}
		t.Fatalf("second owner was not refused: %v", err)
	}
	t.Run("symlink aliases before first write", func(t *testing.T) {
		dirAlias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(filepath.Dir(path), dirAlias); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlinks unavailable: %v", err)
			}
			t.Fatal(err)
		}
		leafAlias := filepath.Join(t.TempDir(), "inherited.json")
		if err := os.Symlink(path, leafAlias); err != nil {
			t.Fatal(err)
		}
		for _, alias := range []string{filepath.Join(dirAlias, filepath.Base(path)), leafAlias} {
			other, err := newResetManager(alias, nil)
			if other != nil {
				other.close()
			}
			if !errors.Is(err, errResetStateLocked) {
				t.Fatalf("alias locked a different file: %v", err)
			}
		}
		first.close()
		aliasOwner, err := newResetManager(leafAlias, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(aliasOwner.close)
		if aliasOwner.path != first.path {
			t.Fatalf("alias path %q did not resolve to %q", aliasOwner.path, first.path)
		}
		if err := aliasOwner.saveLocked(); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Lstat(leafAlias); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("saving through alias replaced the symlink: %v", err)
		}
		if _, err := os.Stat(first.path); err != nil {
			t.Fatalf("canonical state file was not written: %v", err)
		}
	})
	first.close()
	second, err := newResetManager(path, nil)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	t.Cleanup(second.close)
}

func TestResetSchedulerErrorCodesUseOnlyKnownLocalLabels(t *testing.T) {
	for _, tc := range []struct {
		body, label   string
		tokenRejected bool
	}{
		{`{"detail":{"code":"token_expired","message":"sensitive"}}`, "authentication_expired", true},
		{`{"error":{"code":"invalid_token"}}`, "authentication_invalid", true},
		{`{"error":{"code":"token_invalidated"}}`, "authentication_invalidated", true},
		{`{"error":{"code":"invalid_authentication"}}`, "authentication_invalid", false},
		{`{"error":{"code":"workspace_token_policy"}}`, "upstream_error", false},
		{`{"error":{"code":"plausible_private_value","message":"sensitive"}}`, "upstream_error", false},
		{`{"error":{"code":"UNKNOWN"},"code":"token_expired"}`, "upstream_error", false},
		{`{"detail":{"code":"token_expired"`, "upstream_error", false},
	} {
		if label, rejected := resetErrorDetails([]byte(tc.body)); label != tc.label || rejected != tc.tokenRejected {
			t.Fatalf("got label %q, token rejection %t; want %q, %t", label, rejected, tc.label, tc.tokenRejected)
		}
	}
	f := newResetFixture(t)
	f.onInventory = func(w http.ResponseWriter) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]string{
			"code": "plausible_private_value", "message": "not for the dashboard",
		}})
	}
	const want = "reset upstream returned HTTP 503 (upstream_error)"
	if got := f.get().Accounts[0].Error; got != want {
		t.Fatalf("status API inventory error = %q", got)
	}
	if w := f.post("/schedules", f.input()); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), want) || strings.Contains(w.Body.String(), "plausible_private_value") {
		t.Fatalf("mutation inventory error = %d %s", w.Code, w.Body)
	}
}

func TestResetSchedulerRenameSurvivesDirectorySyncError(t *testing.T) {
	f := newResetFixture(t)
	f.m.syncStateDir = func(string) error { return errors.New("synthetic directory fsync failure") }
	w := f.post("/schedules", f.input())
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), errResetDurability.Error()) {
		t.Fatalf("post-rename error = %d %s", w.Code, w.Body)
	}
	data, err := os.ReadFile(f.m.path)
	var disk resetState
	if err != nil || json.Unmarshal(data, &disk) != nil || len(disk.Schedules) != 1 || len(disk.Events) != 1 {
		t.Fatalf("renamed state unreadable: %v", err)
	}
	schedules, events := f.m.snapshot()
	if len(schedules) != 1 || schedules[0].ID != disk.Schedules[0].ID || len(events) != 1 || events[0] != disk.Events[0] {
		t.Fatalf("memory differs from renamed state: %+v %+v", schedules, events)
	}
	if duplicate := f.post("/schedules", f.input()); duplicate.Code != http.StatusConflict {
		t.Fatalf("saved schedule was not protected: %d %s", duplicate.Code, duplicate.Body)
	}
}

func TestResetSchedulerBoundsHistoryWithoutLosingDispatchMarkers(t *testing.T) {
	f := newResetFixture(t)
	active := f.arm(f.input())
	for i := range resetTerminalLimit + 3 {
		job := f.m.state.Schedules[0]
		job.ID, job.CreditID = "history-"+strconv.Itoa(i), "spent-"+strconv.Itoa(i)
		job.Status, job.CompletedAt = resetRedeemed, new(f.now.Add(-time.Duration(i+1)*time.Minute))
		if i == resetTerminalLimit+2 {
			job.DispatchedAt, job.DispatchAttempt = new(f.now.Add(-time.Hour)), 1
			job.Attempts = 1
		}
		f.m.state.Schedules = append(f.m.state.Schedules, job)
	}
	for i := range resetEventLimit + 3 {
		f.m.state.Events = append(f.m.state.Events, resetEvent{Kind: "armed", Message: strconv.Itoa(i)})
	}
	if err := f.m.saveLocked(); err != nil {
		t.Fatal(err)
	}
	f.restart()
	jobs, events := f.m.snapshot()
	if len(jobs) != resetTerminalLimit+2 || jobs[0].ID != active.ID || jobs[resetTerminalLimit].ID != "history-199" || jobs[len(jobs)-1].ID != "history-202" {
		t.Fatalf("pruned wrong jobs: %d remain", len(jobs))
	}
	if len(events) != resetEventLimit || events[0].Message != "502" || events[len(events)-1].Message != "3" {
		t.Fatalf("pruned wrong events: %d remain", len(events))
	}
	f.now = f.expiry
	if _, err := f.m.change(active.ID, nil); err != nil {
		t.Fatal(err)
	}
	jobs, events = f.m.snapshot()
	if len(jobs) != resetTerminalLimit || jobs[len(jobs)-1].ID != "history-198" || len(events) != resetEventLimit || events[0].Kind != resetCancelled {
		t.Fatalf("expired dispatch marker was not pruned: %d jobs, %d events", len(jobs), len(events))
	}
}

func TestResetSchedulerMissingClaimIsNoOp(t *testing.T) {
	f := newResetFixture(t)
	armed := f.arm(f.input())
	f.now = armed.ScheduledFor
	if err := f.m.runJob(t.Context(), "missing-job", f.now); err != nil {
		t.Fatalf("missing claim returned an error: %v", err)
	}
	jobs, events := f.m.snapshot()
	if len(jobs) != 1 || jobs[0].ID != armed.ID || jobs[0].Status != resetArmed || len(events) != 1 || len(f.consumeCalls()) != 0 {
		t.Fatalf("missing claim changed scheduler state: %+v, %+v", jobs, events)
	}
}

func TestResetSchedulerRejectsDanglingStateAliasToAuthFile(t *testing.T) {
	dir := t.TempDir()
	auth := filepath.Join(dir, "missing", "auth.json")
	for _, name := range []string{"reset-schedules.json", "override.json"} {
		t.Run(name, func(t *testing.T) {
			state := filepath.Join(dir, name)
			if err := os.Symlink(auth, state); err != nil {
				if runtime.GOOS == "windows" {
					t.Skipf("symlinks unavailable: %v", err)
				}
				t.Fatal(err)
			}
			t.Setenv("CODEX_AUTH_FILES", "")
			args := []string{"--reset-scheduler", "--auth-files", filepath.Join(dir, "first.json") + "," + auth}
			if name == "override.json" {
				args = append(args, "--reset-state-file", state)
			}
			cfg, err := loadConfig(args)
			if err != nil {
				t.Fatal(err)
			}
			proxy := &responsesProxy{cfg: cfg}
			if err := proxy.configureResetScheduler(); err == nil || err.Error() != "reset-state-file must not be an auth file" {
				if proxy.resets != nil {
					proxy.resets.close()
				}
				t.Fatalf("dangling state alias was not rejected: %v", err)
			}
			for _, path := range []string{filepath.Dir(auth), auth, auth + ".lock", state + ".lock"} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("path was touched before auth comparison: %q, %v", path, err)
				}
			}
		})
	}
}
