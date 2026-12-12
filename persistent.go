package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"
)

// Persistent mode (GPT-6.3 Astra) lets the model keep working on one request for
// hours. The Codex catalog lists it as the reasoning level "persistent", but the
// official client never sends that word: it sends reasoning.effort "disabled"
// and adds two developer messages built from the catalog's model_messages, the
// persistent-mode instructions and a turn budget with a deadline. The broker
// does the same, so any client can select it with reasoning.effort
// "persistent" or a "(persistent)" model suffix.

// persistentModels lists the models whose Codex catalog offers the persistent
// reasoning level. Persistent requests for any other model fall back to the
// strongest fixed effort that model family accepts.
var persistentModels = []string{"gpt-6.3-astra"}

const (
	persistentEffort     = "persistent"
	persistentWireEffort = "disabled"
	// persistentCatalogTTL is how long fetched persistent-mode instructions are
	// reused; persistentCatalogRetry spaces out fetches after a failure.
	persistentCatalogTTL   = time.Hour
	persistentCatalogRetry = time.Minute
	persistentCatalogFetch = 15 * time.Second
	// persistentSessionLimit bounds the remembered conversations.
	persistentSessionLimit = 4096
	persistentDeadlineForm = "2006-01-02 15:04:05 UTC"
)

// persistentTurnBudget mirrors model_messages.persistent_turn_budget in the
// Codex models catalog.
type persistentTurnBudget struct {
	Instructions           string `json:"instructions"`
	DeadlineTemplate       string `json:"deadline_template"`
	BudgetSeconds          int64  `json:"budget_seconds"`
	RefreshIntervalSeconds int64  `json:"refresh_interval_seconds"`
}

type persistentModelMessages struct {
	instructions string
	budget       *persistentTurnBudget
}

// persistentSession is what the broker remembers about one conversation: when
// its budget began (so the deadline text stays byte-stable and cacheable) and
// the deadline it last sent on a stored-response chain.
type persistentSession struct {
	start        time.Time
	sentDeadline string
}

// persistentState caches the catalog's persistent-mode messages and the
// sessions. Sessions are keyed by a digest, so a client-sent id costs a fixed
// amount of memory however long it is.
type persistentState struct {
	mu        chanMutex
	nextFetch time.Time
	messages  map[string]persistentModelMessages
	sessions  map[[sha256.Size]byte]*persistentSession
}

// chanMutex is a mutex whose lock can be abandoned when the request context
// ends, so a slow catalog fetch never pins unrelated requests.
type chanMutex chan struct{}

func (m chanMutex) lock(ctx context.Context) bool {
	select {
	case m <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (m chanMutex) unlock() { <-m }

func newPersistentState() *persistentState {
	return &persistentState{mu: make(chanMutex, 1)}
}

func supportsPersistent(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	for _, supported := range persistentModels {
		if model == supported || isDatedModelSnapshot(model, supported) {
			return true
		}
	}
	return false
}

// resolvePersistentEffort rewrites a "persistent" reasoning effort into what
// the Codex backend accepts: "disabled" for models that support persistent
// mode, and otherwise "max" where the family accepts it and "xhigh" elsewhere.
func resolvePersistentEffort(body map[string]any, info *requestInfo) {
	reasoning, _ := body["reasoning"].(map[string]any)
	if reasoning == nil || !strings.EqualFold(stringField(reasoning, "effort"), persistentEffort) {
		return
	}
	if supportsPersistent(info.NormalizedModel) {
		reasoning["effort"] = persistentWireEffort
		info.ReasoningEffort = persistentEffort
		info.Persistent = true
		return
	}
	fallback := "xhigh"
	if model := strings.ToLower(info.NormalizedModel); isGPT6Model(model) || model == "gpt-5.6" || strings.HasPrefix(model, "gpt-5.6-") {
		fallback = "max"
	}
	reasoning["effort"] = fallback
	info.ReasoningEffort = fallback
}

// applyPersistentMode adds the persistent-mode developer messages to a
// persistent request, right after the caller's leading system and developer
// items. A full-history request always carries them, since the client's
// history lacks what the broker added. A request that continues a stored
// response (previous_response_id) gets them only when this conversation has
// not been sent them yet, and a deadline update when the budget has refreshed.
// When the catalog cannot be read the effort alone still selects persistent
// mode, as the official client does with an empty catalog template.
func (p *responsesProxy) applyPersistentMode(r *http.Request, body map[string]any, info requestInfo) {
	if !info.Persistent || p.persistent == nil {
		return
	}
	items, ok := body["input"].([]any)
	if !ok || hasPersistentModeMessage(items) {
		return
	}
	chained := stringField(body, "previous_response_id") != ""
	if chained && info.PersistentSession == "" {
		return
	}
	ctx := r.Context()
	if !p.persistent.mu.lock(ctx) {
		return
	}
	defer p.persistent.mu.unlock()
	now := time.Now()
	msgs, ok := p.persistentMessagesLocked(ctx, info.NormalizedModel, now)
	if !ok {
		return
	}
	var session *persistentSession
	if info.PersistentSession != "" {
		identity, _ := p.authenticate(r)
		session = p.persistent.sessionLocked(identity.Name, info.PersistentSession, now)
	}
	instructions := "<persistent_mode>\n" + renderPersistentInstructions(msgs.instructions) + "\n</persistent_mode>"
	var injected []any
	if budget := msgs.budget; budget != nil && budget.BudgetSeconds > 0 {
		start := now
		if session != nil {
			if refresh := time.Duration(budget.RefreshIntervalSeconds) * time.Second; refresh > 0 && now.Sub(session.start) >= refresh {
				session.start = now
			}
			start = session.start
		}
		deadline := strings.ReplaceAll(budget.DeadlineTemplate, "{{ deadline }}",
			start.Add(time.Duration(budget.BudgetSeconds)*time.Second).UTC().Format(persistentDeadlineForm))
		switch {
		case chained && session.sentDeadline == deadline:
		case chained && session.sentDeadline != "":
			injected = []any{developerTextMessage("<developer_instructions>" + deadline + " This replaces the previous task deadline.</developer_instructions>")}
		default:
			text := deadline
			if guide := strings.TrimSpace(budget.Instructions); guide != "" {
				text = "<developer_instructions>" + guide + "</developer_instructions>\n\n" + deadline
			}
			injected = []any{developerTextMessage(instructions), developerTextMessage(text)}
		}
		if chained {
			session.sentDeadline = deadline
		}
	} else if !chained || session.sentDeadline == "" {
		injected = []any{developerTextMessage(instructions)}
		if chained {
			session.sentDeadline = "sent"
		}
	}
	if len(injected) == 0 {
		return
	}
	at := leadingPromptItems(items)
	out := make([]any, 0, len(items)+len(injected))
	out = append(out, items[:at]...)
	out = append(out, injected...)
	out = append(out, items[at:]...)
	body["input"] = out
}

// persistentMessagesLocked returns the catalog's persistent-mode messages for
// model, refreshing the cache when it is stale. A refresh keeps entries the
// new catalog lacks, so one bad response cannot drop a working template.
// Callers hold persistent.mu.
func (p *responsesProxy) persistentMessagesLocked(ctx context.Context, model string, now time.Time) (persistentModelMessages, bool) {
	s := p.persistent
	if !now.Before(s.nextFetch) {
		s.refreshCatalogLocked(ctx, p, now)
	}
	model = strings.ToLower(strings.TrimSpace(model))
	if msgs, ok := s.messages[model]; ok {
		return msgs, true
	}
	for slug, msgs := range s.messages {
		if isDatedModelSnapshot(model, slug) {
			return msgs, true
		}
	}
	return persistentModelMessages{}, false
}

func (s *persistentState) refreshCatalogLocked(ctx context.Context, p *responsesProxy, now time.Time) {
	// Never take an account that is cooling down: a due recovery probe belongs
	// to a real request, not to this metadata read.
	acct := p.pool.available(now)
	if acct == nil {
		s.nextFetch = now.Add(persistentCatalogRetry)
		return
	}
	fetchCtx, cancel := context.WithTimeout(ctx, persistentCatalogFetch)
	models, err := p.fetchUpstreamModels(fetchCtx, acct)
	cancel()
	if err != nil {
		// A caller that hung up says nothing about the catalog; let the next
		// request try again at once.
		if ctx.Err() == nil || !errors.Is(err, ctx.Err()) {
			log.Printf("persistent mode: model catalog fetch failed: %v", err)
			s.nextFetch = now.Add(persistentCatalogRetry)
		}
		return
	}
	if s.messages == nil {
		s.messages = map[string]persistentModelMessages{}
	}
	for slug, msgs := range persistentMessagesFromCatalog(models) {
		s.messages[slug] = msgs
	}
	s.nextFetch = now.Add(persistentCatalogTTL)
}

func persistentMessagesFromCatalog(models []upstreamModel) map[string]persistentModelMessages {
	out := map[string]persistentModelMessages{}
	for _, m := range models {
		if m.ModelMessages == nil || strings.TrimSpace(m.ModelMessages.PersistentInstructions) == "" {
			continue
		}
		out[strings.ToLower(m.Slug)] = persistentModelMessages{
			instructions: m.ModelMessages.PersistentInstructions,
			budget:       m.ModelMessages.PersistentTurnBudget,
		}
	}
	return out
}

// sessionLocked returns the remembered state of one client's conversation,
// creating it (and evicting the oldest past the limit) on first sight.
func (s *persistentState) sessionLocked(client, id string, now time.Time) *persistentSession {
	key := sha256.Sum256([]byte(client + "\x00" + id))
	if s.sessions == nil {
		s.sessions = map[[sha256.Size]byte]*persistentSession{}
	}
	if session, ok := s.sessions[key]; ok {
		return session
	}
	if len(s.sessions) >= persistentSessionLimit {
		var oldestKey [sha256.Size]byte
		oldest := now
		for k, session := range s.sessions {
			if session.start.Before(oldest) {
				oldestKey, oldest = k, session.start
			}
		}
		delete(s.sessions, oldestKey)
	}
	session := &persistentSession{start: now}
	s.sessions[key] = session
	return session
}

// renderPersistentInstructions fills the template the way the Codex client
// does for a session without its approval-request and async-message tools.
func renderPersistentInstructions(template string) string {
	out := strings.TrimSpace(template)
	out = strings.ReplaceAll(out, "{{ approval_request_channel }}", "")
	out = strings.ReplaceAll(out, "{{ async_message_tool }}", "send_message_to_user_async")
	return out
}

func developerTextMessage(text string) map[string]any {
	return map[string]any{
		"type": "message",
		"role": "developer",
		"content": []any{
			map[string]any{"type": "input_text", "text": text},
		},
	}
}

// leadingPromptItems counts the system and developer items at the start of the
// input, where the caller's own prompt sits.
func leadingPromptItems(items []any) int {
	for i, raw := range items {
		item, _ := raw.(map[string]any)
		switch stringField(item, "role") {
		case "system", "developer":
			continue
		}
		return i
	}
	return len(items)
}

func hasPersistentModeMessage(items []any) bool {
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if stringField(item, "role") != "developer" {
			continue
		}
		switch content := item["content"].(type) {
		case string:
			if strings.HasPrefix(strings.TrimSpace(content), "<persistent_mode>") {
				return true
			}
		case []any:
			for _, part := range content {
				if text, _ := part.(map[string]any); text != nil && strings.HasPrefix(stringField(text, "text"), "<persistent_mode>") {
					return true
				}
			}
		}
	}
	return false
}
