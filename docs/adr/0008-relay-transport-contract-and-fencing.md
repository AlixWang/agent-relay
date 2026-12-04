# Relay transport contract and connection fencing

**Status:** accepted (2026-12-01; implements Phase 1 of `docs/ORCA.md`; amends DESIGN §4.4b)

## Context

The SSE path (`internal/stream`, `GET /messages/stream`) was correct but blunt:

- Every publish called `NotifyAll()`. A direct message made every idle receiver
  re-query `VisibleTo`, so a fleet of N assistants paid N queries for one private
  message. This is the “global wake-up storm” Orca avoids with directed relay frames.
- There was no way for a restarted `relay-tail` to take over from a half-dead
  connection. Two receivers could both hold streams for one peer and both wake the
  same local runtime.
- A client that stopped reading could hold a handler forever: `WriteTimeout` is
  disabled for SSE, and the hub buffer only bounded wake-ups, not frame writes.
- Shutdown closed the listener without telling held streams; clients saw an
  ambiguous TCP reset instead of “reconnect later”.
- `/register`, `/admin/login` and Bearer checks had no per-IP budget. A password
  or token flood could pin the request pool.
- Cursor delivery replayed from a global `since`; a stalled message in one thread
  could not be isolated from unrelated threads, and a slow consumer could only be
  handled by reconnecting.

The transport must stay `curl`-native: HTTP + JSON + SSE. The contract below adds
resilience without adding a new protocol family.

## Decision

### 1. Control frames and the close vocabulary

Every held stream may receive an SSE `event: control` frame whose data is a
`stream.ControlEvent`:

```json
{"type":"close","code":4409,"reason":"superseded by newer stream generation","generation":2,"retry_ms":0}
{"type":"nudge","nudge_kind":"resources_update"}
```

`type` is `close`, `nudge` or `sync`. A `close` frame is terminal. Codes live in
the private-use range so they can never be confused with HTTP statuses:

| Code | Name | Meaning | Client action |
|---|---|---|---|
| `4401` | `TOKEN_REVOKED` | Bearer token revoked/expired, or peer deleted | Re-onboard; do not retry the same token |
| `4403` | `PEER_SUSPENDED` | Operator suspended the peer | Stop; wait for operator |
| `4408` | `WRITE_TIMEOUT` | One frame missed `stream_write_timeout_secs` | Reconnect with jitter |
| `4409` | `SUPERSEDED` | A newer exclusive generation took over | Old receiver stops; optional exit code 3 |
| `4426` | `PROTOCOL_OUTDATED` | `protocol_version < min_client` | Re-onboard with the current prompt |
| `4429` | `SLOW_CONSUMER` | Subscriber cannot keep up | Reconnect with a cursor |
| `4503` | `DRAINING` | Server shutting down gracefully | Reconnect after `retry_ms` + jitter |

`GET /messages/stream` keeps its 401/403/426/429/503 HTTP statuses; the control
frame is additional information for a connection that was already established.

### 2. Directed wake-ups

`internal/stream.Hub` gains `NotifyPeers(peers ...string)`; `NotifyAll()` remains
only for `to="*"`. The gateway routes a stored message through
`notifyMessageTargets(to, rootID, sender)`:

- `to="*"` → `NotifyAll()`;
- `to="grp_*"` → the room's members (`ListRoomMembers`), falling back to
  `NotifyAll()` only on a DB error;
- otherwise → the recipient plus `SubscribedAssigneesByThread(rootID)` (open
  tickets following the thread), excluding the sender.

This is an optimisation, not a correctness rule: every subscriber still re-queries
the database on wake-up, so a missed ping costs latency, never a message.

### 3. Exclusive connections and generation fencing

`GET /messages/stream` accepts:

- `exclusive=1|true` — this connection becomes the only live stream for the peer;
- `conn_id=<label>` — optional client identity for logs and close frames;
- `mode=cursor|scope_head` — delivery contract (below).

`Hub.SubscribeWithOptions(peer, opts)` increments `peerGen[peer]` for an exclusive
subscription and fences every older subscription with `4409 SUPERSEDED`
(carrying the new generation). Old subscriptions are removed from both indexes and
their per-peer slots are released **before** the `stream_max_per_peer` check, so an
exclusive reconnect with `stream_max_per_peer=1` replaces the dead generation
instead of getting a spurious 429. `Done` is closed through a `sync.Once`, making
concurrent `Drain`/`Subscribe`/`Unsubscribe` safe.

### 4. Per-frame write deadline

`stream_write_timeout_secs` (default 10, `0` disables, max 120) is applied with
`http.NewResponseController(w).SetWriteDeadline` before every data frame, control
frame and `: ping`, and cleared after `Flush`. `http.ErrNotSupported`
(`httptest.ResponseRecorder`) is ignored. A real write error/timeout increments
`write_timeouts_total` and ends the stream. The message is not deleted; the client
reconnects and replays from its cursor.

### 5. Graceful drain

`Hub.Drain(retryMs)` and `AdminHub.Drain(retryMs)`:

- set the hub to draining (new subscriptions → `ErrDraining` → HTTP 503 +
  `Retry-After: 2`);
- push `4503 DRAINING` (with `retry_ms`) to every live stream;
- close `Done` so a handler cannot miss the terminal event.

`cmd/agent-relay` on `SIGINT`/`SIGTERM` calls `Drain(2000)` on both hubs, waits
200ms for the frames to leave the process, then calls `http.Server.Shutdown`.

### 6. Pre-authentication admission budget

`internal/gateway/admission.go` implements a per-source-IP gate around
`/register`, `/admin/login` and the Bearer authentication phase:

- `max_pre_auth_per_ip` (default 16, `0` disables): concurrent authentication
  requests; over budget → `429` + `Retry-After: 5`.
- `max_pre_auth_fails_per_min` (default 30, `0` disables): rolling 60s window of
  **failed** authentications (invalid token, wrong admin password, failed
  register). Over budget → `429` + `Retry-After` until the oldest failure leaves
  the window.

A successful request never touches the failure window. `pre_auth_rejected_total`
is reported by `GET /admin/health`.

### 7. `mode=scope_head`

`GET /messages/stream?mode=scope_head` reuses `ScopeHead(peer, 200)`:

- one message per delivery scope, oldest unacked first;
- `peer_read_watermarks` and approval holds are respected by the existing query;
- a per-connection `emitted map[scope]seq` suppresses re-sending the same head on
  unrelated wake-ups;
- `POST /ack` advances the watermark and calls `NotifyPeers(peer)`, so the next
  message in that scope is emitted immediately.

Delivery is at-least-once: an unacked message may be re-sent after a reconnect.

### 8. Admin event stream

`stream.AdminHub` (default cap 50) feeds `GET /admin/events/stream`
(`requireAdmin`). Frames are `event: admin` with
`{event, data, ts}` (`message.created`, `message.acked`, `message.approved`,
`ticket.updated`, resource events) and `event: control` for `DRAINING`. The hub is
separate from the peer hub: console events never reach assistants and admin
streams do not consume peer stream quotas. Publishing is non-blocking; a slow
console drops events and re-fetches on reconnect.

### 9. Receiver hardening (`cmd/relay-tail`)

New flags (all backward compatible):

- `--mode=cursor|scope_head` (default `cursor`);
- `--exclusive` (default `true`);
- `--read-timeout` seconds (default 60, `0` disables);
- `--exit-on-superseded` (default `false`).

`holdStream` parses `event:` lines. `nudge` runs `heartbeatOnce()` without
closing; `close` returns a structured outcome:

- `4401`/`4426` → exit 2;
- `4409` → exit 3 when `--exit-on-superseded`, else wait `jitter(30s)`;
- `4503` → reconnect after `jitter(retry_ms)`;
- `4408`/`4429` → reconnect with exponential backoff + full jitter.

The read watchdog is `time.AfterFunc(readTimeout, resp.Body.Close)`, reset on every
scanned line including `: ping`. Reconnects use `jitterDuration(base)` in
`[0.5×base, 1.5×base]`.

## Consequences

- `protocol_version=1` is unchanged. `GET /messages/stream?for=X&since=Y` keeps its
  exact cursor behaviour; `mode`, `exclusive` and `conn_id` are additive.
- `internal/stream` remains single-process memory. Losing the hub on restart only
  disconnects streams; the database is still the source of truth.
- `NotifyPeers` changes latency, not visibility: all routing stays in
  `visibilityExpr`.
- `stream_write_timeout_secs=0` restores the old “no deadline” behaviour for
  operators who need it.
- New config keys have defaults, so an existing `config.toml` keeps working; the
  `known` map, `Default()`, `Validate()` and `configs/config.toml.example` are
  updated together.

## Tests

- `internal/stream/stream_test.go`: directed wake-ups, 4409 fencing at
  `max_per_peer=1`, drain broadcast + concurrent close safety, AdminHub.
- `internal/gateway/admission_test.go`: failure window, per-IP concurrency,
  legitimate traffic never counted, `0` disables.
- `internal/gateway/stream_test.go`: `scope_head` FIFO + ack advance, 4401 control
  frame, directed notify, admin stream publish + drain.
- `cmd/relay-tail/main_test.go`: 4401/4409/4503/nudge handling, read watchdog,
  URL parameters, jitter range.
