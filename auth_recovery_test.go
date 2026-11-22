package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const tokenExpiredBody = `{"error":{"message":"Provided authentication token is expired. Please try signing in again.","type":"invalid_request_error","code":"token_expired"}}`

const completedResponseSSE = "event: response.completed\n" +
	`data: {"type":"response.completed","response":{"id":"resp_recovered","model":"gpt-6.1-sol","status":"completed","output":[]}}` + "\n\n"

// writeRecoveryAuth writes an auth.json whose access token is far from its JWT
// exp, so the exp-based refresh in current never fires on its own.
func writeRecoveryAuth(t *testing.T, accessToken string) string {
	t.Helper()
	authFile := filepath.Join(t.TempDir(), "auth.json")
	payload, err := json.Marshal(map[string]any{"tokens": map[string]any{
		"access_token": accessToken, "refresh_token": "refresh-old", "account_id": "acct_test",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(authFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	return authFile
}

// fakeTokenEndpoint stands in for auth.openai.com: each call returns the next
// access token from tokens (or status when status is not 200).
func fakeTokenEndpoint(calls *atomic.Int32, status int, tokens ...string) *http.Client {
	return &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		n := int(calls.Add(1))
		// Widen the window in which concurrent callers could race a second refresh.
		time.Sleep(20 * time.Millisecond)
		body := `{"error":"invalid_grant","error_description":"refresh_token_reused"}`
		if status == http.StatusOK {
			body = `{"access_token":"` + tokens[min(n, len(tokens))-1] + `","refresh_token":"refresh-new","expires_in":864000}`
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	})}
}

func recoveryProxy(t *testing.T, upstream http.Handler, authFile string, tokenClient *http.Client) *responsesProxy {
	t.Helper()
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	return &responsesProxy{
		cfg:      config{upstreamURL: server.URL},
		pool:     newAccountPool([]string{authFile}, 10*time.Minute, tokenClient),
		client:   server.Client(),
		requests: newRequestLogStore(50),
	}
}

func postResponses(proxy *responsesProxy) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.1-sol","input":"hi","stream":false}`))
	recorder := httptest.NewRecorder()
	proxy.handleResponses(recorder, request)
	return recorder
}

// Regression for 2026-11-21: upstream answered 401 token_expired for a token
// whose JWT exp was 8 days away, and the broker kept sending it for ~23 h.
// Concurrent requests that all hit the 401 must share exactly one forced
// refresh, each be replayed once with the new token, and succeed.
func TestResponsesUpstream401ForcesOneSharedRefreshAndRetries(t *testing.T) {
	rejected := fakeAccessToken(t, "acct_test", time.Now().Add(8*24*time.Hour))
	fresh := fakeAccessToken(t, "acct_test", time.Now().Add(10*24*time.Hour))
	authFile := writeRecoveryAuth(t, rejected)

	const workers = 8
	var rejectedCalls, freshCalls, otherCalls atomic.Int32
	arrived := make(chan struct{}, workers)
	allArrived := make(chan struct{})
	go func() {
		for range workers {
			<-arrived
		}
		close(allArrived)
	}()
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer " + rejected:
			rejectedCalls.Add(1)
			// Hold every first attempt until all workers carry the rejected
			// token, so the forced refreshes genuinely overlap.
			arrived <- struct{}{}
			select {
			case <-allArrived:
			case <-time.After(5 * time.Second):
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, tokenExpiredBody)
		case "Bearer " + fresh:
			freshCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, completedResponseSSE)
		default:
			otherCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	var refreshCalls atomic.Int32
	proxy := recoveryProxy(t, upstream, authFile, fakeTokenEndpoint(&refreshCalls, http.StatusOK, fresh))

	recorders := make([]*httptest.ResponseRecorder, workers)
	var group sync.WaitGroup
	for i := range workers {
		group.Go(func() {
			recorders[i] = postResponses(proxy)
		})
	}
	group.Wait()

	for i, recorder := range recorders {
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "resp_recovered") {
			t.Fatalf("worker %d: status = %d, body = %s", i, recorder.Code, recorder.Body.String())
		}
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("token refresh calls = %d, want exactly 1 shared forced refresh", got)
	}
	if got := rejectedCalls.Load(); got != workers {
		t.Fatalf("attempts with the rejected token = %d, want %d", got, workers)
	}
	if got := freshCalls.Load(); got != workers {
		t.Fatalf("retries with the refreshed token = %d, want %d (one per request)", got, workers)
	}
	if got := otherCalls.Load(); got != 0 {
		t.Fatalf("upstream calls with an unexpected token = %d", got)
	}
	doc, err := readAuthDocument(authFile)
	if err != nil {
		t.Fatal(err)
	}
	if doc.tokens.AccessToken != fresh || doc.tokens.RefreshToken != "refresh-new" {
		t.Fatal("forced refresh did not persist the new tokens to auth.json")
	}
	if _, ok := doc.raw["last_refresh"]; !ok {
		t.Fatal("forced refresh did not stamp last_refresh like a normal refresh")
	}
}

// When even the refreshed token is rejected, later requests must not rotate the
// refresh token again inside forcedRefreshMinInterval (no refresh storm), and
// the skipped refresh is logged once per pause, not per request.
func TestResponsesUpstream401RefreshIsRateLimitedPerAccount(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	rejected := fakeAccessToken(t, "acct_test", time.Now().Add(8*24*time.Hour))
	fresh := fakeAccessToken(t, "acct_test", time.Now().Add(10*24*time.Hour))
	authFile := writeRecoveryAuth(t, rejected)

	var upstreamCalls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, tokenExpiredBody)
	})
	var refreshCalls atomic.Int32
	proxy := recoveryProxy(t, upstream, authFile, fakeTokenEndpoint(&refreshCalls, http.StatusOK, fresh))

	const requests = 5
	for i := range requests {
		recorder := postResponses(proxy)
		if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), "token_expired") {
			t.Fatalf("request %d: status = %d, body = %s, want the upstream 401 token_expired", i, recorder.Code, recorder.Body.String())
		}
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("token refresh calls = %d, want 1 within %s", got, forcedRefreshMinInterval)
	}
	// First request: original + one retry. Every later one: a single attempt,
	// because its forced refresh is throttled and nothing is replayed.
	if got, want := upstreamCalls.Load(), int32(2+(requests-1)); got != want {
		t.Fatalf("upstream calls = %d, want %d", got, want)
	}
	if got := strings.Count(logs.String(), "logged once per pause"); got != 1 {
		t.Fatalf("throttled-refresh log lines = %d, want 1", got)
	}
}

// A failed forced refresh (dead refresh token) returns the original upstream
// error rather than masking it, and does not replay the request.
func TestResponsesUpstream401RefreshFailureReturnsOriginalError(t *testing.T) {
	rejected := fakeAccessToken(t, "acct_test", time.Now().Add(8*24*time.Hour))
	authFile := writeRecoveryAuth(t, rejected)

	var upstreamCalls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, tokenExpiredBody)
	})
	var refreshCalls atomic.Int32
	proxy := recoveryProxy(t, upstream, authFile, fakeTokenEndpoint(&refreshCalls, http.StatusUnauthorized))

	recorder := postResponses(proxy)
	if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), "token_expired") {
		t.Fatalf("status = %d, body = %s, want the original upstream 401 token_expired", recorder.Code, recorder.Body.String())
	}
	if refreshCalls.Load() != 1 || upstreamCalls.Load() != 1 {
		t.Fatalf("refresh calls = %d, upstream calls = %d, want 1 and 1", refreshCalls.Load(), upstreamCalls.Load())
	}
	doc, err := readAuthDocument(authFile)
	if err != nil {
		t.Fatal(err)
	}
	if doc.tokens.AccessToken != rejected || doc.tokens.RefreshToken != "refresh-old" {
		t.Fatal("failed refresh must leave auth.json untouched")
	}
}

// The models list (and so /v1/models) recovers the same way.
func TestUpstreamModels401ForcesRefreshAndRetries(t *testing.T) {
	rejected := fakeAccessToken(t, "acct_test", time.Now().Add(8*24*time.Hour))
	fresh := fakeAccessToken(t, "acct_test", time.Now().Add(10*24*time.Hour))
	authFile := writeRecoveryAuth(t, rejected)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+fresh {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, tokenExpiredBody)
			return
		}
		_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-6.1-sol","visibility":"list","supported_in_api":true}]}`)
	})
	var refreshCalls atomic.Int32
	proxy := recoveryProxy(t, upstream, authFile, fakeTokenEndpoint(&refreshCalls, http.StatusOK, fresh))
	proxy.cfg.modelsURL = proxy.cfg.upstreamURL

	ids, err := proxy.fetchUpstreamModelIDs(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "gpt-6.1-sol" || refreshCalls.Load() != 1 {
		t.Fatalf("ids = %v, refresh calls = %d", ids, refreshCalls.Load())
	}
}

// fixedTokenEndpoint answers every token request with respond's result, counting calls.
func fixedTokenEndpoint(calls *atomic.Int32, respond func(*http.Request) (*http.Response, error)) *http.Client {
	return &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		calls.Add(1)
		return respond(request)
	})}
}

func tokenReply(request *http.Request, status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
}

func freshTokenReply(token string) func(*http.Request) (*http.Response, error) {
	return func(request *http.Request) (*http.Response, error) {
		return tokenReply(request, http.StatusOK, `{"access_token":"`+token+`","refresh_token":"refresh-new","expires_in":864000}`)
	}
}

// Only a token-endpoint verdict (new tokens or a 4xx rejection) pauses forced
// refreshes for forcedRefreshMinInterval. A transport error, timeout or 5xx says
// nothing about the refresh token, so it pauses only for the short backoff and a
// later forced refresh goes through.
func TestForcedRefreshPausesLongOnlyAfterTokenEndpointVerdict(t *testing.T) {
	cases := []struct {
		name    string
		respond func(*http.Request) (*http.Response, error)
		long    bool
	}{
		{"oauth rejection", func(r *http.Request) (*http.Response, error) {
			return tokenReply(r, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"refresh_token_reused"}`)
		}, true},
		{"server error", func(r *http.Request) (*http.Response, error) {
			return tokenReply(r, http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`)
		}, false},
		{"transport error", func(*http.Request) (*http.Response, error) {
			return nil, io.ErrUnexpectedEOF
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rejected := fakeAccessToken(t, "acct_test", time.Now().Add(8*24*time.Hour))
			fresh := fakeAccessToken(t, "acct_test", time.Now().Add(10*24*time.Hour))
			var calls atomic.Int32
			var succeed atomic.Bool
			client := fixedTokenEndpoint(&calls, func(r *http.Request) (*http.Response, error) {
				if succeed.Load() {
					return freshTokenReply(fresh)(r)
				}
				return tc.respond(r)
			})
			mgr := &authManager{authFile: writeRecoveryAuth(t, rejected), refreshSkew: time.Minute, client: client}

			if _, err := mgr.forceRefresh(t.Context(), rejected); err == nil {
				t.Fatal("forced refresh succeeded, want the token endpoint failure")
			}
			pause := time.Until(mgr.forcedPausedUntil)
			if tc.long && pause < forcedRefreshMinInterval-time.Minute {
				t.Fatalf("pause = %s, want about %s after an OAuth verdict", pause, forcedRefreshMinInterval)
			}
			if !tc.long && (pause <= 0 || pause > forcedRefreshRetryBackoff) {
				t.Fatalf("pause = %s, want at most %s after a failure without a verdict", pause, forcedRefreshRetryBackoff)
			}

			// Inside the pause: throttled, and only the first caller is told to log it.
			_, err := mgr.forceRefresh(t.Context(), rejected)
			first, ok := errors.AsType[*forcedRefreshThrottledError](err)
			if !ok || !first.firstInWindow {
				t.Fatalf("first call inside pause: err = %v, want throttled with firstInWindow", err)
			}
			_, err = mgr.forceRefresh(t.Context(), rejected)
			if second, ok := errors.AsType[*forcedRefreshThrottledError](err); !ok || second.firstInWindow {
				t.Fatalf("second call inside pause: err = %v, want throttled without firstInWindow", err)
			}

			// Once the pause is over a forced refresh reaches the endpoint again.
			mgr.forcedPausedUntil = time.Now().Add(-time.Second)
			succeed.Store(true)
			material, err := mgr.forceRefresh(t.Context(), rejected)
			if err != nil || material.AccessToken != fresh {
				t.Fatalf("refresh after pause: err = %v", err)
			}
			if got := calls.Load(); got != 2 {
				t.Fatalf("token endpoint calls = %d, want 2", got)
			}
			if pause := time.Until(mgr.forcedPausedUntil); pause < forcedRefreshMinInterval-time.Minute {
				t.Fatalf("pause after success = %s, want about %s", pause, forcedRefreshMinInterval)
			}
		})
	}
}

// A caller that goes away mid-exchange must not abandon a refresh whose new
// refresh token auth.openai.com may already have issued: the exchange and the
// write to auth.json finish anyway, on both the forced and the exp-based path.
func TestRefreshCompletesAfterCallerCancels(t *testing.T) {
	for _, forced := range []bool{true, false} {
		name := "exp-based"
		if forced {
			name = "forced"
		}
		t.Run(name, func(t *testing.T) {
			stale := fakeAccessToken(t, "acct_test", time.Now().Add(8*24*time.Hour))
			if !forced {
				stale = fakeAccessToken(t, "acct_test", time.Now().Add(-time.Minute))
			}
			fresh := fakeAccessToken(t, "acct_test", time.Now().Add(10*24*time.Hour))
			authFile := writeRecoveryAuth(t, stale)
			started, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			client := fixedTokenEndpoint(&calls, func(r *http.Request) (*http.Response, error) {
				close(started)
				<-release
				if err := r.Context().Err(); err != nil {
					return nil, err
				}
				return freshTokenReply(fresh)(r)
			})
			mgr := &authManager{authFile: authFile, refreshSkew: time.Minute, client: client}
			ctx, cancel := context.WithCancel(t.Context())
			go func() {
				<-started
				cancel()
				close(release)
			}()

			var err error
			if forced {
				_, err = mgr.forceRefresh(ctx, stale)
			} else {
				_, err = mgr.current(ctx)
			}
			if err != nil {
				t.Fatalf("refresh err = %v, want the exchange to finish despite the cancel", err)
			}
			doc, err := readAuthDocument(authFile)
			if err != nil {
				t.Fatal(err)
			}
			if doc.tokens.AccessToken != fresh || doc.tokens.RefreshToken != "refresh-new" {
				t.Fatal("rotated tokens were not persisted after the caller canceled")
			}
		})
	}
}

// An account whose token stays rejected after the forced refresh is benched and
// the request moves to the next account; the 401 reaches the client only when
// every account rejects it.
func TestResponsesTokenRejectedAccountRotatesToNext(t *testing.T) {
	rejected := fakeAccessToken(t, "acct_one", time.Now().Add(8*24*time.Hour))
	good := fakeAccessToken(t, "acct_two", time.Now().Add(8*24*time.Hour))
	var rejectedCalls, goodCalls atomic.Int32
	var goodWorks atomic.Bool
	goodWorks.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+good && goodWorks.Load() {
			goodCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, completedResponseSSE)
			return
		}
		rejectedCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, tokenExpiredBody)
	}))
	t.Cleanup(upstream.Close)
	var refreshCalls atomic.Int32
	tokenClient := fixedTokenEndpoint(&refreshCalls, func(r *http.Request) (*http.Response, error) {
		return tokenReply(r, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"refresh_token_reused"}`)
	})
	proxy := &responsesProxy{
		cfg:      config{upstreamURL: upstream.URL},
		pool:     newAccountPool([]string{writeRecoveryAuth(t, rejected), writeRecoveryAuth(t, good)}, 10*time.Minute, tokenClient),
		client:   upstream.Client(),
		requests: newRequestLogStore(50),
	}

	for i := range 2 {
		recorder := postResponses(proxy)
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "resp_recovered") {
			t.Fatalf("request %d: status = %d, body = %s, want 200 from the second account", i, recorder.Code, recorder.Body.String())
		}
	}
	if rejectedCalls.Load() != 1 || goodCalls.Load() != 2 || refreshCalls.Load() != 1 {
		t.Fatalf("rejected calls = %d, good calls = %d, refresh calls = %d; want 1, 2, 1",
			rejectedCalls.Load(), goodCalls.Load(), refreshCalls.Load())
	}
	if proxy.pool.accounts[0].available(time.Now()) {
		t.Fatal("account with the rejected token was not benched")
	}

	// Every account rejects its token: the client sees the upstream 401.
	goodWorks.Store(false)
	proxy.pool.accounts[0].clearCooldown()
	recorder := postResponses(proxy)
	if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), "token_expired") {
		t.Fatalf("all rejected: status = %d, body = %s, want the upstream 401 token_expired", recorder.Code, recorder.Body.String())
	}
}

// A 401 that blames something other than the token is relayed as before:
// no forced refresh, no replay.
func TestNonToken401PassesThroughWithoutRefresh(t *testing.T) {
	token := fakeAccessToken(t, "acct_test", time.Now().Add(8*24*time.Hour))
	var upstreamCalls, refreshCalls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"Workspace access denied","type":"invalid_request_error","code":"workspace_access_denied"}}`)
	})
	proxy := recoveryProxy(t, upstream, writeRecoveryAuth(t, token), fixedTokenEndpoint(&refreshCalls, freshTokenReply(token)))

	recorder := postResponses(proxy)
	if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), "workspace_access_denied") {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if upstreamCalls.Load() != 1 || refreshCalls.Load() != 0 {
		t.Fatalf("upstream calls = %d, refresh calls = %d, want 1 and 0", upstreamCalls.Load(), refreshCalls.Load())
	}
}

func TestUpstreamTokenRejectedClassifiesBodies(t *testing.T) {
	cases := map[string]bool{
		tokenExpiredBody: true,
		`{"error":{"code":"token_invalidated","message":"x"}}`:                                 true,
		`{"detail":"Could not parse your authentication token. Please try signing in again."}`: true,
		``: true,
		`{"error":{"code":"workspace_access_denied","message":"no access"}}`: false,
		`{"detail":"This feature is not enabled for your plan."}`:            false,
	}
	for body, want := range cases {
		if got := upstreamTokenRejected([]byte(body)); got != want {
			t.Errorf("upstreamTokenRejected(%q) = %t, want %t", body, got, want)
		}
	}
}

// The Responses WebSocket handshake recovers from a token 401 the same way.
func TestResponsesWebSocketHandshake401ForcesRefreshAndRedials(t *testing.T) {
	rejected := fakeAccessToken(t, "acct_test", time.Now().Add(8*24*time.Hour))
	fresh := fakeAccessToken(t, "acct_test", time.Now().Add(10*24*time.Hour))
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+fresh {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, tokenExpiredBody)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
	})
	var refreshCalls atomic.Int32
	proxy := recoveryProxy(t, upstream, writeRecoveryAuth(t, rejected), fixedTokenEndpoint(&refreshCalls, freshTokenReply(fresh)))

	conn, _, _, err := proxy.dialResponsesWebSocket(t.Context(), httptest.NewRequest(http.MethodGet, "/v1/responses", nil))
	if err != nil {
		t.Fatalf("dial err = %v, want the redial with the refreshed token to succeed", err)
	}
	conn.CloseNow()
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refresh calls = %d, want 1", got)
	}
}
