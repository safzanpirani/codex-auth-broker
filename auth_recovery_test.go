package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
// refresh token again inside forcedRefreshMinInterval: no refresh storm.
func TestResponsesUpstream401RefreshIsRateLimitedPerAccount(t *testing.T) {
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
