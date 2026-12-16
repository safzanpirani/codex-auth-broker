package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCacheDiagnosticsCountOnlyWireImages(t *testing.T) {
	var body map[string]any
	if err := json.Unmarshal([]byte(`{"model":"gpt-6.3-astra","instructions":"private phrase","tools":[{"name":"private-tool"}],"input":[
		{"type":"function_call","arguments":"input_image"},
		{"role":"user","content":[{"type":"input_image","image_url":"private-image"},{"type":"input_image","file_id":"private-file"}]},
		{"type":"function_call_output","output":[{"type":"input_text","text":"private text"},{"type":"input_image","image_url":"private-result"}]},
		{"type":"computer_call_output","output":{"type":"computer_screenshot","image_url":"private-screenshot"}}
	]}`), &body); err != nil {
		t.Fatal(err)
	}
	d := measureCache(body, "a")
	if d.Images != 4 || d.FirstImageItem != 2 || d.Chained || len(d.Prefix) != 24 {
		t.Fatalf("wrong shape: %+v", d)
	}
	body["previous_response_id"] = "private-anchor"
	body["input"] = []any{}
	next := measureCache(body, "a")
	if !next.Chained || next.FirstImageItem != 0 || next.Images != 0 || next.Prefix != d.Prefix {
		t.Fatalf("delta: %+v", next)
	}
	if d.Prefix == measureCache(body, "b").Prefix {
		t.Fatal("fingerprint links unrelated sessions")
	}
	body["instructions"] = "different"
	if d.Prefix == measureCache(body, "a").Prefix {
		t.Fatal("instruction change went unnoticed")
	}
	body["instructions"] = "private phrase"
	body["tools"] = []any{}
	if d.Prefix == measureCache(body, "a").Prefix {
		t.Fatal("tool change went unnoticed")
	}
	for _, diag := range []*cacheDiagnostics{d, next, {Prefix: "private-invalid-metadata"}} {
		entry := sanitizeRequestLogEntry(requestLogEntry{Cache: diag})
		data, err := json.Marshal(entry)
		if err != nil || strings.Contains(string(data), "private") {
			t.Fatal("cache metadata is not safe to persist")
		}
		if diag == d && entry.Cache.Prefix != d.Prefix {
			t.Fatal("valid fingerprint lost")
		}
	}
}

func TestCacheDiagnosticsKeepCacheKeyOutOfRequestID(t *testing.T) {
	const key = "private-cache-key"
	proxy := &responsesProxy{requests: newRequestLogStore(1)}
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	body := map[string]any{"prompt_cache_key": key, "previous_response_id": "private-anchor"}
	info := normalizeResponsesBody(body, config{}, r)
	for _, id := range []string{"", "client-id"} {
		r.Header.Set("X-Request-ID", id)
		pending := proxy.beginRequestLog(r)
		pending.markRequest(body, info, r)
		pending.finish()
		entry := proxy.requests.snapshot(1).RequestLog[0]
		data, err := json.Marshal(entry)
		if err != nil || strings.Contains(string(data), "private") || entry.RequestID != valueOr(id, entry.PromptCacheKey) {
			t.Fatal("request history exposed cache metadata or lost the client request ID")
		}
		entry.RequestID = key
		if sanitizeRequestLogEntry(entry).RequestID != entry.PromptCacheKey {
			t.Fatal("legacy request ID exposed the cache key")
		}
	}
}

func TestWebSocketCacheContinuity(t *testing.T) {
	store := newRequestLogStore(12)
	tracker := webSocketTurnTracker{proxy: &responsesProxy{requests: store}, request: httptest.NewRequest(http.MethodGet, "/v1/responses", nil)}
	turn := func(key, anchor, event string, reset bool) {
		t.Helper()
		body := map[string]any{"previous_response_id": anchor, "input": []any{}}
		tracker.begin(body, requestInfo{PromptCacheKey: key})
		tracker.observeServerEvent([]byte(`{"type":"` + event + `"}`))
		entry := store.snapshot(1).RequestLog[0]
		if entry.Cache.Reset != reset || entry.Cache.Chained != (anchor != "") {
			t.Fatalf("unexpected chain: %+v", entry.Cache)
		}
	}
	turn("a", "", "response.completed", false)
	turn("a", "prior", "response.completed", false)
	turn("a", "", "response.completed", true)
	turn("b", "", "response.failed", false)
	turn("b", "", "response.done", false)
	turn("b", "", "response.done", true)
	for _, status := range []string{"failed", "cancelled", "incomplete"} {
		tracker.begin(map[string]any{}, requestInfo{PromptCacheKey: "b"})
		tracker.observeServerEvent([]byte(`{"type":"response.done","response":{"status":"` + status + `"}}`))
		turn("b", "", "response.completed", false)
	}
	turn("", "", "response.completed", false)
	turn("", "", "response.completed", false)
}
