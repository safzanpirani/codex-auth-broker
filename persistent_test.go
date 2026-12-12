package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPersistentEffortResolvesPerModel(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	cases := []struct {
		name       string
		body       map[string]any
		wantWire   string
		wantEffort string
		persistent bool
	}{
		{"suffix outranks client effort", map[string]any{"model": "gpt-6.3-astra(persistent)", "input": "hi", "reasoning": map[string]any{"effort": "high"}}, "disabled", "persistent", true},
		{"suffix without reasoning", map[string]any{"model": "gpt-6.3-astra(persistent)", "input": "hi"}, "disabled", "persistent", true},
		{"body effort", map[string]any{"model": "gpt-6.3-astra", "input": "hi", "reasoning": map[string]any{"effort": "Persistent"}}, "disabled", "persistent", true},
		{"dated snapshot", map[string]any{"model": "gpt-6.3-astra-2026-12-11", "input": "hi", "reasoning": map[string]any{"effort": "persistent"}}, "disabled", "persistent", true},
		{"GPT-6 model falls back to max", map[string]any{"model": "gpt-6.2-sol(persistent)", "input": "hi"}, "max", "max", false},
		{"older model falls back to xhigh", map[string]any{"model": "gpt-5.4", "input": "hi", "reasoning": map[string]any{"effort": "persistent"}}, "xhigh", "xhigh", false},
		{"ordinary effort untouched", map[string]any{"model": "gpt-6.3-astra(high)", "input": "hi"}, "high", "high", false},
	}
	for _, tc := range cases {
		info := normalizeResponsesBody(tc.body, config{}, req)
		reasoning, _ := tc.body["reasoning"].(map[string]any)
		if got := stringField(reasoning, "effort"); got != tc.wantWire {
			t.Fatalf("%s: wire effort %q, want %q", tc.name, got, tc.wantWire)
		}
		if info.ReasoningEffort != tc.wantEffort || info.Persistent != tc.persistent {
			t.Fatalf("%s: info effort=%q persistent=%t, want %q/%t", tc.name, info.ReasoningEffort, info.Persistent, tc.wantEffort, tc.persistent)
		}
	}
}

func TestPersistentSessionPrefersSessionHeaderOverConfiguredKey(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	body := map[string]any{"model": "gpt-6.3-astra(persistent)", "input": "hi"}
	if info := normalizeResponsesBody(body, config{promptCacheKey: "shared-constant"}, req); info.PersistentSession != "" {
		t.Fatalf("configured constant became a conversation id: %q", info.PersistentSession)
	}
	req.Header.Set("session-id", "sub-agent-7")
	body = map[string]any{"model": "gpt-6.3-astra(persistent)", "input": "hi", "prompt_cache_key": "parent"}
	if info := normalizeResponsesBody(body, config{}, req); info.PersistentSession != "sub-agent-7" {
		t.Fatalf("PersistentSession = %q, want the session-id header", info.PersistentSession)
	}
}

func persistentTestProxy() *responsesProxy {
	state := newPersistentState()
	state.nextFetch = time.Now().Add(time.Hour)
	state.messages = map[string]persistentModelMessages{
		"gpt-6.3-astra": {
			instructions: "\nWork until done{{ approval_request_channel }}.\n",
			budget: &persistentTurnBudget{
				Instructions:           "Use your budget.",
				DeadlineTemplate:       "The task deadline is {{ deadline }}.",
				BudgetSeconds:          86400,
				RefreshIntervalSeconds: 43200,
			},
		},
	}
	return &responsesProxy{persistent: state}
}

// sendPersistent normalizes and decorates one persistent request; previous
// set makes it continue a stored response.
func sendPersistent(t *testing.T, proxy *responsesProxy, key, previous string) map[string]any {
	t.Helper()
	body := map[string]any{
		"model":            "gpt-6.3-astra(persistent)",
		"prompt_cache_key": key,
		"input": []any{
			map[string]any{"role": "system", "content": "caller prompt"},
			map[string]any{"role": "user", "content": "do the task"},
		},
	}
	if previous != "" {
		body["previous_response_id"] = previous
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(t.Context())
	info := normalizeResponsesBody(body, config{}, req)
	proxy.applyPersistentMode(req, body, info)
	return body
}

func inputTexts(t *testing.T, body map[string]any) []string {
	t.Helper()
	var texts []string
	for _, raw := range body["input"].([]any) {
		item := raw.(map[string]any)
		switch content := item["content"].(type) {
		case string:
			texts = append(texts, item["role"].(string)+":"+content)
		case []any:
			texts = append(texts, item["role"].(string)+":"+content[0].(map[string]any)["text"].(string))
		}
	}
	return texts
}

const budgetPrefix = "developer:<developer_instructions>Use your budget.</developer_instructions>\n\nThe task deadline is "

func deadlineIn(t *testing.T, budgetText string) time.Duration {
	t.Helper()
	deadline, err := time.Parse(persistentDeadlineForm, strings.TrimSuffix(strings.TrimPrefix(budgetText, budgetPrefix), "."))
	if err != nil {
		t.Fatalf("budget message %q: %v", budgetText, err)
	}
	return time.Until(deadline)
}

func setSessionStart(proxy *responsesProxy, key string, start time.Time) {
	proxy.persistent.sessionLocked("", key, start).start = start
}

func TestPersistentModeInjectsCatalogMessagesAfterCallerPrompt(t *testing.T) {
	texts := inputTexts(t, sendPersistent(t, persistentTestProxy(), "conv-1", ""))
	if len(texts) != 4 {
		t.Fatalf("got %d input items, want 4: %q", len(texts), texts)
	}
	if texts[0] != "developer:caller prompt" || texts[3] != "user:do the task" {
		t.Fatalf("caller items moved: %q", texts)
	}
	if texts[1] != "developer:<persistent_mode>\nWork until done.\n</persistent_mode>" {
		t.Fatalf("persistent instructions = %q", texts[1])
	}
	if !strings.HasPrefix(texts[2], budgetPrefix) {
		t.Fatalf("budget message = %q", texts[2])
	}
	if left := deadlineIn(t, texts[2]); left < 23*time.Hour || left > 25*time.Hour {
		t.Fatalf("deadline is %v away, want about 24h", left)
	}
}

func TestPersistentModeDeadlineIsStablePerConversation(t *testing.T) {
	proxy := persistentTestProxy()
	setSessionStart(proxy, "conv-1", time.Now().Add(-11*time.Hour))
	first := inputTexts(t, sendPersistent(t, proxy, "conv-1", ""))[2]
	second := inputTexts(t, sendPersistent(t, proxy, "conv-1", ""))[2]
	if first != second {
		t.Fatalf("deadline changed within a conversation:\n%q\n%q", first, second)
	}
	if left := deadlineIn(t, first); left < 12*time.Hour || left > 14*time.Hour {
		t.Fatalf("conversation started 11h ago has %v left, want about 13h", left)
	}
	if left := deadlineIn(t, inputTexts(t, sendPersistent(t, proxy, "conv-2", ""))[2]); left < 23*time.Hour {
		t.Fatalf("new conversation has %v left, want about 24h", left)
	}
	setSessionStart(proxy, "conv-1", time.Now().Add(-13*time.Hour))
	if left := deadlineIn(t, inputTexts(t, sendPersistent(t, proxy, "conv-1", ""))[2]); left < 23*time.Hour {
		t.Fatalf("deadline did not refresh after the 12h interval: %v left", left)
	}
}

func TestPersistentModeOnStoredResponseChains(t *testing.T) {
	proxy := persistentTestProxy()
	first := inputTexts(t, sendPersistent(t, proxy, "chain", "resp_1"))
	if len(first) != 4 || !strings.HasPrefix(first[1], "developer:<persistent_mode>") {
		t.Fatalf("first chained request of a conversation needs the full messages: %q", first)
	}
	if again := inputTexts(t, sendPersistent(t, proxy, "chain", "resp_2")); len(again) != 2 {
		t.Fatalf("chain already carries the messages, got %q", again)
	}
	// Thirteen hours later: the chain carries the deadline sent back then.
	session := proxy.persistent.sessionLocked("", "chain", time.Now())
	session.start = time.Now().Add(-13 * time.Hour)
	session.sentDeadline = "The task deadline is " + session.start.Add(24*time.Hour).UTC().Format(persistentDeadlineForm) + "."
	refreshed := inputTexts(t, sendPersistent(t, proxy, "chain", "resp_3"))
	if len(refreshed) != 3 || !strings.HasPrefix(refreshed[1], "developer:<developer_instructions>The task deadline is ") || !strings.HasSuffix(refreshed[1], " This replaces the previous task deadline.</developer_instructions>") {
		t.Fatalf("refreshed chain should get one deadline update, got %q", refreshed)
	}
	if again := inputTexts(t, sendPersistent(t, proxy, "chain", "resp_4")); len(again) != 2 {
		t.Fatalf("deadline update repeated: %q", again)
	}
}

func TestPersistentModeSkipsRepeatsAndUnknownChains(t *testing.T) {
	proxy := persistentTestProxy()
	body := sendPersistent(t, proxy, "conv-1", "")
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(t.Context())
	proxy.applyPersistentMode(req, body, requestInfo{NormalizedModel: "gpt-6.3-astra", Persistent: true, PersistentSession: "conv-1"})
	if n := len(body["input"].([]any)); n != 4 {
		t.Fatalf("instructions injected twice: %d items", n)
	}

	anonymous := map[string]any{"previous_response_id": "resp_1", "input": []any{map[string]any{"role": "user", "content": "next"}}}
	proxy.applyPersistentMode(req, anonymous, requestInfo{NormalizedModel: "gpt-6.3-astra", Persistent: true})
	if n := len(anonymous["input"].([]any)); n != 1 {
		t.Fatalf("chain without a conversation id got %d items, want 1", n)
	}

	plain := map[string]any{"input": []any{map[string]any{"role": "user", "content": "hi"}}}
	proxy.applyPersistentMode(req, plain, requestInfo{NormalizedModel: "gpt-6.3-astra"})
	if n := len(plain["input"].([]any)); n != 1 {
		t.Fatalf("non-persistent request got %d items, want 1", n)
	}
}

func TestPersistentCatalogRefresh(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			fmt.Fprint(w, `{"models":[{"slug":"gpt-6.3-astra","model_messages":{"persistent_instructions":"Keep going.","persistent_turn_budget":{"instructions":"Budget.","deadline_template":"Due {{ deadline }}.","budget_seconds":86400,"refresh_interval_seconds":43200}}}]}`)
			return
		}
		fmt.Fprint(w, `{"models":[{"slug":"gpt-6.3-astra"}]}`)
	}))
	defer upstream.Close()
	proxy := &responsesProxy{
		cfg: config{modelsURL: upstream.URL}, client: upstream.Client(),
		pool:       newAccountPool([]string{writeWebSocketTestAuth(t, "acct_persist")}, time.Minute, upstream.Client()),
		persistent: newPersistentState(),
	}
	now := time.Now()
	msgs, ok := proxy.persistentMessagesLocked(t.Context(), "gpt-6.3-astra-2026-12-11", now)
	if !ok || msgs.instructions != "Keep going." || msgs.budget == nil || msgs.budget.BudgetSeconds != 86400 {
		t.Fatalf("catalog messages = %+v, %t", msgs, ok)
	}
	if msgs, ok = proxy.persistentMessagesLocked(t.Context(), "gpt-6.3-astra", now.Add(30*time.Minute)); !ok || calls.Load() != 1 {
		t.Fatalf("cached read fetched again: calls=%d ok=%t", calls.Load(), ok)
	}
	later := now.Add(2 * persistentCatalogTTL)
	if msgs, ok = proxy.persistentMessagesLocked(t.Context(), "gpt-6.3-astra", later); !ok || msgs.instructions != "Keep going." || calls.Load() != 2 {
		t.Fatalf("refresh without a template dropped the known one: %+v ok=%t calls=%d", msgs, ok, calls.Load())
	}
	// Every account cooling with its recovery probe due: the catalog read must
	// neither call upstream nor spend that probe.
	acct := proxy.pool.available(later)
	acct.cool(later.Add(-2*probeInterval), later.Add(time.Hour), "")
	proxy.persistent.nextFetch = time.Time{}
	proxy.persistentMessagesLocked(t.Context(), "gpt-6.3-astra", later)
	if due := acct.probeDue(later); calls.Load() != 2 || !due {
		t.Fatalf("catalog read with every account cooling: calls=%d, probe still due=%t", calls.Load(), due)
	}
}
