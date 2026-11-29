# Codex reset scheduler

The broker can schedule a one-time redemption of a specific ChatGPT Codex
rate-limit reset credit. It is off by default. To enable it, add
`--reset-scheduler` to `serve` or set `CODEX_AUTH_BROKER_RESET_SCHEDULER=1`.
Both `--auth-file` and `--auth-files` pools are supported.

**Run only one scheduler per ChatGPT account.** Enable it only on the broker
that owns that account's tokens. Stop any standalone scheduler for the same
accounts first. Two schedulers can send duplicate redemption attempts.

The broker stores active schedules, unexpired dispatch markers, the newest
200 terminal schedules, and the last 500 events in `reset-schedules.json`
beside the first auth file. Set `--reset-state-file` to use a different path.
Keep that file private: it contains the full account and credit IDs, but no
OAuth tokens. Keep the same state file when restarting or moving the broker.
The broker holds an exclusive `<state-file>.lock` while running. This prevents
another broker from opening the same state file; it does not coordinate
independent files or standalone schedulers.

## Dashboard

Open `/dashboard` and find **Resets**. Credits show their local expiry time and
a countdown. Choose **Redeem 15 min before expiry**, edit the offset, or choose
**Custom time**. Confirm the exact target and time before arming. Unattempted
schedules can be moved or cancelled. The panel shows recent results and any
failure reason.

The regular usage display shows the Codex credit balance when the upstream
provides it, even if the scheduler is off. This balance is separate from reset
credit inventory. The Resets panel also shows the upstream count usable now;
that count does not prevent scheduling a credit for a future time.

## API

All routes return `404` when the scheduler is off. They use the dashboard's
admin authentication: send `Authorization: Bearer <admin key>` when keys are
configured, or use the browser's dashboard cookie. Every `POST` also requires
`X-Reset-Scheduler: dashboard-v1`. Send JSON as `application/json`; timestamps
must be RFC 3339, including a timezone.

| Method and path | Request | Success |
| --- | --- | --- |
| `GET /dashboard/api/resets` | — | `200` with `enabled`, `accounts`, `schedules`, `events` |
| `POST /dashboard/api/resets/schedules` | `credit_id`, `expires_at`, and one of `offset_minutes` or `scheduled_for` | `201` with `{ "schedule": … }` |
| `POST /dashboard/api/resets/schedules/{id}/cancel` | No body needed | `200` with `{ "schedule": … }` |
| `POST /dashboard/api/resets/schedules/{id}/reschedule` | `scheduled_for` | `200` with `{ "schedule": … }` |

An account row contains its opaque `account_handle`, a display-only
`account_id_hint` (last six ID characters), `plan_type`, `available_count`,
inventory `credits`, and `rate_limit` usage
windows. Each inventory entry gives the ID, status, expiry, and title and plan
support when reported upstream. `codex_credits` contains upstream balance data
when available (a numeric `balance`, flags, and approximate message ranges).
The optional `rate_limit_reset_credits` summary contains `available_count`
and `applicable_available_count` when reported. Unavailable upstream data is
reported per account without hiding stored schedules. Events are newest first.

For example, the following schedules an exact inventory credit 15 minutes
before expiry. Include the `account_handle` returned by GET when the broker
uses a pool. A single-account broker accepts requests without a handle.

```json
{
  "credit_id": "example-reset-credit",
  "expires_at": "2030-01-01T12:00:00Z",
  "account_handle": "0123456789abcdef0123456789abcdef",
  "offset_minutes": 15
}
```

The credit must still be available, supported by the account's plan, and match
its live expiry. The schedule must be in the future and more than 30 seconds
before expiry. Offsets range from 1 to 1440 minutes. A credit can have one
active schedule per account. Duplicate schedules and attempts to move or
cancel a schedule after processing starts return `409`.

## Redemption and restart behavior

A schedule starts `armed`. Before every consume POST, the broker saves the
attempt count and dispatch marker with the original credit and redemption
request IDs. HTTP 2xx, timeouts, connection errors, and HTTP 5xx never trigger
another POST. Only a fully read HTTP 4xx response can make a retry eligible.
For a 401, the response must also indicate a rejected token; the broker
refreshes it only if another attempt fits. Other 401 responses fail without
refreshing or retrying.

An eligible retry must be before expiry, after backoff, and backed by fresh
inventory confirming that the exact credit is still available and has not
started redeeming. There are at most three POSTs, all with the same request
body. When there is no safe retry, the broker verifies the outcome from inventory
until the exact credit disappears (`redeemed`) or expires (`failed`, outcome
unknown). Another schedule for that credit is blocked until expiry. If the
credit was already redeeming elsewhere at dispatch time, the schedule fails
without sending consume.

An overdue `armed` schedule runs when the broker comes back if the credit has
not expired. The event log records the delay. If the credit expired before the
broker could begin, the schedule is `missed`. A dispatch interrupted by a
restart is checked against inventory without replay. A `cancelled` schedule
never runs. Upstream calls are sequential: a slow pooled account can delay
another account's scheduled redemption.
