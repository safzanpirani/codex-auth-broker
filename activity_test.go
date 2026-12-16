package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Exercise both sides of the proxy. A ping after a terminal event is a barrier:
// it cannot come back from the upstream pump before the previous write returns.
func TestResponseSocketLifecycle(t *testing.T) {
	for _, limit := range []int{0, 2} {
		t.Run(map[int]string{0: "unlimited-unlogged", 2: "limited-logged"}[limit], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			const create = `{"type":"response.create","model":"gpt-6.3-astra","input":"hello"}`
			const steer = `{"type":"response.steer","input":"continue"}`
			const rejected = `{"type":"error","status":400,"error":{"code":"invalid_request_error"}}`
			const terminal = `{"type":"response.completed","response":{"status":"completed","id":"r1"}}`
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer conn.CloseNow()
				for {
					typ, payload, err := conn.Read(ctx)
					if err != nil {
						return
					}
					if strings.Contains(string(payload), `"response.create"`) {
						payload = []byte(`{"type":"response.created"}`)
					} else if string(payload) == steer || string(payload) == `{"type":"response.cancel"}` {
						payload = []byte(rejected)
					}
					if conn.Write(ctx, typ, payload) != nil {
						return
					}
				}
			}))
			defer upstream.Close()
			proxy := &responsesProxy{
				cfg:      config{upstreamURL: upstream.URL},
				client:   upstream.Client(),
				pool:     newAccountPool([]string{writeWebSocketTestAuth(t, "test-account")}, 0, upstream.Client()),
				limiter:  newConcurrencyLimiter(limit, time.Second),
				requests: newRequestLogStore(limit),
			}
			url, stop, draining, done := startShutdownTestServer(t, newServerMux(proxy), 3*time.Second)
			dial := func(url string) *websocket.Conn {
				t.Helper()
				conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http")+"/v1/responses", nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.CloseNow() })
				return conn
			}
			exchange := func(c *websocket.Conn, send, want string) {
				t.Helper()
				if err := c.Write(ctx, websocket.MessageText, []byte(send)); err != nil {
					t.Fatal(err)
				}
				_, got, err := c.Read(ctx)
				if err != nil || string(got) != want {
					t.Fatalf("reply = %q, %v; want %q", got, err, want)
				}
			}
			check := func(active, idle int) {
				t.Helper()
				response, err := http.Get(url + "/healthz")
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				var health struct{ Concurrency map[string]int }
				if err := json.NewDecoder(response.Body).Decode(&health); err != nil {
					t.Fatal(err)
				}
				for key, want := range map[string]int{"active_generations": active, "idle_websockets": idle, "open_websockets": 2, "in_flight": limit, "queued": 0} {
					if got, ok := health.Concurrency[key]; !ok || got != want {
						t.Fatalf("%s want %d; health: %v", key, want, health.Concurrency)
					}
				}
			}
			closed := func(c *websocket.Conn) {
				t.Helper()
				if _, _, err := c.Read(ctx); websocket.CloseStatus(err) != websocket.StatusServiceRestart {
					t.Fatalf("expected graceful restart, got %v", err)
				}
			}
			idle, busy := dial(url), dial(url)
			const ping = `{"type":"ping"}`
			exchange(idle, ping, ping)
			exchange(busy, ping, ping)
			check(0, 2)
			for _, end := range []string{terminal, `{"type":"response.done"}`, `{"type":"response.failed"}`, `{"type":"response.incomplete"}`, `{"type":"response.cancelled"}`, `{"type":"error"}`} {
				exchange(busy, create, `{"type":"response.created"}`)
				check(1, 1)
				exchange(busy, end, end)
				exchange(busy, ping, ping)
				check(0, 2)
			}
			exchange(busy, create, `{"type":"response.created"}`)
			exchange(busy, `{"type":"response.cancel"}`, rejected)
			exchange(busy, ping, ping)
			check(1, 1)
			stop()
			<-draining
			closed(idle)
			exchange(busy, steer, rejected)
			exchange(busy, terminal, terminal)
			closed(busy)
			awaitShutdown(t, done)
			stats := proxy.concurrencyStats()
			if stats["active_generations"] != 0 || stats["open_websockets"] != 0 || stats["in_flight"] != 0 {
				t.Fatalf("leaked activity: %v", stats)
			}
			next, restart, _, restarted := startShutdownTestServer(t, newServerMux(proxy), 3*time.Second)
			reconnected := dial(next)
			exchange(reconnected, create, `{"type":"response.created"}`)
			exchange(reconnected, terminal, terminal)
			restart()
			closed(reconnected)
			awaitShutdown(t, restarted)
		})
	}
}

func TestResponseDrainAndAdmission(t *testing.T) {
	p := &responsesProxy{}
	stopping := make(chan struct{})
	s := p.activity.openSocket(stopping)
	if !s.startTurn() || !s.startTurn() {
		t.Fatal("lost admission before shutdown")
	}
	close(stopping)
	if s.startTurn() {
		t.Fatal("new turn admitted before the socket handler observed shutdown")
	}
	done := s.drain()
	s.delivered()
	select {
	case <-done:
		t.Fatal("one turn still pending")
	default:
	}
	if s.startTurn() {
		t.Fatal("new turn admitted after drain")
	}
	s.delivered()
	select {
	case <-done:
	default:
		t.Fatal("drain missed final delivery")
	}
	s.disconnect()
}
