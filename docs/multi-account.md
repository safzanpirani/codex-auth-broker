# Multi-Account Failover

Pool several Codex logins so the broker rotates past an account that has hit a
rolling usage limit instead of stalling until the window resets.

Codex enforces two rolling windows — roughly a 5-hour bucket and a weekly
bucket. When either is exhausted the backend returns `429`. A single-account
broker can do nothing but wait; a pool moves the next request to a fresh
account and keeps serving.

## Setup

### 1. Log in each account into its own `CODEX_HOME`

Each account is an ordinary Codex login stored in a separate home directory, so
the logins never overwrite each other. `codex login` will not create the
directory for you — make it first.

```bash
# Account 1 — the default home
CODEX_HOME=~/.codex   codex login
CODEX_HOME=~/.codex   codex login status

# Account 2 — a different Codex account
mkdir -p ~/.codex-2
CODEX_HOME=~/.codex-2 codex login
CODEX_HOME=~/.codex-2 codex login status
```

On a headless box, use the device-code flow so no localhost callback is needed:

```bash
CODEX_HOME=~/.codex-2 codex login --device-auth
```

Confirm the accounts are actually different (a common mistake is logging the
same account in twice):

```bash
for f in ~/.codex/auth.json ~/.codex-2/auth.json; do
  python3 -c "import json;print('$f',json.load(open('$f'))['tokens']['account_id'])"
done
```

The `account_id` values must differ.

### 2. Run the broker against the pool

```bash
./codex-auth-broker serve --auth-files ~/.codex/auth.json,~/.codex-2/auth.json
```

or via the environment (equivalent):

```bash
CODEX_AUTH_FILES=~/.codex/auth.json,~/.codex-2/auth.json ./codex-auth-broker serve
```

`--auth-files` overrides `--auth-file`. With a single entry it behaves exactly
like `--auth-file`, so single-account setups need no change. Duplicate paths,
including aliases that resolve to the same file, are rejected. List order is
the failover order.

### Systemd `EnvironmentFile` pattern

So adding an account is one line and one restart — no unit edit, no
`daemon-reload` — keep the pool in an optional env file the unit reads:

```ini
[Service]
EnvironmentFile=-/home/USER/codex-auth-broker.env
ExecStart=/usr/local/bin/codex-auth-broker serve --listen 127.0.0.1:8317 --auth-file /home/USER/.codex/auth.json
```

The leading `-` makes the file optional, so single-account works with no env
file present. To pool accounts:

```bash
printf 'CODEX_AUTH_FILES=/home/USER/.codex/auth.json,/home/USER/.codex-2/auth.json\n' \
  > ~/codex-auth-broker.env
sudo systemctl restart codex-auth-broker
```

`CODEX_AUTH_FILES` (set in the env file) overrides the `--auth-file` in
`ExecStart`, so you never touch the unit to add or remove an account.

## How it behaves

**Sticky selection.** Requests stay on the active account so its backend prompt
cache stays warm. The broker only moves off an account when that account returns
`429`.

**Rotation.** On a `429` the account is benched until its window resets and the
same request is retried on the next available account. The client sees no error
— just a slightly slower response for the one request that triggered the
rotation.

For Responses WebSockets, the selected account remains pinned for the socket's
lifetime. A `429` opening handshake rotates transparently. If an established
socket receives a `429` server event, the broker forwards the event, benches
that account, and closes the socket so the client's reconnect selects another
account. It does not replay the in-flight `response.create` across accounts,
because response IDs and turn state may not be portable between accounts.

GPT-Live call creation and native compaction also rotate after an explicit
`429`; transport failures are never replayed. A created voice call and its
control WebSocket remain pinned to the account that created the call, even
when that account subsequently enters cooldown. Reconnecting the control
socket cannot move the call to another account. Create a new WebRTC call to
select an available account. See [Subscription capabilities](capabilities.md).

**Cooldown deadline.** The bench time prefers an explicit reset from the `429`,
in this order:

1. `Retry-After` header (delta seconds or an HTTP date).
2. A rate-limit reset header (`x-codex-*-reset-after-seconds`,
   `x-ratelimit-reset*`).
3. A machine-readable body field whose key contains `reset` / `retry` /
   `resets_in` / `resets_at` / `cooldown` — numbers are read as epoch seconds if
   large, otherwise as a delta; strings are also parsed as RFC3339 timestamps.

If none is present, it falls back on the response wording: a body mentioning a
weekly limit → 7 days, a usage or 5-hour limit → 5 hours, anything else → 60
seconds. Every value is clamped to `[30s, 8d]`.

**All accounts cooling down.** The broker returns `429` to the client with a
`Retry-After` header pointing at the soonest reset across the pool, capped at
`probeInterval` (5 minutes) so a client is never parked past the next probe.

**Probing out of a stale cooldown.** A cooldown is a prediction about upstream,
not a fact, and a bad one is expensive: a single misread weekly reset would
bench the pool for days after the limit cleared. So `pick` falls back to a probe
when nothing is available — every `probeInterval`, one request is allowed
through to the account whose slot is due. A non-error response clears that
account's cooldown outright; another `429` re-cools it and reserves the next
slot. Requests arriving between probes still fail locally in microseconds, so
upstream never sees more than one probe per interval per account.

**Auth errors.** If an account's token refresh fails, it is benched briefly
(2 minutes) and the pool rotates past it, so one broken login does not take the
broker down.

**Early token rejection.** When upstream answers `401` and the body blames the
token (for example `token_expired` while the JWT `exp` is still days away), the
broker force-refreshes that account's token once, writes the new `auth.json` the
same way a normal refresh does, and replays the request once on the same
account. Concurrent requests that hit the same `401` share that one refresh.
After the token endpoint answers (new tokens or an OAuth rejection such as
`refresh_token_reused`) the account gets no further forced refresh for 5
minutes; after a transport error, timeout or 5xx, only for 15 seconds. The token
exchange is not abandoned when the client disconnects, so a rotated refresh
token is never lost. If the token is still rejected, the account is benched for
the auth-error cooldown (2 minutes) and the request moves to the next account;
the client gets the `401` only when no account is left. A single-account broker
is not benched and relays the `401`. A `401` that names another problem is
relayed without a refresh.

## Observability

`/healthz` reports aggregate pool availability without exposing account
labels, account IDs, or cooldown reasons:

```json
{
  "status": "ok",
  "accounts_total": 2,
  "accounts_available": 1
}
```

`doctor` validates every login at once:

```bash
./codex-auth-broker doctor --auth-files ~/.codex/auth.json,~/.codex-2/auth.json
```

```json
{
  "status": "ok",
  "accounts_total": 2,
  "accounts": [
    {"auth_file": "~/.codex/auth.json",   "status": "ok", "expires_at": "..."},
    {"auth_file": "~/.codex-2/auth.json", "status": "ok", "expires_at": "..."}
  ]
}
```

Overall status is `degraded` if any account fails to load; the per-account
`status`/`error` fields say which. Tokens are never printed.

Each rotation logs one line:

```text
codex account .codex-2 hit rate limit window=5h source=retry-after cooling_until=2026-07-09T15:30:00Z; rotating (1/2)
```

`window` is a coarse label (`weekly` / `5h` / `windowed` / `short`); `source` is
where the reset came from (`retry-after`, `header:<name>`, `body:<field>`, or
`default`). The first time an account actually hits a limit, check this line: if
`source=default` the `429` carried no machine-readable reset and the fallback
guess was used. The log records `cooling_until`, `window`, and `source`; it does
not record the raw response body.

## Troubleshooting

- **Both accounts report the same `account_id`.** You logged the same Codex
  account into both homes. Re-run `codex login` in the second `CODEX_HOME` and
  pick a different account.
- **`CODEX_HOME points to "..." but that path does not exist`.** `codex login`
  does not create the home directory. `mkdir -p` it first.
- **An account never rotates back in.** An account becomes eligible once its
  cooldown passes. Selection remains sticky on the active account until another
  rotation is needed. Check `/healthz` for aggregate `accounts_available` and
  the rotation log for that account's `cooling_until`, `window`, and `source`.
  If the deadline looks far too long, the reset may have been misparsed.
- **All accounts cooling down at once.** Expected when every account's window is
  exhausted. The `Retry-After` on the `429` tells you when the first one frees
  up. Add another account to widen the pool.

## Ownership note

The broker refreshes each account's token in place and is the sole owner of all
of them. Do not run a second broker (or the Codex CLI in normal use) against an
`auth.json` that a pooled broker owns, or the two will fight over refresh-token
rotation.

Pooling multiple accounts to extend usage limits is account-multiplexing that
OpenAI's terms discourage. This is an operational feature; use it within the
terms that apply to you.
