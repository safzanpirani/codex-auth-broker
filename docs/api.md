# API

`codex-auth-broker` exposes a deliberately small OpenAI-compatible surface.

## `GET /healthz`

Returns process health:

```json
{
  "status": "ok",
  "version": "dev",
  "commit": "",
  "mode": "responses-proxy",
  "concurrency": {
    "max_concurrent": 8,
    "in_flight": 2,
    "queued": 0,
    "active_generations": 1,
    "open_websockets": 2,
    "idle_websockets": 1,
    "live_websockets": 0
  }
}
```

`in_flight` counts occupied limiter slots, including idle WebSockets. When the
limiter is off, its three counters stay at zero. The activity counts still work:

- `active_generations` counts admitted HTTP Responses, chat and image dispatches
  plus WebSocket `response.create` turns until the broker writes the terminal
  event to the client or the connection ends. A quiet stream still counts.
- `open_websockets` counts upgraded Responses and GPT-Live connections.
- `idle_websockets` counts Responses connections between turns.
- `live_websockets` counts GPT-Live control connections. The broker does not
  retire them as idle between messages.

These counters are observations, not a reservation against new traffic.

## `GET /dashboard`

Serves the local browser dashboard. The HTML itself is not protected so a
browser can load it before an API key is entered. The dashboard API calls below
use the same bearer key as `/v1/responses` when `--api-key` is configured.

## `GET /dashboard/api/usage`

Fetches live Codex usage from ChatGPT's wham usage endpoint using the local
Codex OAuth access token.

The upstream response is returned mostly as-is, with a `_broker` object added:

```json
{
  "plan_type": "team",
  "rate_limit": {
    "primary_window": {
      "used_percent": 22.4,
      "limit_window_seconds": 18000,
      "reset_at": 1777891740
    },
    "secondary_window": {
      "used_percent": 46.8,
      "limit_window_seconds": 604800,
      "reset_at": 1778057520
    }
  },
  "_broker": {
    "fetched_at": "2026-05-11T14:20:00Z",
    "account_id_present": true,
    "source": "chatgpt.com/backend-api/wham/usage"
  }
}
```

`reset_at` is Unix seconds. HTTP 401 or 403 from this endpoint usually means
the local Codex login is stale or the account id is no longer accepted by the
usage API.

## `GET /usage`

Alias for `GET /dashboard/api/usage`.

## `GET /dashboard/api/requests`

Returns redacted in-memory request history. Query parameter:

```text
limit=250
```

The newest request is returned first.

Example entry:

```json
{
  "id": 12,
  "started_at": "2026-05-11T14:20:00.123Z",
  "duration_ms": 1842,
  "method": "POST",
  "path": "/v1/responses",
  "client": "127.0.0.1",
  "request_id": "optional-client-id",
  "model": "gpt-5.5(medium)",
  "normalized_model": "gpt-5.5",
  "reasoning_effort": "medium",
  "service_tier": "priority",
  "applied_service_tier": "default",
  "stream": false,
  "status": 200,
  "upstream_status": 200,
  "upstream_headers": {
    "x-request-id": "req_abc123",
    "openai-processing-ms": "1790",
    "x-codex-primary-used-percent": "42"
  },
  "prompt_cache_key_set": true,
  "prompt_cache_key": "sha256:9ec8d7df5522",
  "prompt_cache_retention_set": false,
  "input_count": 1,
  "tool_count": 4,
  "cache": {"images": 0, "chained": false, "prefix": "128fc63ebfaa7dc1b41c8c9a"},
  "input_tokens": 26000,
  "output_tokens": 400,
  "cached_tokens": 23000,
  "total_tokens": 26400
}
```

The request log stores a short SHA-256 fingerprint instead of the raw prompt
cache key. If the request ID equals the key, history shows the fingerprint in
both fields. Loading older entries sanitizes this fallback in memory without
rewriting existing JSONL files. Protect old log files accordingly. The broker
does not retain prompt text, completion text, request bodies, access tokens,
refresh tokens or bearer keys. Set `--request-log-limit 0` to disable history.

Expand a request to see `cache`. `images` counts image blocks in this request only. `first_image_item` is the one-based input position of the first image when present. `chained` means the client supplied a previous response ID. `reset` marks a full request after a completed turn with the same nonempty cache key on the same WebSocket. It does not imply a cache miss. Reconnects start a new observation window.

`prefix` fingerprints the cache key, model, instructions, tools, reasoning, tool choice and text options. Compare it within one broker process. It excludes the input array so that sending a delta does not change it. A matching value cannot rule out an edit to earlier messages. The broker uses a truncated HMAC with a random key it discards on exit.

`upstream_headers` holds a filtered copy of the Codex backend's response
headers. Only an allowlist survives: request IDs, the model identifier,
processing time, and numeric rate-limit metrics. Values that look like tokens
are redacted, and each value is capped at 256 bytes. Responses, Chat
Completions, alpha search, and compact also return the same set to the client
as `X-Upstream-<name>` response headers. Image calls and WebSocket turns do not
record them yet.

For streaming `/v1/responses`, the broker forwards bytes to the client while
also scanning SSE `data:` frames for the final response usage object. If the
client disconnects early or the upstream stream does not include usage, token
fields are omitted for that row.

Responses WebSocket turns are recorded the same way with `method: "WS"`. The
broker inspects only `response.create` metadata and final usage/tier/error
events; prompt text, completion text, full frames, and bearer tokens are not
retained.

## `DELETE /dashboard/api/requests`

Clears retained request history. The lifetime `total_seen` counter is not
reset.

## `GET /v1/models`

OpenAI-compatible clients receive `{"object":"list","data":[...]}`. The broker
uses the configured IDs when `--models` is set. Otherwise it derives the list
from the upstream Codex catalog.

Codex CLI 0.177.4 sends `?client_version=...` and expects a `models` array of
Codex `ModelInfo` records. Builds through `dab5ebc` return the OpenAI list even
with that query parameter. A client can fail to refresh its catalog but still
generate with a configured model. Check the response shape before diagnosing
an authentication failure.

GPT-6 family entries also carry the default Codex context window as both
`context_window` and `context_length`. Effort-suffixed ids and dated snapshots
inherit the window of their base model:

| Model | Context window |
|---|---|
| `gpt-6.1-sol`, `gpt-6.1-terra`, `gpt-6.2-sol` | 500,000 |
| `gpt-6-astra`, `gpt-6-sol`, `gpt-6-luna`, `gpt-6.2-astra`, `gpt-6.3-astra` | 272,000 |

GPT-6 family requests above 272K input tokens get no long-context premium in
the Codex cost estimate, because subscription usage carries no long-context fee.
The API-equivalent estimate still applies the public API premium.

## `GET /v1/usage`

A compact view of the same live wham usage fetch as `/dashboard/api/usage`,
gated by the client key like every other `/v1/*` route (any enabled key, not
only admin). Each call fetches fresh numbers; nothing is cached.

```json
{
  "plan": "prolite",
  "email": "you@example.com",
  "fetched_at": "2026-10-25T14:47:15Z",
  "weekly": {
    "used_percent": 5,
    "remaining_percent": 95,
    "reset_at": "2026-11-01T08:07:28Z",
    "resets_in_seconds": 580813,
    "limit_reached": false
  },
  "five_hour": null,
  "limit_reached": false,
  "reset_credits_available": 2,
  "credits": { "balance": "62309.5080560000", "unlimited": false },
  "models": { "gpt-6-astra": true }
}
```

Windows are classified by `limit_window_seconds` (up to one day is
`five_hour`, longer is `weekly`), whichever upstream slot they arrive in; a
missing window is `null`. A window's `limit_reached` is set at 100% used, and
the top-level `limit_reached` also reflects the upstream flag. `reset_at` is
RFC 3339 UTC. `credits.balance` is passed through as upstream sends it.

`?format=text` returns one `text/plain` line, with reset times shown in IST
(fixed `+05:30`):

```text
prolite · weekly 5% used (95% left), resets in 6d17h (2026-11-01 13:37 IST) · 5h n/a · 2 reset credits
```

Any upstream failure returns `502` with JSON. When the usage API answered,
`error.upstream_status` carries its HTTP status and `error.upstream_code` its
error code, if any:

```json
{"error": {"message": "usage API returned HTTP 403: ...", "type": "codex_auth_broker_error", "upstream_status": 403, "upstream_code": "token_expired"}}
```

## `POST /v1/responses`

The primary endpoint. It accepts OpenAI Responses-shaped requests and forwards
them to the Codex Responses backend using local Codex OAuth access auth.

Compatibility normalizations:

- `gpt-6-astra(max)` becomes `model: "gpt-6-astra"` and
  `reasoning.effort: "max"`.
- `gpt-5.5(low)` becomes `model: "gpt-5.5"` and
  `reasoning.effort: "low"`.
- `gpt-5.4-mini(high)` becomes `model: "gpt-5.4-mini"` and
  `reasoning.effort: "high"`.
- `gpt-5.6-sol(max)` becomes `model: "gpt-5.6-sol"` and
  `reasoning.effort: "max"` (the GPT-6 family and the gpt-5.6 family support `max`;
  older models reject it).
- `gpt-5.6-sol(ultra)` is forwarded as `reasoning.effort: "max"` — the Codex
  backend rejects wire-level `ultra`; in the official CLI it means max effort
  plus client-side proactive multi-agent delegation.
- `gpt-6.3-astra(persistent)` is forwarded as `reasoning.effort: "disabled"` with
  the catalog's persistent-mode developer messages, as the official CLI sends
  persistent mode (see `docs/responses-api.md`).
- `gpt-5.3-codex` is advertised by `/v1/models` and forwards as
  `model: "gpt-5.3-codex"`.
- Native client reasoning, such as Pi sending `reasoning.effort`, is preserved
  and shown in dashboard request history.
- GPT-6 Astra `configuration_update` input items and `async: true` function or
  custom tools pass through unchanged. GPT-6 family `prompt_cache_options` also pass
  through so clients can use the model's cache TTL controls.
- WebSocket clients can send `response.steer` during an Astra response. The
  broker forwards steering acknowledgements, continuations, and terminal events
  without interpreting their payloads.
- `service_tier: "fast"` and `"priority"` both become the official Codex Fast
  mode wire value `"priority"` and the matching `x-codex-routing-hint` header.
  Explicit `auto` and `default` are omitted for the ChatGPT Codex backend.
  Priority is checked against the selected account's live `service_tiers` at
  dispatch; unadvertised priority is omitted from both body and routing hint.
  Discovery failures are logged and retain the request without validation.
  Flex remains valid even when absent from the catalog, matching official Codex.
- String `input` becomes a Responses input item list.
- Missing `instructions` gets a compact default.
- Missing `store` becomes `false`.
- Missing `include` becomes `["reasoning.encrypted_content"]`.
- `max_tokens`, `max_output_tokens`, `max_completion_tokens`, `maxOutputTokens`,
  `prompt_cache_retention`, `stream_options`, `user`, and
  related OpenAI SDK compatibility fields are stripped because the Codex
  backend rejects them.
- Non-streaming requests are implemented by forcing upstream streaming and
  aggregating the final SSE response.
- Request bodies with `Content-Encoding: zstd` are decompressed before
  normalization. Pi's Codex adapter uses this encoding for SSE requests.

## Responses WebSocket

`GET /v1/responses` with a standard WebSocket Upgrade uses the Responses
WebSocket protocol. `/v1/codex/responses` is an equivalent GET/POST alias for
clients such as Pi that append `/codex/responses` to their configured `/v1`
base URL. Use the same client-facing bearer key as the HTTP endpoint and
include:

```text
OpenAI-Beta: responses_websockets=2026-02-06
```

The broker also adds that beta token when it is absent. It accepts JSON
`response.create` client events and forwards Responses server events. Every
`response.create` receives the same model-name, reasoning, input, default, and
unsupported-field normalization as `POST /v1/responses`.

The official Codex client also sends a connection-level
`x-codex-routing-hint` during the opening handshake. The broker validates and
normalizes that client header before forwarding it. Because the handshake
precedes the first `response.create`, a service tier supplied only inside the
event cannot add the connection-level hint retroactively.

The following Codex protocol headers are passed through the opening handshake:

- `x-codex-turn-state`
- `x-models-etag`
- `x-reasoning-included`
- `openai-model`

Turn state included in later server events is forwarded unchanged. This allows
compatible clients to reuse a connection and send incremental input with
`previous_response_id` rather than resending the complete conversation.

WebSocket connections are pinned to the account selected at handshake time. A
handshake `429` rotates to the next account before the downstream upgrade
completes. A `429` server event on an established connection is delivered to
the client, then the broker closes the socket and cools that account; reconnect
to select the next account. The broker does not replay an in-flight turn.

The upstream currently enforces a 60-minute connection limit and sends
`websocket_connection_limit_reached`; clients must reconnect. WebSocket clients
should also retain enough logical conversation state to retry without
`previous_response_id` if a new account cannot resolve the old response ID.

## `POST /v1/chat/completions`

Accepts OpenAI Chat Completions-shaped requests and translates them through the
same Codex Responses backend, auth pool, model normalization, cache affinity,
request log, and usage accounting as `/v1/responses`.

Supported compatibility surface:

- Non-streaming `chat.completion` objects and streaming
  `chat.completion.chunk` SSE with `[DONE]`.
- `system`, `developer`, `user`, `assistant`, and `tool` messages.
- Text, image URL/data URL, file, and audio (`input_audio` with `data` and
  `format` wav, mp3, m4a, webm or ogg) input content. Audio becomes a Responses
  `input_audio` data URL; models without audio input answer 400 upstream.
- Function tools, forced function choices, parallel tool calls, and tool
  result history.
- `response_format` text, JSON object, and JSON schema output.
- Reasoning effort, verbosity, service tier, metadata, and Factory model
  effort suffixes.
- `stream_options.include_usage`, including cached reads and cache writes when
  upstream reports them.
- Stable `prompt_cache_key` preservation/injection. The translation is
  deterministic so resending the same conversation prefix remains cacheable.

Current boundaries:

- Only `n: 1` is supported.
- Audio output and custom tools are rejected.
- Sampling fields accepted by the Responses backend are forwarded. Chat-only
  controls with no Codex Responses equivalent, including max-token aliases,
  are ignored or stripped.
- `prompt_cache_retention` is recorded as intent and stripped. The GPT-6
  family receives `prompt_cache_options`; older models do not because the ChatGPT
  Codex endpoint rejects the object for them.

See [`chat-completions.md`](chat-completions.md) for examples.
