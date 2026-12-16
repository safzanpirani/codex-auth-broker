package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

const maxRequestBodyBytes = 128 * 1024 * 1024

const (
	// codexBetaFeaturesHeader opts a request into experimental Codex backend
	// features. Clients send it; the broker forwards it rather than inventing it.
	codexBetaFeaturesHeader = "x-codex-beta-features"
	// remoteCompactionFeature gates native Codex compaction. A request carrying a
	// compaction_trigger input item is rejected upstream without it.
	remoteCompactionFeature = "remote_compaction_v2"
	// codexRoutingHintHeader is sent by the official Codex client for
	// ChatGPT-authenticated requests. The backend uses it alongside the request
	// body's model and service_tier when selecting a route.
	codexRoutingHintHeader = "x-codex-routing-hint"
)

type responsesProxy struct {
	cfg      config
	pool     *accountPool
	requests *requestLogStore
	client   *http.Client
	// limiter is the global semaphore around upstream Codex calls. nil means
	// unlimited; all its methods are nil-safe.
	limiter  *concurrencyLimiter
	activity brokerActivity
	// keys resolves bearer tokens to named clients. nil falls back to an
	// implicit registry built from cfg.apiKey (see registry()).
	keys        *keyRegistry
	liveCalls   liveCallStore
	tierCatalog sync.Map // *account -> *accountTierCatalog
	resets      *resetManager
	// persistent caches persistent-mode instructions; nil disables injection.
	persistent *persistentState
}

// dispatchFailure describes why the failover loop could not return a usable
// upstream response (all accounts rate-limited, auth failed, or a transport
// error). It carries what handleResponses needs to relay to the client.
type dispatchFailure struct {
	status          int
	message         string
	body            []byte
	retryAfter      time.Time
	window          string
	upstreamHeaders map[string]string
}

type requestInfo struct {
	Model                   string
	NormalizedModel         string
	ReasoningEffort         string
	ServiceTier             string
	Stream                  bool
	PromptCacheKeySet       bool
	PromptCacheKey          string
	PromptCacheRetentionSet bool
	PromptCacheRetention    string
	CompactionTrigger       bool
	// Persistent marks a request sent in GPT-6.3 Astra persistent mode
	// (reasoning.effort "persistent", sent upstream as "disabled").
	Persistent bool
	// PersistentSession identifies the conversation of a persistent request:
	// the client's session-id header, else its own conversation key. Never the
	// configured constant prompt cache key.
	PersistentSession string
}

func (p *responsesProxy) handleHealth(w http.ResponseWriter, _ *http.Request) {
	totalAccounts, availableAccounts := p.pool.availability(time.Now())
	writeJSON(w, http.StatusOK, map[string]any{
		"status":             "ok",
		"version":            version,
		"commit":             commit,
		"mode":               "responses-proxy",
		"accounts_total":     totalAccounts,
		"accounts_available": availableAccounts,
		"concurrency":        p.concurrencyStats(),
	})
}

func (p *responsesProxy) handleModels(w http.ResponseWriter, r *http.Request) {
	logEntry := p.beginRequestLog(r)
	defer logEntry.finish()
	if !p.authorizedClient(r) {
		logEntry.markError(http.StatusUnauthorized, "unauthorized")
		writeProxyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	ids := p.cfg.models
	if len(ids) == 0 {
		// No static list configured: proxy the live Codex model catalog.
		fetched, err := p.fetchUpstreamModelIDs(r.Context())
		if err != nil {
			logEntry.markError(http.StatusBadGateway, "upstream models fetch failed: "+err.Error())
			log.Printf("upstream models error: %v", err)
			writeProxyError(w, http.StatusBadGateway, "failed to fetch upstream Codex model list: "+err.Error())
			return
		}
		ids = fetched
	}

	now := time.Now().Unix()
	models := make([]map[string]any, 0, len(ids))
	for _, model := range ids {
		entry := map[string]any{
			"id":       model,
			"object":   "model",
			"created":  now,
			"owned_by": "codex-auth-broker",
		}
		if window, ok := modelContextWindow(model); ok {
			// context_window is the Codex catalog name; context_length is what
			// generic OpenAI-compatible model discovery reads.
			entry["context_window"] = window
			entry["context_length"] = window
		}
		models = append(models, entry)
	}
	logEntry.markStatus(http.StatusOK)
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": models})
}

// modelContextWindows holds the default Codex context window per model, in
// tokens, as the Codex models catalog reports it. GPT-6.1 Sol and Terra and
// GPT-6.2 Sol default to 500K through Codex; the other GPT-6 models default to
// 272K. Models without an entry advertise no window.
var modelContextWindows = map[string]int64{
	"gpt-6.1-sol":   500_000,
	"gpt-6.1-terra": 500_000,
	"gpt-6.2-sol":   500_000,
	"gpt-6.2-astra": 272_000,
	"gpt-6.3-astra": 272_000,
	"gpt-6-astra":   272_000,
	"gpt-6-sol":     272_000,
	"gpt-6-luna":    272_000,
}

// modelContextWindow resolves a client-facing model id, including effort
// suffixes and dated snapshots, to its default context window.
func modelContextWindow(id string) (int64, bool) {
	model, _ := normalizeFactoryModel(id)
	model = strings.ToLower(model)
	if window, ok := modelContextWindows[model]; ok {
		return window, true
	}
	for candidate, window := range modelContextWindows {
		if isDatedModelSnapshot(model, candidate) {
			return window, true
		}
	}
	return 0, false
}

// upstreamModel is the subset of the Codex models endpoint response we consume.
type upstreamModel struct {
	Slug           string `json:"slug"`
	Visibility     string `json:"visibility"`
	SupportedInAPI bool   `json:"supported_in_api"`
	ServiceTiers   []struct {
		ID string `json:"id"`
	} `json:"service_tiers"`
	SupportedReasoningLevels []struct {
		Effort string `json:"effort"`
	} `json:"supported_reasoning_levels"`
	ModelMessages *struct {
		PersistentInstructions string                `json:"persistent_instructions"`
		PersistentTurnBudget   *persistentTurnBudget `json:"persistent_turn_budget"`
	} `json:"model_messages"`
}

// fetchUpstreamModelIDs calls the Codex models endpoint with the broker's
// stored auth and returns model ids in the broker's client-facing form:
// the bare slug followed by one "slug(effort)" variant per supported reasoning
// level. Only models with visibility "list" and supported_in_api are included.
func (p *responsesProxy) fetchUpstreamModelIDs(ctx context.Context) ([]string, error) {
	models, err := p.fetchUpstreamModels(ctx, p.pool.preferred(time.Now()))
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(models)*5)
	for _, m := range models {
		if m.Slug == "" || m.Visibility != "list" || !m.SupportedInAPI {
			continue
		}
		ids = append(ids, m.Slug)
		seen := map[string]bool{}
		for _, level := range m.SupportedReasoningLevels {
			if effort := normalizeReasoningEffort(level.Effort); effort != "" && !seen[effort] {
				seen[effort] = true
				ids = append(ids, m.Slug+"("+effort+")")
			}
		}
	}
	return ids, nil
}

func (p *responsesProxy) fetchUpstreamModels(ctx context.Context, acct *account) ([]upstreamModel, error) {
	if acct == nil {
		return nil, errors.New("no Codex accounts configured")
	}
	access, err := acct.mgr.current(ctx)
	if err != nil {
		return nil, fmt.Errorf("Codex auth failed: %w", err)
	}

	endpoint := p.cfg.modelsURL
	if clientVersion := strings.TrimSpace(p.cfg.modelsClientVersion); clientVersion != "" {
		sep := "?"
		if strings.Contains(endpoint, "?") {
			sep = "&"
		}
		endpoint += sep + "client_version=" + url.QueryEscape(clientVersion)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build upstream models request failed: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+access.AccessToken)
	req.Header.Set("chatgpt-account-id", access.AccountID)
	p.setClientIdentity(req)
	req.Header.Set("OpenAI-Beta", "responses=experimental")
	req.Header.Set("Accept", "application/json")

	resp, _, err := p.doWithAuthRecovery(p.client, acct, access, req)
	if err != nil {
		return nil, fmt.Errorf("upstream request failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("upstream returned %d: %s", resp.StatusCode, summarizeUpstreamError(body, resp.StatusCode))
	}

	var parsed struct {
		Models []upstreamModel `json:"models"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode upstream models failed: %w", err)
	}

	return parsed.Models, nil
}

func (p *responsesProxy) handleResponses(w http.ResponseWriter, r *http.Request) {
	logEntry := p.beginRequestLog(r)
	defer logEntry.finish()
	if !p.authorizedClient(r) {
		logEntry.markError(http.StatusUnauthorized, "unauthorized")
		writeProxyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	body, err := decodeRequestBody(r.Body, r.Header.Get("Content-Encoding"))
	if err != nil {
		logEntry.markError(http.StatusBadRequest, err.Error())
		writeProxyError(w, http.StatusBadRequest, err.Error())
		return
	}
	info := normalizeResponsesBody(body, p.cfg, r)
	p.applyPersistentMode(r, body, info)
	logEntry.markRequest(body, info, r)
	log.Printf("responses request model=%s normalized=%s service_tier=%s stream=%t prompt_cache_key=%t prompt_cache_retention=%s",
		truncateLogField(info.Model, 256), truncateLogField(info.NormalizedModel, 256), info.ServiceTier, info.Stream,
		info.PromptCacheKeySet, truncateLogField(valueOr(info.PromptCacheRetention, "none"), 64))

	upstreamBody := body
	if !info.Stream {
		upstreamBody = copyMap(body)
		upstreamBody["stream"] = true
	}
	encoded, err := json.Marshal(upstreamBody)
	if err != nil {
		logEntry.markError(http.StatusBadRequest, "invalid request body")
		writeProxyError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	release, limitFail := p.acquireGeneration(r.Context())
	if limitFail != nil {
		p.writeDispatchFailure(w, logEntry, limitFail)
		return
	}
	// Held until the handler returns, so a streaming response occupies its slot
	// for the full duration of the stream.
	defer release()
	resp, fail := p.dispatchUpstream(r.Context(), encoded, info, body, r)
	if fail != nil {
		p.writeDispatchFailure(w, logEntry, fail)
		return
	}
	defer resp.Body.Close()
	logEntry.markUpstreamStatus(resp.StatusCode)
	captureUpstreamHeaders(w, logEntry, resp.Header)
	if state := resp.Header.Get("x-codex-turn-state"); state != "" {
		w.Header().Set("x-codex-turn-state", state)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		logEntry.markError(resp.StatusCode, summarizeUpstreamError(responseBody, resp.StatusCode))
		log.Printf("upstream responses error status=%d model=%s body_len=%d summary=%q request_shape=%s",
			resp.StatusCode, truncateLogField(info.NormalizedModel, 256), len(responseBody),
			summarizeUpstreamError(responseBody, resp.StatusCode), requestShape(upstreamBody))
		if len(bytes.TrimSpace(responseBody)) == 0 {
			writeProxyError(w, resp.StatusCode, fmt.Sprintf("upstream returned %d with an empty body", resp.StatusCode))
			return
		}
		copyResponseHeaders(w, resp.Header, info.Stream)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(normalizeUpstreamErrorBody(responseBody, resp.StatusCode))
		return
	}
	if !info.Stream {
		finalResponse, err := aggregateResponsesSSE(resp.Body)
		if err != nil {
			logEntry.markError(http.StatusBadGateway, "aggregate upstream stream failed: "+err.Error())
			writeProxyError(w, http.StatusBadGateway, "aggregate upstream stream failed: "+err.Error())
			return
		}
		switch stringField(finalResponse, "status") {
		case "failed":
			logEntry.markStreamError("upstream response failed")
		case "incomplete":
			logEntry.markStreamError("upstream response incomplete")
		}
		logEntry.markUsage(logUsage(finalResponse))
		recordAppliedServiceTier(logEntry, info.ServiceTier, extractServiceTier(finalResponse))
		logEntry.markStatus(http.StatusOK)
		writeJSON(w, http.StatusOK, finalResponse)
		return
	}
	logEntry.markStatus(resp.StatusCode)
	copyResponseHeaders(w, resp.Header, true)
	w.WriteHeader(resp.StatusCode)
	usage, appliedTier, streamErr := copyStreamingResponse(w, resp.Body)
	logEntry.markUsage(usage)
	if streamErr != nil {
		logEntry.markStreamError(streamErr.Error())
	}
	recordAppliedServiceTier(logEntry, info.ServiceTier, appliedTier)
}

// dispatchUpstream sends the (already-encoded, stream=true) responses request,
// rotating to the next available account whenever an account returns 429. It
// returns a usable *http.Response for any non-429 status (success or an error
// the caller relays as-is), or a dispatchFailure when no account could serve the
// request. The response body is the caller's to close.
func (p *responsesProxy) dispatchUpstream(ctx context.Context, encoded []byte, info requestInfo, body map[string]any, r *http.Request) (*http.Response, *dispatchFailure) {
	n := p.pool.size()
	if n == 0 {
		return nil, &dispatchFailure{status: http.StatusBadGateway, message: "no Codex accounts configured"}
	}
	var lastRateLimit, lastTokenReject *dispatchFailure
	var lastAuthErr error
	for attempt := 0; attempt < n; attempt++ {
		if ctx.Err() != nil {
			return nil, &dispatchFailure{status: http.StatusRequestTimeout, message: "request canceled"}
		}
		now := time.Now()
		acct, err := p.pool.pick(now)
		if err != nil {
			break // every account is cooling down
		}
		access, err := acct.mgr.current(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, &dispatchFailure{status: http.StatusRequestTimeout, message: "request canceled"}
			}
			acct.cool(now, now.Add(authErrorCooldown), "auth error: "+err.Error())
			lastAuthErr = err
			log.Printf("codex account %s auth failed: %v; rotating", acct.label, err)
			continue
		}
		// Validate after account selection, including each failover attempt: tier
		// eligibility is account-specific. Keep requested intent in info/logs.
		wireBody, wireEncoded := body, encoded
		if tier := stringField(body, "service_tier"); tier == "priority" && !p.accountSupportsTier(ctx, acct, info.NormalizedModel, tier) {
			wireBody = copyMap(body)
			delete(wireBody, "service_tier")
			wireBody["stream"] = true
			wireEncoded, err = json.Marshal(wireBody)
			if err != nil {
				return nil, &dispatchFailure{status: http.StatusBadGateway, message: "encode upstream request failed"}
			}
		}
		req, err := p.buildUpstreamRequest(ctx, wireEncoded, info, wireBody, r, access)
		if err != nil {
			return nil, &dispatchFailure{status: http.StatusBadGateway, message: "build upstream request failed"}
		}
		resp, tokenRejected, err := p.doWithAuthRecovery(p.client, acct, access, req)
		if err != nil {
			// Transport failure is not a rate limit; surface it rather than
			// burning other accounts on what is likely a broker-side problem.
			return nil, &dispatchFailure{status: http.StatusBadGateway, message: "upstream request failed: " + err.Error()}
		}
		if tokenRejected {
			rejectBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			lastTokenReject = &dispatchFailure{status: resp.StatusCode, body: rejectBody, upstreamHeaders: diagnosticUpstreamHeaders(resp.Header)}
			p.benchTokenRejected(acct, n, attempt)
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			rlBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
			resp.Body.Close()
			rlNow := time.Now()
			until, window, source := deriveCooldown(resp, rlBody, rlNow)
			acct.cool(rlNow, until, window)
			log.Printf("codex account %s hit rate limit window=%s source=%s cooling_until=%s; rotating (%d/%d)",
				acct.label, window, source, until.UTC().Format(time.RFC3339), attempt+1, n)
			lastRateLimit = &dispatchFailure{status: http.StatusTooManyRequests, body: rlBody, retryAfter: until, window: window, upstreamHeaders: diagnosticUpstreamHeaders(resp.Header)}
			continue
		}
		if resp.StatusCode < http.StatusBadRequest {
			// Upstream served it, so any cooldown this account still carries was
			// a bad prediction: release it rather than bench the pool further.
			acct.clearCooldown()
		}
		return resp, nil
	}

	if lastRateLimit != nil {
		if soonest := p.pool.soonestReset(time.Now()); !soonest.IsZero() {
			lastRateLimit.retryAfter = soonest
		}
		log.Printf("codex all %d accounts rate-limited; next reset %s", n, lastRateLimit.retryAfter.UTC().Format(time.RFC3339))
		return nil, lastRateLimit
	}
	if lastTokenReject != nil {
		return nil, lastTokenReject
	}
	if lastAuthErr != nil {
		return nil, &dispatchFailure{status: http.StatusBadGateway, message: "Codex auth failed: " + lastAuthErr.Error()}
	}
	return nil, &dispatchFailure{status: http.StatusTooManyRequests, message: "all Codex accounts are rate-limited", retryAfter: p.pool.soonestReset(time.Now())}
}

// doWithAuthRecovery sends req, built with access for acct, and recovers once
// from an upstream 401 that rejects the access token. The Codex backend can
// answer token_expired days before the token's JWT exp (the session was
// invalidated server-side), and the exp-based refresh in current would keep
// sending it. On such a 401 the token is force-refreshed (single-flight and
// paced per account, see forceRefresh) and req is replayed once with the new
// token. tokenRejected reports that the returned response is still a token
// 401: the refresh failed, was paused, or the new token was rejected too. Its
// body is buffered; callers that can rotate should bench acct (see
// benchTokenRejected) and try the next account. A 401 whose body names some
// other problem passes through untouched, with tokenRejected false.
func (p *responsesProxy) doWithAuthRecovery(client *http.Client, acct *account, access accessMaterial, req *http.Request) (resp *http.Response, tokenRejected bool, err error) {
	return p.doWithAuthRecoveryLogged(client, acct, access, req, true)
}

func (p *responsesProxy) doWithAuthRecoveryLogged(client *http.Client, acct *account, access accessMaterial, req *http.Request, logRecovery bool) (resp *http.Response, tokenRejected bool, err error) {
	resp, err = client.Do(req)
	if err != nil {
		return nil, false, err
	}
	body, rejected := bufferTokenRejection(resp)
	if !rejected {
		return resp, false, nil
	}
	var summary string
	if logRecovery {
		summary = summarizeUpstreamError(body, resp.StatusCode)
	}
	if req.Body != nil && req.GetBody == nil {
		if logRecovery {
			log.Printf("codex account %s: upstream rejected the access token (%s); request body cannot be replayed, not refreshing", acct.label, summary)
		}
		return resp, true, nil
	}
	ctx := req.Context()
	fresh, err := acct.mgr.forceRefresh(ctx, access.AccessToken)
	if err != nil {
		if !logRecovery {
			return resp, true, nil
		}
		if throttled, ok := errors.AsType[*forcedRefreshThrottledError](err); ok {
			if throttled.firstInWindow {
				log.Printf("codex account %s: upstream rejected the access token (%s); %v (logged once per pause)", acct.label, summary, err)
			}
		} else {
			log.Printf("codex account %s: upstream rejected the access token (%s); forced refresh failed: %v", acct.label, summary, err)
		}
		return resp, true, nil
	}
	retry := req.Clone(ctx)
	if req.GetBody != nil {
		if retry.Body, err = req.GetBody(); err != nil {
			return resp, true, nil
		}
	}
	retry.Header.Set("Authorization", "Bearer "+fresh.AccessToken)
	if fresh.AccountID != "" {
		retry.Header.Set("ChatGPT-Account-Id", fresh.AccountID)
	}
	if logRecovery {
		log.Printf("codex account %s: upstream rejected the access token (%s); retrying once with a refreshed token (refreshed_now=%t expires_at=%s)",
			acct.label, summary, fresh.Refreshed, fresh.ExpiresAt.UTC().Format(time.RFC3339))
	}
	retryResp, err := client.Do(retry)
	if err != nil {
		return nil, false, err
	}
	if retryBody, rejected := bufferTokenRejection(retryResp); rejected {
		if logRecovery {
			log.Printf("codex account %s: upstream rejected the refreshed token too (%s)", acct.label, summarizeUpstreamError(retryBody, retryResp.StatusCode))
		}
		return retryResp, true, nil
	}
	return retryResp, false, nil
}

// bufferTokenRejection reports whether resp is a 401 rejecting the access
// token. For any 401 it replaces the body with a buffered copy (64 KiB cap),
// returned too, so the caller can still relay it.
func bufferTokenRejection(resp *http.Response) ([]byte, bool) {
	if resp.StatusCode != http.StatusUnauthorized {
		return nil, false
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return body, upstreamTokenRejected(body)
}

// upstreamTokenRejected reports whether a 401 body blames the access token
// (expired, invalidated, revoked, unparseable): the only 401 a refresh can fix.
// A bare 401 counts too, since the Codex backend sends one for a bad token.
func upstreamTokenRejected(body []byte) bool {
	if code := strings.ToLower(upstreamErrorCode(body)); code != "" {
		return strings.Contains(code, "token") || code == "invalid_authentication"
	}
	text := strings.ToLower(string(bytes.TrimSpace(body)))
	if text == "" {
		return true
	}
	for _, marker := range []string{"token", "sign in", "signing in", "authenticat"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// benchTokenRejected cools an account whose token upstream still rejects after
// recovery, so the pool rotates past it. A single-account pool is left alone:
// there is nothing to rotate to, and benching would swap the accurate upstream
// 401 for local "rate-limited" failures until the cooldown ends.
func (p *responsesProxy) benchTokenRejected(acct *account, poolSize, attempt int) {
	if poolSize < 2 {
		return
	}
	now := time.Now()
	acct.cool(now, now.Add(authErrorCooldown), "upstream rejected the access token")
	log.Printf("codex account %s: access token still rejected; benched for %s, rotating (%d/%d)", acct.label, authErrorCooldown, attempt+1, poolSize)
}

func (p *responsesProxy) buildUpstreamRequest(ctx context.Context, encoded []byte, info requestInfo, body map[string]any, r *http.Request, access accessMaterial) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.upstreamURL, bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+access.AccessToken)
	req.Header.Set("chatgpt-account-id", access.AccountID)
	p.setClientIdentity(req)
	if routingHint := buildCodexRoutingHint(info.NormalizedModel, stringField(body, "service_tier")); routingHint != "" {
		req.Header.Set(codexRoutingHintHeader, routingHint)
	}
	req.Header.Set("OpenAI-Beta", "responses=experimental")
	req.Header.Set("Content-Type", "application/json")
	if info.Stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	if features := codexBetaFeatures(r, info.CompactionTrigger); features != "" {
		req.Header.Set(codexBetaFeaturesHeader, features)
	}
	setCacheRoutingHeaders(req.Header, r, info.PromptCacheKey)
	if id := requestID(r, body); id != "" {
		req.Header.Set("x-client-request-id", id)
	}
	return req, nil
}

func (p *responsesProxy) writeDispatchFailure(w http.ResponseWriter, logEntry *pendingRequestLog, fail *dispatchFailure) {
	if fail.upstreamHeaders != nil {
		logEntry.markUpstreamStatus(fail.status)
		logEntry.markUpstreamHeaders(fail.upstreamHeaders)
		mirrorUpstreamHeaders(w, fail.upstreamHeaders)
	}
	if !fail.retryAfter.IsZero() {
		wait := time.Until(fail.retryAfter)
		// Never advertise longer than the probe interval: the pool re-checks
		// upstream that often, so a client told to wait out a week-long window
		// would stay parked long after the cooldown turned out to be wrong.
		if fail.status == http.StatusTooManyRequests && wait > probeInterval {
			wait = probeInterval
		}
		if secs := int(wait.Seconds()); secs > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(secs))
		}
	}
	detail := fail.message
	if detail == "" {
		detail = summarizeUpstreamError(fail.body, fail.status)
	}
	logEntry.markError(fail.status, detail)
	if len(bytes.TrimSpace(fail.body)) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(fail.status)
		_, _ = w.Write(normalizeUpstreamErrorBody(fail.body, fail.status))
		return
	}
	writeProxyError(w, fail.status, valueOr(detail, fmt.Sprintf("upstream returned %d", fail.status)))
}

// authorizedClient reports whether the request carries any enabled key (or
// auth is disabled entirely). Comparison is constant-time per configured key —
// these keys are the only secrets gating access to the Codex account, so they
// must not leak byte-by-byte through timing. See keys.go for resolution.
func (p *responsesProxy) authorizedClient(r *http.Request) bool {
	_, ok := p.authenticate(r)
	return ok
}

func decodeRequestBody(r io.Reader, contentEncoding string) (map[string]any, error) {
	var reader io.Reader = io.LimitReader(r, maxRequestBodyBytes+1)
	if encoding := strings.ToLower(strings.TrimSpace(contentEncoding)); encoding != "" && encoding != "identity" {
		if encoding != "zstd" {
			return nil, fmt.Errorf("unsupported content encoding %q", encoding)
		}
		decoder, err := zstd.NewReader(reader,
			zstd.WithDecoderMaxWindow(maxRequestBodyBytes),
			zstd.WithDecoderMaxMemory(maxRequestBodyBytes*2),
		)
		if err != nil {
			return nil, fmt.Errorf("invalid zstd request body: %w", err)
		}
		defer decoder.Close()
		reader = decoder
	}

	decoder := json.NewDecoder(io.LimitReader(reader, maxRequestBodyBytes+1))
	decoder.UseNumber()
	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		return nil, fmt.Errorf("invalid JSON request body: %w", err)
	}
	if body == nil {
		return nil, errors.New("request body must be a JSON object")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, errors.New("invalid JSON request body: multiple JSON values")
		}
		return nil, fmt.Errorf("invalid JSON request body: trailing data: %w", err)
	}
	return body, nil
}

func normalizeResponsesBody(body map[string]any, cfg config, r *http.Request) requestInfo {
	info := requestInfo{}
	if model := stringField(body, "model"); model != "" {
		info.Model = model
		// A trailing "(ultrafast)" on the model name selects the Ultrafast
		// tier for clients such as Factory Droid that cannot set service_tier.
		model, tierSuffix := splitServiceTierSuffix(model)
		if tierSuffix != "" && stringField(body, "service_tier") == "" && stringField(body, "serviceTier") == "" {
			body["service_tier"] = tierSuffix
		}
		normalized, effort := normalizeFactoryModel(model)
		body["model"] = normalized
		info.NormalizedModel = normalized
		info.ReasoningEffort = effort
		if effort != "" {
			// An explicit "(persistent)" suffix outranks the effort a client
			// sends from its own thinking setting.
			if effort == persistentEffort {
				if reasoning, ok := body["reasoning"].(map[string]any); ok {
					reasoning["effort"] = persistentEffort
				}
			}
			ensureReasoningEffort(body, effort)
		}
	}
	if info.ReasoningEffort == "" {
		info.ReasoningEffort = reasoningEffortFromBody(body)
	}
	resolvePersistentEffort(body, &info)
	if retention := valueOr(stringField(body, "prompt_cache_retention"), stringField(body, "promptCacheRetention")); retention != "" {
		info.PromptCacheRetentionSet = true
		info.PromptCacheRetention = retention
	}
	info.ServiceTier = normalizeServiceTier(body, info.NormalizedModel)
	if _, ok := body["store"]; !ok {
		body["store"] = false
	}
	// Capture the conversation-stable key candidate before removeUnsupportedParams
	// strips the session/conversation id fields (the backend 400s on them).
	stableKey := stablePromptCacheKey(r, body)
	if info.Persistent {
		info.PersistentSession = valueOr(clientSessionID(r), stableKey)
	}
	removeUnsupportedParams(body, info.NormalizedModel)
	normalizeInput(body)
	info.CompactionTrigger = hasCompactionTrigger(body)
	// Only supply a placeholder when the request carries no prompt at all. A
	// client that puts its system prompt in the input (OpenClaw sends a
	// developer-role item, and system-role items are demoted into one above)
	// has already said who the model is; injecting the default on top of that
	// puts "You are a helpful coding assistant." in the highest-priority slot,
	// outranking the caller's own persona.
	if stringField(body, "instructions") == "" && !hasSystemOrDeveloperMessage(body) {
		body["instructions"] = defaultInstructions
	}
	if _, ok := body["include"]; !ok {
		body["include"] = []string{"reasoning.encrypted_content"}
	}
	if _, ok := body["text"]; !ok {
		body["text"] = map[string]any{"verbosity": "low"}
	}
	if _, ok := body["tools"]; ok {
		if _, hasToolChoice := body["tool_choice"]; !hasToolChoice {
			body["tool_choice"] = "auto"
		}
		if _, hasParallel := body["parallel_tool_calls"]; !hasParallel {
			body["parallel_tool_calls"] = true
		}
	}
	if current := stringField(body, "prompt_cache_key"); current != "" {
		info.PromptCacheKeySet = true
		info.PromptCacheKey = current
	}
	if stream, ok := body["stream"].(bool); ok {
		info.Stream = stream
	}
	// Precedence: an explicit client key, then a conversation-stable id derived
	// from the request, then the configured constant. The derived id must outrank
	// the constant: prompt_cache_key drives the backend's cache routing affinity,
	// so a single value shared by every client and every conversation puts all of
	// them in one bucket where unrelated 100k transcripts evict each other, and
	// only the common system+tools prefix stays hot. The constant is the
	// last-resort slot for clients that expose no session identity at all. A
	// per-request id is never a candidate — see stablePromptCacheKey. The ChatGPT
	// Codex endpoint does not accept the public API's cache-retention options.
	if !info.PromptCacheKeySet {
		key := stableKey
		if key == "" {
			key = strings.TrimSpace(cfg.promptCacheKey)
		}
		if key != "" {
			body["prompt_cache_key"] = key
			info.PromptCacheKeySet = true
			info.PromptCacheKey = key
		}
	}
	return info
}

func normalizeFactoryModel(raw string) (string, string) {
	model := strings.TrimSpace(raw)
	model = strings.TrimPrefix(model, "openai-codex/")
	if strings.HasPrefix(strings.ToLower(model), "custom:") {
		model = strings.TrimSpace(model[len("custom:"):])
	}
	effort := ""
	if open := strings.LastIndex(model, "("); open >= 0 && strings.HasSuffix(model, ")") {
		candidate := strings.ToLower(strings.TrimSpace(model[open+1 : len(model)-1]))
		if normalized := normalizeReasoningEffort(candidate); normalized != "" || candidate == "off" || candidate == "none" {
			effort = normalized
			model = strings.TrimSpace(model[:open])
		}
	}
	lower := strings.ToLower(model)
	for _, suffix := range []string{"-non-reasoning", "-ultra", "-xhigh", "-high", "-medium", "-low", "-max"} {
		if strings.HasSuffix(lower, suffix) {
			if suffix != "-non-reasoning" {
				effort = normalizeReasoningEffort(strings.TrimPrefix(suffix, "-"))
			}
			model = strings.TrimSpace(model[:len(model)-len(suffix)])
			break
		}
	}
	if strings.HasPrefix(model, "GPT-") {
		model = "gpt-" + strings.TrimPrefix(model, "GPT-")
	}
	return model, effort
}

// setClientIdentity sets the originator and User-Agent headers on upstream
// requests. Some models (e.g. gpt-5.6-luna) are allowlisted by originator and
// 404 for anything but the official CLI's identity.
func (p *responsesProxy) setClientIdentity(req *http.Request) {
	originator := strings.TrimSpace(p.cfg.upstreamOriginator)
	if originator == "" {
		originator = "codex-auth-broker"
	}
	req.Header.Set("originator", originator)
	if originator == "codex-auth-broker" {
		req.Header.Set("User-Agent", "codex-auth-broker/"+valueOr(version, "dev"))
	} else {
		req.Header.Set("User-Agent", originator+"/"+p.cfg.modelsClientVersion)
	}
}

// buildCodexRoutingHint mirrors the official Codex client's connection-routing
// header for ChatGPT-authenticated requests. Components reject whitespace,
// delimiters, controls, and non-ASCII bytes so a client-supplied model cannot
// add a second routing parameter or inject another header.
func buildCodexRoutingHint(model, serviceTier string) string {
	model = strings.TrimSpace(model)
	serviceTier = strings.TrimSpace(serviceTier)
	if !validCodexRoutingHintComponent(model) || (serviceTier != "" && !validCodexRoutingHintComponent(serviceTier)) {
		return ""
	}
	hint := "model=" + model
	if serviceTier != "" {
		hint += ";tier=" + serviceTier
	}
	return hint
}

func validCodexRoutingHintComponent(value string) bool {
	if value == "" || len(value) > 256 {
		return false
	}
	for index := 0; index < len(value); index++ {
		char := value[index]
		if char <= ' ' || char >= 0x7f || char == ';' || char == '=' {
			return false
		}
	}
	return true
}

// normalizeCodexRoutingHint validates a connection-level hint supplied by a
// WebSocket client and applies the same model/tier aliases as response.create.
// The WebSocket handshake occurs before the broker can read response.create,
// so forwarding a validated client hint is the only way to preserve the
// official Codex connection-routing signal without changing the protocol.
func normalizeCodexRoutingHint(value string) string {
	parts := strings.Split(strings.TrimSpace(value), ";")
	if len(parts) == 0 || len(parts) > 2 {
		return ""
	}
	model := ""
	serviceTier := ""
	for _, part := range parts {
		key, component, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return ""
		}
		switch key {
		case "model":
			if model != "" {
				return ""
			}
			component, suffixTier := splitServiceTierSuffix(component)
			model, _ = normalizeFactoryModel(component)
			if suffixTier != "" && serviceTier == "" {
				serviceTier = suffixTier
			}
		case "tier":
			if serviceTier != "" {
				return ""
			}
			switch strings.ToLower(strings.TrimSpace(component)) {
			case "fast", "priority":
				serviceTier = "priority"
			case "ultrafast", "ultra-fast", "ultra_fast":
				serviceTier = "ultrafast"
			case "flex":
				serviceTier = "flex"
			case "auto", "default":
				// Official Codex omits explicit standard/default tiers on the
				// wire, leaving only the model routing hint.
				serviceTier = ""
			default:
				return ""
			}
		default:
			return ""
		}
	}
	if serviceTier == "ultrafast" && !supportsUltrafast(model) {
		serviceTier = ""
	}
	return buildCodexRoutingHint(model, serviceTier)
}

func normalizeReasoningEffort(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "minimal":
		return "low"
	case "low", "medium", "high", "xhigh", "max":
		return strings.ToLower(strings.TrimSpace(value))
	case "ultra":
		// The Codex catalog advertises "ultra" on newer reasoning models, but the
		// responses endpoint rejects it on the wire — it is a client-side
		// delegation mode layered on top of "max".
		return "max"
	case persistentEffort:
		// Resolved per model by resolvePersistentEffort.
		return persistentEffort
	default:
		return ""
	}
}

func ensureReasoningEffort(body map[string]any, effort string) {
	reasoning, _ := body["reasoning"].(map[string]any)
	if reasoning == nil {
		reasoning = map[string]any{}
		body["reasoning"] = reasoning
	}
	if stringField(reasoning, "effort") == "" {
		reasoning["effort"] = effort
	}
	if stringField(reasoning, "summary") == "" {
		reasoning["summary"] = "auto"
	}
}

func reasoningEffortFromBody(body map[string]any) string {
	reasoning, _ := body["reasoning"].(map[string]any)
	if reasoning == nil {
		return ""
	}
	effort := stringField(reasoning, "effort")
	if normalized := normalizeReasoningEffort(effort); normalized != "" {
		return normalized
	}
	return strings.TrimSpace(effort)
}

// extractServiceTier reads the service_tier the Codex upstream reports it
// actually applied, echoed back on the final response object. An empty string
// means upstream did not report one.
func extractServiceTier(response map[string]any) string {
	if response == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(stringField(response, "service_tier")))
}

// recordAppliedServiceTier logs the requested vs. applied service tier so you
// can confirm the broker forwarded it AND whether upstream honored it (e.g.
// "ultrafast" silently downgraded to "default"), and stores it on the request
// log entry for the dashboard.
func recordAppliedServiceTier(logEntry *pendingRequestLog, requested, applied string) {
	logEntry.markAppliedServiceTier(applied)
	if requested == "" && applied == "" {
		return
	}
	honored := applied != "" && applied == requested
	log.Printf("service_tier requested=%s applied=%s honored=%t",
		valueOr(requested, "none"), truncateLogField(valueOr(applied, "none"), 64), honored)
}

// ultrafastModels lists the models whose Codex backend serves the Ultrafast
// tier (Pro 500 plan). Today GPT-6 Astra and GPT-6.1 Sol do; GPT-6.2 Astra and
// Sol are expected to carry it. GPT-6.3 Astra offers Fast but not Ultrafast.
// Extend this when another model gains the tier.
var ultrafastModels = []string{"gpt-6-astra", "gpt-6.1-sol", "gpt-6.2-astra", "gpt-6.2-sol"}

func supportsUltrafast(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	for _, supported := range ultrafastModels {
		if model == supported || strings.HasPrefix(model, supported+"-") {
			return true
		}
	}
	return false
}

// splitServiceTierSuffix strips a trailing "(ultrafast)" from a model name and
// returns the tier it selects.
func splitServiceTierSuffix(model string) (string, string) {
	trimmed := strings.TrimSpace(model)
	lower := strings.ToLower(trimmed)
	for _, alias := range []string{"ultrafast", "ultra-fast", "ultra_fast"} {
		if suffix := "(" + alias + ")"; strings.HasSuffix(lower, suffix) {
			return strings.TrimSpace(trimmed[:len(trimmed)-len(suffix)]), "ultrafast"
		}
	}
	return model, ""
}

func normalizeServiceTier(body map[string]any, model string) string {
	raw := stringField(body, "service_tier")
	if raw == "" {
		raw = stringField(body, "serviceTier")
	}
	normalized := strings.ToLower(strings.TrimSpace(raw))
	switch normalized {
	case "ultra-fast", "ultra_fast":
		normalized = "ultrafast"
	}
	switch normalized {
	case "fast":
		normalized = "priority"
		body["service_tier"] = normalized
	case "ultrafast":
		if !supportsUltrafast(model) {
			// Only some models on the Pro 500 plan serve Ultrafast; elsewhere
			// the backend rejects or silently downgrades it. Send the request
			// at the standard tier instead of failing it.
			log.Printf("service_tier ultrafast is not supported for model=%s; sending at the standard tier", truncateLogField(valueOr(model, "unknown"), 256))
			normalized = ""
			delete(body, "service_tier")
			break
		}
		body["service_tier"] = normalized
	case "priority", "flex":
		// Account-specific catalog filtering happens at dispatch, after selecting
		// the account. Flex is an API option even when absent from the catalog.
		body["service_tier"] = normalized
	case "auto", "default":
		// The public API accepts these values, but the ChatGPT Codex backend
		// rejects explicit "auto" and official Codex omits its "default"
		// sentinel. Preserve the requested intent in requestInfo while matching
		// the official client on the wire.
		delete(body, "service_tier")
	default:
		normalized = ""
		delete(body, "service_tier")
	}
	delete(body, "serviceTier")
	return normalized
}

func normalizeInput(body map[string]any) {
	switch input := body["input"].(type) {
	case string:
		if input == "" {
			body["input"] = []any{}
			return
		}
		body["input"] = []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "input_text", "text": input},
				},
			},
		}
	case []any:
		demoteSystemRoles(input)
	}
}

// hasSystemOrDeveloperMessage reports whether the input already carries a
// prompt-bearing item, i.e. whether the caller has stated the model's role.
func hasSystemOrDeveloperMessage(body map[string]any) bool {
	items, ok := body["input"].([]any)
	if !ok {
		return false
	}
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch stringField(item, "role") {
		case "system", "developer":
			return true
		}
	}
	return false
}

// demoteSystemRoles rewrites system-role input items to developer. The public
// Responses API accepts either, but the ChatGPT Codex backend rejects the
// former outright ({"detail":"System messages are not allowed"}), so a client
// that sends its prompt the ordinary way fails every request. Developer is the
// backend's equivalent slot and preserves the item's position in the prefix.
func demoteSystemRoles(items []any) {
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if stringField(item, "role") == "system" {
			item["role"] = "developer"
		}
	}
}

// hasCompactionTrigger reports whether the input carries a compaction_trigger
// item, which is how a client asks Codex to fold the conversation into an
// encrypted checkpoint instead of answering the turn.
func hasCompactionTrigger(body map[string]any) bool {
	items, ok := body["input"].([]any)
	if !ok {
		return false
	}
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if stringField(item, "type") == "compaction_trigger" {
			return true
		}
	}
	return false
}

// codexBetaFeatures forwards the client's requested beta features, adding the
// remote-compaction gate when the body needs it but the client omitted it.
func codexBetaFeatures(r *http.Request, compaction bool) string {
	value := ""
	if r != nil {
		value = strings.Join(r.Header.Values(codexBetaFeaturesHeader), ", ")
	}
	if compaction {
		value = mergeHeaderToken(value, remoteCompactionFeature)
	}
	return strings.TrimSpace(value)
}

func removeUnsupportedParams(body map[string]any, model string) {
	delete(body, "max_tokens")
	delete(body, "max_output_tokens")
	delete(body, "max_completion_tokens")
	delete(body, "maxTokens")
	delete(body, "maxOutputTokens")
	delete(body, "maxCompletionTokens")
	delete(body, "prompt_cache_retention")
	delete(body, "promptCacheRetention")
	if !isGPT6Model(model) {
		delete(body, "prompt_cache_options")
	} else if _, exists := body["prompt_cache_options"]; !exists {
		if options, ok := body["promptCacheOptions"]; ok {
			body["prompt_cache_options"] = options
		}
	}
	delete(body, "promptCacheOptions")
	// session/conversation ids are captured for prompt_cache_key derivation, but
	// the Codex backend 400s on them ("Unsupported parameter: conversation_id").
	delete(body, "session_id")
	delete(body, "sessionId")
	delete(body, "conversation_id")
	delete(body, "conversationId")
	delete(body, "stream_options")
	delete(body, "streamOptions")
	delete(body, "user")
	delete(body, "safety_identifier")
	delete(body, "safetyIdentifier")
	delete(body, "logprobs")
	delete(body, "top_logprobs")
	delete(body, "topLogprobs")
}

func requestShape(body map[string]any) string {
	shape := map[string]any{"field_count": len(body)}
	for _, key := range []string{"model", "stream", "store", "tool_choice", "parallel_tool_calls", "truncation", "prompt_cache_key", "prompt_cache_retention", "service_tier", "reasoning", "text", "include", "tools", "input"} {
		if _, ok := body[key]; ok {
			shape["has_"+key] = true
		}
	}
	if include, ok := body["include"].([]any); ok {
		shape["include_len"] = len(include)
	}
	if tools, ok := body["tools"].([]any); ok {
		shape["tools_len"] = len(tools)
	}
	if input, ok := body["input"].([]any); ok {
		shape["input_len"] = len(input)
	}
	encoded, err := json.Marshal(shape)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

func requestID(r *http.Request, body map[string]any) string {
	for _, key := range []string{"x-client-request-id", "x-request-id", "session_id"} {
		if value := strings.TrimSpace(r.Header.Get(key)); value != "" {
			return value
		}
	}
	for _, key := range []string{"session_id", "sessionId", "conversation_id", "conversationId", "prompt_cache_key"} {
		if value := stringField(body, key); value != "" {
			return value
		}
	}
	return ""
}

// stablePromptCacheKey derives a prompt_cache_key that stays constant across all
// turns of a conversation, so the backend's prompt cache is actually reused.
// Only conversation/session identifiers qualify. Per-request ids (e.g.
// x-request-id / x-client-request-id) are deliberately NOT used: they rotate
// on every call, so injecting one would stamp a fresh cache key per request —
// scoping the backend cache to a single call and giving zero reuse, which is
// strictly worse than injecting nothing. When no stable id is available we
// return "" and let the backend's automatic prefix cache work unscoped.
func stablePromptCacheKey(r *http.Request, body map[string]any) string {
	for _, key := range []string{"session_id", "sessionId", "conversation_id", "conversationId", "prompt_cache_key"} {
		if value := stringField(body, key); value != "" {
			return value
		}
	}
	return clientSessionID(r)
}

// clientSessionID returns the session id a client sent as a header. Codex
// sends "session-id"; older clients send "session_id".
func clientSessionID(r *http.Request) string {
	for _, key := range []string{"session-id", "session_id"} {
		if value := strings.TrimSpace(r.Header.Get(key)); value != "" {
			return value
		}
	}
	return ""
}

// setCacheRoutingHeaders sets the headers the ChatGPT Codex backend uses to
// route a request to its prompt cache. The backend keys cache affinity on the
// session-id header, not on the body's prompt_cache_key: a request with a
// stable prompt_cache_key and no session-id never hits the cache, and a
// session-id that changes per request misses every time. For logged-in Codex
// accounts the backend keeps that cache indefinitely, so a stable session-id
// lets a conversation resumed hours later still hit it.
//
// The client's own session id wins, as in Codex, where sub-agents send their
// real session id while sharing the parent's prompt_cache_key. Otherwise the
// prompt_cache_key stands in, which is what Codex sends for root threads.
// thread-id and x-codex-turn-state pass through for sticky routing.
func setCacheRoutingHeaders(dst http.Header, r *http.Request, promptCacheKey string) {
	if id := valueOr(clientSessionID(r), strings.TrimSpace(promptCacheKey)); id != "" {
		dst.Set("session-id", id)
	}
	for _, key := range []string{"thread-id", "x-codex-turn-state"} {
		if value := strings.TrimSpace(r.Header.Get(key)); value != "" {
			dst.Set(key, value)
		}
	}
}

type indexedItem struct {
	index int
	item  any
}

func aggregateResponsesSSE(r io.Reader) (map[string]any, error) {
	var final map[string]any
	var items []indexedItem
	var retainedBytes int
	err := readSSE(r, maxRequestBodyBytes, func(data []byte) error {
		data = bytes.TrimSpace(data)
		if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
			return nil
		}
		var event map[string]any
		if json.Unmarshal(data, &event) != nil {
			return errors.New("malformed upstream SSE event")
		}
		switch event["type"] {
		case "response.output_item.done":
			retainedBytes += len(data)
			if retainedBytes > maxRequestBodyBytes {
				return errors.New("upstream response output exceeds size limit")
			}
			if item, ok := event["item"].(map[string]any); ok {
				index := 0
				if value, ok := numericField(event, "output_index"); ok {
					index = int(value)
				}
				items = append(items, indexedItem{index: index, item: item})
			}
		case "response.completed", "response.done", "response.incomplete", "response.failed":
			if response, ok := event["response"].(map[string]any); ok {
				final = response
				return errSSEComplete
			}
			return errors.New("upstream terminal event missing response")
		case "error":
			return errors.New("upstream stream failed")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if final == nil {
		return nil, errors.New("upstream stream did not include a final response")
	}
	// Nonempty final output is authoritative. Done items are a fallback for
	// backends that omit output or send an empty terminal output array.
	output, _ := final["output"].([]any)
	if len(output) == 0 && len(items) > 0 {
		sort.SliceStable(items, func(i, j int) bool { return items[i].index < items[j].index })
		output = make([]any, 0, len(items))
		for _, item := range items {
			output = append(output, item.item)
		}
		final["output"] = output
	}
	return final, nil
}

type tokenUsage struct {
	InputTokens      *int64
	OutputTokens     *int64
	CachedTokens     *int64
	CacheWriteTokens *int64
	ReasoningTokens  *int64
	TotalTokens      *int64
}

func logUsage(response map[string]any) tokenUsage {
	usage := extractTokenUsage(response)
	log.Printf("response usage input_tokens=%s cached_tokens=%s cache_write_tokens=%s total_tokens=%s",
		logTokenValue(usage.InputTokens), logTokenValue(usage.CachedTokens),
		logTokenValue(usage.CacheWriteTokens), logTokenValue(usage.TotalTokens))
	return usage
}

func extractTokenUsage(response map[string]any) tokenUsage {
	usage, _ := response["usage"].(map[string]any)
	if usage == nil {
		return tokenUsage{}
	}
	summary := tokenUsage{
		InputTokens:  firstNumericIntField(usage, "input_tokens", "prompt_tokens"),
		OutputTokens: firstNumericIntField(usage, "output_tokens", "completion_tokens"),
		TotalTokens:  firstNumericIntField(usage, "total_tokens"),
	}
	details, _ := usage["input_tokens_details"].(map[string]any)
	if details == nil {
		details, _ = usage["prompt_tokens_details"].(map[string]any)
	}
	if details != nil {
		summary.CachedTokens = firstNumericIntField(details, "cached_tokens")
		summary.CacheWriteTokens = firstNumericIntField(details, "cache_write_tokens")
	}
	outputDetails, _ := usage["output_tokens_details"].(map[string]any)
	if outputDetails == nil {
		outputDetails, _ = usage["completion_tokens_details"].(map[string]any)
	}
	if outputDetails != nil {
		summary.ReasoningTokens = firstNumericIntField(outputDetails, "reasoning_tokens")
	}
	return summary
}

func firstNumericIntField(m map[string]any, keys ...string) *int64 {
	for _, key := range keys {
		value, ok := numericField(m, key)
		if !ok {
			continue
		}
		rounded := int64(value)
		return &rounded
	}
	return nil
}

func logTokenValue(value *int64) string {
	if value == nil {
		return "unknown"
	}
	return fmt.Sprintf("%d", *value)
}

// normalizeUpstreamErrorBody rewraps an upstream error into the OpenAI error
// envelope when it does not already use one.
//
// The Codex backend reports failures as {"detail":"..."} — faithful to relay,
// but no OpenAI-compatible client reads that shape. They look for
// error.message, find nothing, and surface the failure as a bare status with no
// reason: OpenClaw logged "400 status code (no body)" for a plain
// {"detail":"System messages are not allowed"}, misclassified it as context
// overflow, and spent three retries and a failed auto-compaction on it. Bodies
// that already carry an "error" object are passed through untouched.
func normalizeUpstreamErrorBody(body []byte, status int) []byte {
	redacted := redactTokenLikeText(string(body))
	var parsed map[string]any
	if err := json.Unmarshal([]byte(redacted), &parsed); err != nil {
		return []byte(redacted)
	}
	if _, ok := parsed["error"]; ok {
		return []byte(redacted)
	}
	message := stringField(parsed, "detail")
	if message == "" {
		message = stringField(parsed, "message")
	}
	if message == "" {
		message = fmt.Sprintf("upstream returned %d", status)
	}
	envelope := map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    "upstream_error",
			"code":    status,
		},
	}
	// Keep the original fields alongside the envelope so nothing is lost for
	// clients (or humans) that were reading the upstream shape directly.
	for key, value := range parsed {
		if key == "error" {
			continue
		}
		envelope[key] = value
	}
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return []byte(redacted)
	}
	return encoded
}

func summarizeUpstreamError(body []byte, status int) string {
	summary := fmt.Sprintf("upstream returned %d", status)
	if len(bytes.TrimSpace(body)) == 0 {
		return summary + " with an empty body"
	}
	var parsed map[string]any
	if json.Unmarshal(body, &parsed) != nil {
		return summary
	}
	errorBody, _ := parsed["error"].(map[string]any)
	if errorBody == nil {
		errorBody = parsed
	}
	if attributes := safeErrorAttributes(errorBody); attributes != "" {
		summary += " (" + attributes + ")"
	}
	return summary
}

func safeErrorAttributes(errorBody map[string]any) string {
	var attributes []string
	for _, key := range []string{"type", "code"} {
		if value := safeErrorAttribute(errorBody[key]); value != "" {
			attributes = append(attributes, key+"="+value)
		}
	}
	return strings.Join(attributes, " ")
}

func safeErrorAttribute(value any) string {
	text := strings.TrimSpace(fmt.Sprint(value))
	if text == "" || len(text) > 64 {
		return ""
	}
	for _, r := range text {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return ""
		}
	}
	return text
}

type sseUsageTracker struct {
	framer      *sseFramer
	usage       tokenUsage
	serviceTier string
	terminal    bool
	err         error
}

func (t *sseUsageTracker) feed(chunk []byte) {
	if t.err != nil || t.terminal {
		return
	}
	if t.framer == nil {
		t.framer = &sseFramer{limit: maxRequestBodyBytes, consume: t.consume}
	}
	t.err = t.framer.feed(chunk)
}

func (t *sseUsageTracker) finish() tokenUsage {
	if t.framer != nil && t.err == nil && !t.terminal {
		t.err = t.framer.finish()
	}
	return t.usage
}

func (t *sseUsageTracker) consume(data []byte) error {
	if t.terminal {
		return nil
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return nil
	}
	var event map[string]any
	if json.Unmarshal(data, &event) != nil {
		return errors.New("malformed upstream SSE event")
	}
	if response, ok := event["response"].(map[string]any); ok {
		if usage := extractTokenUsage(response); usage.hasAny() {
			t.usage = usage
		}
		if tier := extractServiceTier(response); tier != "" {
			t.serviceTier = tier
		}
	}
	switch stringField(event, "type") {
	case "response.completed", "response.done":
		t.terminal = true
	case "response.incomplete":
		t.terminal = true
		return errors.New("upstream response incomplete")
	case "response.failed", "error":
		t.terminal = true
		return errors.New("upstream stream failed")
	}
	return nil
}

func (u tokenUsage) hasAny() bool {
	return u.InputTokens != nil || u.OutputTokens != nil || u.CachedTokens != nil ||
		u.CacheWriteTokens != nil || u.ReasoningTokens != nil || u.TotalTokens != nil
}

func copyStreamingResponse(w http.ResponseWriter, r io.Reader) (tokenUsage, string, error) {
	buf := make([]byte, 32*1024)
	flusher, _ := w.(http.Flusher)
	tracker := &sseUsageTracker{}
	finish := func(err error) (tokenUsage, string, error) {
		usage := tracker.finish()
		if tracker.err != nil {
			err = tracker.err
		}
		if err == nil && !tracker.terminal {
			err = errors.New("upstream stream ended without a terminal response event")
		}
		return usage, tracker.serviceTier, err
	}
	for {
		n, readErr := r.Read(buf)
		if n > 0 {
			tracker.feed(buf[:n])
			if _, err := w.Write(buf[:n]); err != nil {
				return finish(errors.New("client stream write failed"))
			}
			if flusher != nil {
				flusher.Flush()
			}
			if tracker.err != nil {
				return finish(tracker.err)
			}
			if tracker.terminal {
				return finish(nil)
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				return finish(errors.New("upstream stream read failed"))
			}
			return finish(nil)
		}
	}
}

// diagnosticHeaderNames is a finite allowlist. Unknown headers can contain
// credentials, session state, or request/response text, so a denylist cannot
// enforce metadata-only history. true denotes a numeric metric; false denotes
// an opaque identifier. The finite set also bounds each retained header map.
var diagnosticHeaderNames = map[string]bool{
	"x-request-id": false, "request-id": false, "openai-request-id": false,
	"cf-ray": false, "openai-model": false,
	"openai-processing-ms": true, "x-envoy-upstream-service-time": true,
	"x-codex-primary-used-percent":                 true,
	"x-codex-primary-window-minutes":               true,
	"x-codex-primary-reset-after-seconds":          true,
	"x-codex-secondary-used-percent":               true,
	"x-codex-secondary-window-minutes":             true,
	"x-codex-secondary-reset-after-seconds":        true,
	"x-codex-primary-over-secondary-limit-percent": true,
	"x-codex-reset-after-seconds":                  true,
	"x-ratelimit-limit-requests":                   true, "x-ratelimit-remaining-requests": true,
	"x-ratelimit-limit-tokens": true, "x-ratelimit-remaining-tokens": true,
}

// diagnosticUpstreamHeaders retains bounded routing metadata. Header hints do
// not prove which model served a request. Values are redacted before truncation
// so shortening a credential cannot hide it from the redactor.
func diagnosticUpstreamHeaders(header http.Header) map[string]string {
	var out map[string]string
	for key, values := range header {
		lower := strings.ToLower(key)
		numeric, allowed := diagnosticHeaderNames[lower]
		if !allowed || len(values) != 1 || len(values[0]) > 4096 {
			continue
		}
		// Connection can nominate additional hop-by-hop fields, including an
		// otherwise allowed diagnostic name. Header maps need not be canonical.
		hopByHop := false
		for name, connections := range header {
			if strings.EqualFold(name, "connection") {
				for _, connection := range connections {
					for _, field := range strings.Split(connection, ",") {
						if strings.EqualFold(strings.TrimSpace(field), lower) {
							hopByHop = true
						}
					}
				}
			}
		}
		if hopByHop {
			continue
		}
		value := strings.TrimSpace(values[0])
		if value == "" {
			continue
		}
		value = redactDiagnosticHeaderValue(value, numeric)
		if len(value) > 256 {
			end := 256
			for !utf8.RuneStart(value[end]) {
				end--
			}
			value = value[:end]
		}
		if out == nil {
			out = make(map[string]string)
		}
		// Reject case-variant duplicates instead of depending on map order.
		if _, exists := out[lower]; exists {
			out[lower] = "[redacted]"
		} else {
			out[lower] = value
		}
	}
	return out
}

func redactDiagnosticHeaderValue(value string, numeric bool) string {
	if value == "[redacted]" || value == "[redacted-token]" || value == "[redacted-jwt]" {
		return value // Keep persistence sanitization idempotent.
	}
	lower := strings.ToLower(value)
	if !utf8.ValidString(value) || strings.Contains(lower, "bearer") || strings.Contains(lower, "sk-") || strings.Contains(lower, "eyj") {
		return "[redacted]"
	}
	if redacted := redactTokenLikeText(value); redacted != value {
		return "[redacted]"
	}
	if numeric {
		// Numeric headers cannot carry free-form text or opaque credentials.
		if strings.IndexFunc(value, func(r rune) bool { return (r < '0' || r > '9') && r != '.' }) != -1 {
			return "[redacted]"
		}
		if _, err := strconv.ParseFloat(value, 64); err != nil {
			return "[redacted]"
		}
	} else if strings.IndexFunc(value, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !strings.ContainsRune("-_.:", r)
	}) != -1 {
		// IDs and model names have no free-form payload, URL, or JSON syntax.
		return "[redacted]"
	}
	return value
}

func captureUpstreamHeaders(w http.ResponseWriter, entry *pendingRequestLog, header http.Header) {
	headers := diagnosticUpstreamHeaders(header)
	entry.markUpstreamHeaders(headers)
	mirrorUpstreamHeaders(w, headers)
}

func mirrorUpstreamHeaders(w http.ResponseWriter, headers map[string]string) {
	for name, value := range headers {
		key := "X-Upstream-" + name
		if _, exists := w.Header()[http.CanonicalHeaderKey(key)]; !exists {
			w.Header().Set(key, value)
		}
	}
}

func copyResponseHeaders(w http.ResponseWriter, header http.Header, stream bool) {
	for _, key := range []string{"Content-Type", "Cache-Control"} {
		if value := header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
	if w.Header().Get("Content-Type") == "" {
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
	}
}

func writeProxyError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": redactTokenLikeText(message),
			"type":    "codex_auth_broker_error",
		},
	})
}

func copyMap(input map[string]any) map[string]any {
	out := make(map[string]any, len(input))
	for key, value := range input {
		out[key] = value
	}
	return out
}
