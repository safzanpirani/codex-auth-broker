package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const responsesWebSocketBeta = "responses_websockets=2026-02-06"

var responsesWebSocketResponseHeaders = []string{
	"x-codex-turn-state",
	"x-models-etag",
	"x-reasoning-included",
	"openai-model",
}

// handleResponsesWebSocket terminates the client WebSocket and opens a second,
// authenticated WebSocket to the Codex backend. Terminating both sides lets the
// broker normalize response.create events without ever exposing the Codex OAuth
// token to the client.
func (p *responsesProxy) handleResponsesWebSocket(w http.ResponseWriter, r *http.Request) {
	if !p.authorizedClient(r) {
		writeProxyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !isWebSocketUpgrade(r) {
		writeProxyError(w, http.StatusUpgradeRequired, "use a WebSocket Upgrade request or POST /v1/responses")
		return
	}
	// A WebSocket session holds an upstream Codex connection for its whole
	// lifetime, so it occupies one concurrency slot from handshake to close.
	release, limitFail := p.acquireUpstreamSlot(r.Context())
	if limitFail != nil {
		p.writeDispatchFailure(w, nil, limitFail)
		return
	}
	defer release()

	upstream, response, acct, err := p.dialResponsesWebSocket(r.Context(), r)
	if err != nil {
		status := http.StatusBadGateway
		if response != nil && response.StatusCode >= 400 {
			status = response.StatusCode
		}
		if errors.Is(err, errAllCoolingDown) || status == http.StatusTooManyRequests {
			p.writeDispatchFailure(w, nil, &dispatchFailure{
				status:     http.StatusTooManyRequests,
				message:    "all Codex accounts are cooling down",
				retryAfter: p.pool.soonestReset(time.Now()),
			})
			return
		}
		writeProxyError(w, status, "upstream WebSocket handshake failed")
		return
	}
	defer upstream.CloseNow()
	ctx, cancel := webSocketSessionContext(r)
	defer cancel()

	for _, key := range responsesWebSocketResponseHeaders {
		if value := response.Header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
	downstream, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionContextTakeover,
	})
	if err != nil {
		return
	}
	defer downstream.CloseNow()
	downstream.SetReadLimit(maxRequestBodyBytes)
	upstream.SetReadLimit(maxRequestBodyBytes)

	log.Printf("responses websocket connected account=%s", acct.label)
	stopping, _ := ctx.Value(serverDrainKey{}).(<-chan struct{})
	socket := p.activity.openSocket(stopping)
	defer socket.disconnect()
	tracker := &webSocketTurnTracker{proxy: p, request: r.WithContext(ctx), account: acct, socket: socket}
	errorsCh := make(chan error, 2)
	go func() {
		errorsCh <- p.copyWebSocketClientToUpstream(ctx, downstream, upstream, tracker)
	}()
	go func() {
		errorsCh <- copyWebSocketUpstreamToClient(ctx, upstream, downstream, tracker)
	}()

	select {
	case err = <-errorsCh:
	case <-stopping:
		select {
		case err = <-errorsCh:
		case <-ctx.Done():
			err = <-errorsCh
		case <-socket.drain():
			// Write the restart frame before canceling the read pump. Canceling
			// first would tear down the transport without a WebSocket close code.
			_ = downstream.Close(websocket.StatusServiceRestart, "broker restarting")
			err = <-errorsCh
		}
	}
	forced := ctx.Err() != nil
	cancel()
	if forced {
		_ = upstream.CloseNow()
		_ = downstream.CloseNow()
	} else {
		closeWebSocketPeer(upstream, err)
		closeWebSocketPeer(downstream, err)
	}
	<-errorsCh // Both pumps must finish before the final log and slot release.
	tracker.finishOpen(err)
	log.Printf("responses websocket disconnected account=%s status=%d", acct.label, websocket.CloseStatus(err))
}

func (p *responsesProxy) dialResponsesWebSocket(ctx context.Context, r *http.Request) (*websocket.Conn, *http.Response, *account, error) {
	n := p.pool.size()
	if n == 0 {
		return nil, nil, nil, errors.New("no Codex accounts configured")
	}
	var lastResponse *http.Response
	var lastErr error
	for attempt := 0; attempt < n; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		acct, err := p.pool.pick(time.Now())
		if err != nil {
			if lastErr == nil {
				lastErr = err
			}
			break
		}
		access, err := acct.mgr.current(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, nil, ctx.Err()
			}
			acct.cool(time.Now(), time.Now().Add(authErrorCooldown), "auth error: "+err.Error())
			lastErr = err
			continue
		}
		headers := p.responsesWebSocketHeaders(r, access)
		if hint := headers.Get(codexRoutingHintHeader); strings.HasSuffix(hint, ";tier=priority") {
			model := strings.TrimPrefix(strings.TrimSuffix(hint, ";tier=priority"), "model=")
			if !p.accountSupportsTier(ctx, acct, model, "priority") {
				headers.Set(codexRoutingHintHeader, buildCodexRoutingHint(model, ""))
			}
		}
		dial := func() (*websocket.Conn, *http.Response, error) {
			return websocket.Dial(ctx, p.cfg.upstreamURL, &websocket.DialOptions{
				HTTPClient:      webSocketHTTPClient(p.client),
				HTTPHeader:      headers,
				CompressionMode: websocket.CompressionContextTakeover,
			})
		}
		conn, response, err := dial()
		tokenRejected := false
		if err != nil && response != nil {
			_, tokenRejected = bufferTokenRejection(response)
		}
		if tokenRejected {
			// Same early token_expired recovery as doWithAuthRecovery: one forced
			// refresh (shared and paced per account), then one redial.
			fresh, refreshErr := acct.mgr.forceRefresh(ctx, access.AccessToken)
			if throttled, ok := errors.AsType[*forcedRefreshThrottledError](refreshErr); ok {
				if throttled.firstInWindow {
					log.Printf("codex account %s: websocket handshake rejected the access token (401); %v (logged once per pause)", acct.label, refreshErr)
				}
			} else if refreshErr != nil {
				log.Printf("codex account %s: websocket handshake rejected the access token (401); forced refresh failed: %v", acct.label, refreshErr)
			} else {
				log.Printf("codex account %s: websocket handshake rejected the access token (401); redialing once with a refreshed token (refreshed_now=%t)", acct.label, fresh.Refreshed)
				headers.Set("Authorization", "Bearer "+fresh.AccessToken)
				if fresh.AccountID != "" {
					headers.Set("chatgpt-account-id", fresh.AccountID)
				}
				conn, response, err = dial()
				tokenRejected = false
				if err != nil && response != nil {
					_, tokenRejected = bufferTokenRejection(response)
				}
			}
		}
		if err == nil {
			acct.clearCooldown()
			return conn, response, acct, nil
		}
		lastResponse, lastErr = response, err
		if tokenRejected {
			p.benchTokenRejected(acct, n, attempt)
			continue
		}
		if response == nil || response.StatusCode != http.StatusTooManyRequests {
			break
		}
		body, _ := io.ReadAll(io.LimitReader(response.Body, 64*1024))
		dialNow := time.Now()
		until, window, source := deriveCooldown(response, body, dialNow)
		acct.cool(dialNow, until, window)
		log.Printf("codex account %s websocket handshake rate-limited window=%s source=%s; rotating (%d/%d)", acct.label, window, source, attempt+1, n)
	}
	return nil, lastResponse, nil, lastErr
}

func (p *responsesProxy) responsesWebSocketHeaders(r *http.Request, access accessMaterial) http.Header {
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+access.AccessToken)
	headers.Set("chatgpt-account-id", access.AccountID)
	headers.Set("originator", valueOr(strings.TrimSpace(p.cfg.upstreamOriginator), "codex-auth-broker"))
	if headers.Get("originator") == "codex-auth-broker" {
		headers.Set("User-Agent", "codex-auth-broker/"+valueOr(version, "dev"))
	} else {
		headers.Set("User-Agent", headers.Get("originator")+"/"+p.cfg.modelsClientVersion)
	}
	for _, key := range []string{
		codexBetaFeaturesHeader,
		"x-codex-turn-metadata",
		"x-codex-parent-thread-id",
		"x-codex-window-id",
		"x-codex-installation-id",
		"x-responsesapi-include-timing-metrics",
		"x-openai-internal-codex-responses-lite",
		"x-openai-subagent",
		"x-openai-memgen-request",
		"x-client-request-id",
		"traceparent",
		"tracestate",
	} {
		if values := r.Header.Values(key); len(values) > 0 {
			headers[http.CanonicalHeaderKey(key)] = append([]string(nil), values...)
		}
	}
	// The handshake happens before the first response.create, so the body's
	// prompt_cache_key is not known yet. A client without its own session
	// header gets the configured key, the same fallback the HTTP path applies
	// to keyless requests.
	setCacheRoutingHeaders(headers, r, p.cfg.promptCacheKey)
	if routingHint := normalizeCodexRoutingHint(r.Header.Get(codexRoutingHintHeader)); routingHint != "" {
		headers.Set(codexRoutingHintHeader, routingHint)
	}
	headers.Set("OpenAI-Beta", mergeHeaderToken(r.Header.Get("OpenAI-Beta"), responsesWebSocketBeta))
	return headers
}

func (p *responsesProxy) copyWebSocketClientToUpstream(ctx context.Context, downstream, upstream *websocket.Conn, tracker *webSocketTurnTracker) error {
	for {
		typ, payload, err := readWebSocketMessage(ctx, downstream)
		if err != nil {
			return err
		}
		if typ == websocket.MessageText {
			payload, err = p.normalizeWebSocketClientEvent(payload, tracker)
			if err != nil {
				return fmt.Errorf("invalid response.create event: %w", err)
			}
			if payload == nil { // A restart won admission; the owner sends 1012.
				continue
			}
		}
		if err := upstream.Write(ctx, typ, payload); err != nil {
			return err
		}
	}
}

func copyWebSocketUpstreamToClient(ctx context.Context, upstream, downstream *websocket.Conn, tracker *webSocketTurnTracker) error {
	for {
		typ, payload, err := readWebSocketMessage(ctx, upstream)
		if err != nil {
			return err
		}
		var shouldReconnect, terminal bool
		if typ == websocket.MessageText {
			shouldReconnect, terminal = tracker.observeServerEvent(payload)
		}
		if err := downstream.Write(ctx, typ, payload); err != nil {
			return err
		}
		if terminal {
			tracker.socket.delivered()
		}
		if shouldReconnect {
			return errors.New("upstream account rate-limited; reconnect to fail over")
		}
	}
}

func (p *responsesProxy) normalizeWebSocketClientEvent(payload []byte, tracker *webSocketTurnTracker) ([]byte, error) {
	var event map[string]any
	if err := json.Unmarshal(payload, &event); err != nil {
		return nil, err
	}
	kind := stringField(event, "type")
	if kind != "response.create" {
		if kind == "response.steer" || kind == "response.cancel" {
			tracker.mu.Lock()
			tracker.controls++
			tracker.mu.Unlock()
		}
		return payload, nil
	}
	if !tracker.socket.startTurn() {
		return nil, nil
	}
	event["stream"] = true
	info := normalizeResponsesBody(event, p.cfg, tracker.request)
	p.applyPersistentMode(tracker.request, event, info)
	if stringField(event, "service_tier") == "priority" && tracker.account != nil && !p.accountSupportsTier(tracker.request.Context(), tracker.account, info.NormalizedModel, "priority") {
		delete(event, "service_tier")
	}
	tracker.begin(event, info)
	return json.Marshal(event)
}

func readWebSocketMessage(ctx context.Context, conn *websocket.Conn) (websocket.MessageType, []byte, error) {
	typ, reader, err := conn.Reader(ctx)
	if err != nil {
		return 0, nil, err
	}
	payload, err := io.ReadAll(io.LimitReader(reader, maxRequestBodyBytes+1))
	if err != nil {
		return 0, nil, err
	}
	if len(payload) > maxRequestBodyBytes {
		return 0, nil, errors.New("WebSocket message too large")
	}
	return typ, payload, nil
}

type webSocketTurnTracker struct {
	mu           sync.Mutex
	proxy        *responsesProxy
	request      *http.Request
	account      *account
	socket       *responseSocket
	pending      *pendingRequestLog
	completedKey string
	createID     string
	controls     int
}

func (t *webSocketTurnTracker) begin(body map[string]any, info requestInfo) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.createID = stringField(body, "event_id")
	t.controls = 0
	if t.pending != nil {
		t.pending.markError(http.StatusBadGateway, "another response.create arrived before the previous response completed")
		t.pending.finish()
	}
	t.pending = t.proxy.beginRequestLog(t.request)
	t.pending.markRequest(body, info, t.request)
	if t.pending != nil {
		entry := &t.pending.Entry
		entry.Cache.Reset = !entry.Cache.Chained && t.completedKey != "" && t.completedKey == entry.PromptCacheKey
		t.completedKey = ""
		t.pending.Entry.Method = "WS"
		t.pending.Entry.Status = http.StatusOK
		t.pending.Entry.UpstreamStatus = http.StatusSwitchingProtocols
	}
}

func (t *webSocketTurnTracker) observeServerEvent(payload []byte) (reconnect, terminal bool) {
	var event map[string]any
	if json.Unmarshal(payload, &event) != nil {
		return false, false
	}
	kind := stringField(event, "type")
	if kind != "response.completed" && kind != "response.done" && kind != "response.incomplete" && kind != "response.failed" && kind != "response.cancelled" && kind != "error" {
		return false, false
	}
	rateLimited := kind == "error" && webSocketEventStatus(event) == http.StatusTooManyRequests
	if rateLimited && t.account != nil {
		response := &http.Response{StatusCode: http.StatusTooManyRequests, Header: webSocketEventHeaders(event)}
		eventNow := time.Now()
		until, window, source := deriveCooldown(response, payload, eventNow)
		t.account.cool(eventNow, until, window)
		log.Printf("codex account %s websocket rate-limited window=%s source=%s; reconnect required", t.account.label, window, source)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// A rejected steer or cancel need not end the generation. Forward the
	// error, but keep waiting for its terminal event even with logging off.
	if kind == "error" && t.controls > 0 && !rateLimited && webSocketEventStatus(event) < 500 {
		detail, _ := event["error"].(map[string]any)
		if id := stringField(detail, "event_id"); id == "" || id != t.createID {
			t.controls--
			return false, false
		}
	}
	t.controls = 0
	if t.pending == nil {
		return rateLimited, true
	}
	response, _ := event["response"].(map[string]any)
	if response != nil {
		t.pending.markUsage(extractTokenUsage(response))
		recordAppliedServiceTier(t.pending, t.pending.Entry.ServiceTier, extractServiceTier(response))
	}
	status := stringField(response, "status")
	if (kind == "response.completed" || kind == "response.done") && (status == "" || status == "completed") {
		t.completedKey = t.pending.Entry.PromptCacheKey
	}
	if kind == "response.failed" || kind == "error" {
		status := http.StatusBadGateway
		if webSocketEventStatus(event) == http.StatusTooManyRequests {
			status = http.StatusTooManyRequests
		}
		t.pending.markError(status, webSocketEventLogError(event, status))
	}
	t.pending.finish()
	t.pending = nil
	return rateLimited, true
}

func (t *webSocketTurnTracker) finishOpen(_ error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending == nil {
		return
	}
	t.pending.markError(http.StatusBadGateway, "WebSocket closed before response completion")
	t.pending.finish()
	t.pending = nil
}

func webSocketEventLogError(event map[string]any, status int) string {
	summary := fmt.Sprintf("upstream WebSocket error status=%d", status)
	if errorBody, ok := event["error"].(map[string]any); ok {
		if attributes := safeErrorAttributes(errorBody); attributes != "" {
			summary += " (" + attributes + ")"
		}
	}
	return summary
}

func webSocketEventStatus(event map[string]any) int {
	if value, ok := numericField(event, "status"); ok {
		return int(value)
	}
	if errBody, ok := event["error"].(map[string]any); ok {
		if value, ok := numericField(errBody, "status"); ok {
			return int(value)
		}
	}
	return 0
}

func webSocketEventHeaders(event map[string]any) http.Header {
	headers := make(http.Header)
	raw, _ := event["headers"].(map[string]any)
	for key, value := range raw {
		if text, ok := value.(string); ok {
			headers.Set(key, text)
		}
	}
	return headers
}

func webSocketHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		return &http.Client{}
	}
	// coder/websocket converts Timeout into a handshake context deadline and
	// clears it on its own client clone after the upgrade succeeds.
	clone := *client
	return &clone
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") &&
		headerHasToken(r.Header.Get("Connection"), "upgrade")
}

func mergeHeaderToken(value, required string) string {
	if headerHasToken(value, required) {
		return value
	}
	if strings.TrimSpace(value) == "" {
		return required
	}
	return value + ", " + required
}

func headerHasToken(value, wanted string) bool {
	for _, token := range strings.Split(value, ",") {
		if strings.EqualFold(strings.TrimSpace(token), wanted) {
			return true
		}
	}
	return false
}

func closeWebSocketPeer(conn *websocket.Conn, err error) {
	status := websocket.CloseStatus(err)
	// RFC 6455 reserves these values for local reporting; they cannot appear in
	// a Close frame.
	if status < 0 || status == websocket.StatusNoStatusRcvd || status == websocket.StatusAbnormalClosure || status == websocket.StatusTLSHandshake {
		status = websocket.StatusInternalError
	}
	reason := "peer closed"
	if status == websocket.StatusInternalError {
		reason = "proxy connection closed"
	}
	_ = conn.Close(status, reason)
}
