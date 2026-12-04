# Multi-agent orchestration and assignment fencing

**Status:** accepted for Phase 2–4 (2026-12-04; implemented on `feat/orca-arch-upgrade`); Phase 5 is observability/docs only

## Context

Phase 1 fixed the transport. The remaining Orca-inspired gaps are in the work
model:

1. **No DAG.** Every `kind=task` is an independent Ticket. A task that logically
   depends on two others can be delivered immediately, and the operator has no way
   to say “wait until these are done”.
2. **Static recipient authority.** `internal/guard/guard.go` decides who may send
   `status`/`result`/`permission_*` for a thread from the opening task's
   `Recipient` (`task.Recipient`). After `POST /admin/tickets/{id}/reassign`, the
   old assignee is still treated as the owner and the new assignee is not: the
   authority is inverted. `ticket_assignments` already records pending/running/
   ended rows, but the guard does not consult the latest live generation.
3. **No failure circuit.** The existing fuse bounds message volume and age per
   thread. It does not answer “this same piece of work has failed three times;
   stop reassigning it automatically”.
4. **No delegation-depth guard.** A peer can delegate A→B→C→… indefinitely.
5. **Presence is binary.** `online` is `now-last_seen < timeout`. A silent timeout
   is indistinguishable from a crashed executor, and the system has no explicit
   “evidence is insufficient” state. Blind re-dispatch after a timeout is how work
   gets executed twice.
6. **Approval does not pause leases.** A ticket can sit in `requires_approval`
   until its assignment lease expires, then look abandoned even though the only
   blocker is the human decision.
7. **Error receipts are prose.** `{ok:false,error:"..."}` is fine for a human with
   `curl`, but an LLM cannot reliably decide “retry, reassign, or escalate” from a
   sentence. Orca's relay contract returns a machine-readable receipt with an
   explicit next action.
8. **Retries can duplicate effects.** There is no idempotency key for a write that
   was committed but whose response was lost.

This ADR records the Phase 2–4 contracts. It is deliberately additive: the message
table stays the only write model, and every new state must be replayable from
messages or an explicit operator command.

## Decision

### 1. Run + Task DAG (Phase 2)

A Ticket becomes the projection of a **Run**: the opening task is the run's
identity (Ticket id = opening task seq, unchanged), and tasks that belong to it
are DAG nodes.

Schema (both `internal/store/schema.sql` and `migrations/001_init.sql`):

```sql
CREATE TABLE runs (
  id          TEXT PRIMARY KEY,
  objective   TEXT NOT NULL DEFAULT '',
  coordinator TEXT NOT NULL,
  status      TEXT NOT NULL DEFAULT 'active', -- active|completed|failed|cancelled
  max_depth   INTEGER NOT NULL DEFAULT 4,
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  ended_at    INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE ticket_deps (
  ticket_id            INTEGER NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
  depends_on_ticket_id INTEGER NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
  condition            TEXT NOT NULL DEFAULT 'succeeded', -- succeeded|settled
  created_at           INTEGER NOT NULL,
  PRIMARY KEY (ticket_id, depends_on_ticket_id)
);

-- messages gains: run_id, parent_task_id, depends_on_json,
--   assignment_id, fence_epoch, delivery_gate, workspace_hint
-- tickets gains: run_id, parent_ticket_id, depth, deps_state,
--   consecutive_failures, circuit_broken, reopen_count, workspace_hint
-- ticket_assignments gains: attempt_no, fence_epoch, outcome,
--   lease_paused_at, last_heartbeat_at, start_seq
```

Rules:

- A task created with `depends_on: [<ticket ids>]` is stored with
  `messages.delivery_gate='deps_waiting'` and `tickets.deps_state='waiting_deps'`.
  It is not visible to `VisibleTo`/`ScopeHead` and cannot be acked until every
  dependency satisfies its edge condition.
- Dependency completion is evaluated in the projector (`internal/work`), which
  flips `deps_waiting → ready` and calls `OnTaskUnblocked` (directed SSE wake +
  admin event + Muse warm wake) after the transaction commits. A cancelled/failed
  dependency flips to `dep_failed` / `person/dep_failed`; the task is never
  auto-delivered.
- Cycle detection runs on edge insertion (`cyclic_dependency` rejection); the
  guard bounds DAG size with `max_dag_nodes` / `max_dag_edges`.
- The console shows the DAG; the agent-facing view stays `GET /tickets`.
- A blocked task is still a Ticket: it can be inspected, reassigned, or cancelled.

Non-goal: no external workflow engine, no server-side scheduler, no LLM judgment
of “ready”.

### 2. Assignment generations and authority (Phase 3)

`ticket_assignments` carries `attempt_no` and `fence_epoch` (both monotonic per
ticket, first generation = 1), plus `outcome`. The latest row with
`status != 'ended'` is the only authoritative owner of a Ticket; `id`,
`attempt_no` and `fence_epoch` are all checked when a client supplies them.

The guard changes from “compare against the opening task's `Recipient`” to:

```text
authority(ticket, peer) :=
    latest assignment a where a.ticket_id = ticket.id and a.status != 'ended'
    and a.assignee = peer
```

Every handshake (`status`, `result`, `permission_request`, `permission_decision`)
carries the ticket id (already derivable from `in_reply_to`/thread). If the peer
is not the latest live assignee:

- the write is rejected with `409 assignment_fenced`;
- a third party (never a prior assignee) gets `403 permission_not_authorized`;
- the old assignee's write never mutates the Ticket.

`ReassignTicket` stays a single transaction and bumps the generation by ending the
old row and inserting a new one. `EnsureAssignment` is idempotent for the current
assignee and never re-arms an expired/abandoned lease. `ClaimTicket` only admits
an unassigned pool ticket or the peer's own pending generation; `RenewAssignment`
requires the exact live generation; `AbandonAssignment` ends it as `abandoned`.
`ExpireAssignmentLeasesWithTickets` skips paused leases and counts one failure per
expired generation.

This fixes the authority inversion without changing the message wire shape: the
fields already exist; only the server-side predicate changes.

### 3. Consecutive-failure circuit breaker (Phase 3)

`tickets` gains:

```sql
consecutive_failures INTEGER NOT NULL DEFAULT 0;
circuit_broken       INTEGER NOT NULL DEFAULT 0;
```

Rules:

- A `status=failed` (or an abandon/expired lease) from the current generation
  increments the counter exactly once (`ticket_assignments.outcome=''` guard).
- `status=ready`, a working signal (`started`/`progress`/`resumed`), or a
  successful `result` resets `consecutive_failures` to zero.
- Reassignment **preserves** `consecutive_failures`; that is what lets
  `max_dispatch_failures` trip the circuit across executor generations.
  Reassignment never clears a tripped circuit.
- Only `POST /admin/tickets/{id}/reopen` resets a tripped circuit.
- `ticket_assignments.start_seq` records the message-log position at which a
  generation began. The projector ignores older status/result rows when
  deriving the stage for generations after the first, so Reopen/Reassign cannot
  be immediately re-closed by history (including same-second failures).
- `max_dispatch_failures` (default 3) sets `circuit_broken=1`,
  `stage='person/circuit_broken'`, ends the assignment with
  `ended_reason='circuit_broken'`, and notifies the operator. Automatic
  re-dispatch stops; only `POST /admin/tickets/{id}/reopen` clears it.
- The existing thread fuse is unchanged. Fuse = “too many messages”; circuit =
  “the same work keeps failing”.

### 4. Delegation-depth guard (Phase 3)

`tickets` gains:

```sql
parent_ticket_id INTEGER NOT NULL DEFAULT 0;
depth            INTEGER NOT NULL DEFAULT 0;
```

A task created from an existing Ticket inherits `parent.depth + 1`.
`max_delegation_depth` (config, default 4) and `runs.max_depth` bound it. Over the limit:

- the send is rejected with `409 delegation_depth_exceeded`;
- the receipt says `next_steps: ["escalate_to_human"]`;
- the parent Ticket is not modified.

Depth is part of the Ticket projection and is visible in the console, so an
operator can see a runaway delegation chain before it reaches the limit.

### 5. Tri-state liveness (Phase 3)

Replace the binary online/offline overlay with:

```text
liveness = live | exited | unverifiable
```

- `live`: presence is fresh, or the assignment lease is valid and the peer has
  recent heartbeat/ack evidence.
- `exited`: the executor reported a terminal status (`done`, `cancelled`,
  `dropped`) or the assignment ended explicitly.
- `unverifiable`: presence/lease evidence is stale and there is no terminal
  status. This is **not** “dead”.

Rules:

- `unverifiable` pauses the lease (no expiry-driven reassignment), shows an
  operator warning, and may trigger a nudge/heartbeat probe.
- **Never auto-reassign on `unverifiable`.** Reassignment requires an operator or
  an explicit new assignment.
- A late `result` from an `unverifiable` executor is accepted if its assignment is
  still the latest live generation; otherwise it is `assignment_fenced`.
- `GET /tickets` and `/admin/attention` expose the tri-state value; the old
  `online` boolean remains as a derived convenience field for compatibility.

### 6. Decision Gate and lease pause (Phase 4 ✅)

Promote the existing message-level `requires_approval` hold to a Ticket-level
gate:

```text
-- tickets gains:
decision_gate        TEXT NOT NULL DEFAULT 'none', -- none|pending|approved|rejected
decision_reason      TEXT NOT NULL DEFAULT '',
decision_requested_by TEXT NOT NULL DEFAULT '',
decision_decided_by  TEXT NOT NULL DEFAULT '',
decision_decided_at  INTEGER NOT NULL DEFAULT 0
```

Rules:

- While `pending`, `ticket_assignments.lease_paused_at` freezes the clock;
  `ResumeAssignmentLease` adds the paused interval back to `lease_expires_at`.
- Approval resumes the lease with the remaining duration; rejection ends the
  assignment with `ended_reason='decision_rejected'` and keeps the evidence.
- The gate is per Ticket, not per message. A message-level hold remains valid for
  one-off approvals; the Ticket gate is for work that cannot start at all.
- `GET /admin/attention` puts `pending` gates in the `person/approval` bucket,
  which already exists.
- The store pauses/resumes the lease inside the same transaction as the gate
  transition. A projector refresh sees `decision_gate='pending'` and must not
  resume it; a rejected gate is terminal and keeps
  `ended_reason='decision_rejected'`.
- The gate is operator-only to change; agents can request it but never approve
  their own work. `POST /tickets/{id}/decision-gate` accepts an assignee,
  requester, or run coordinator; `POST /admin/tickets/{id}/decision-gate` is the
  only approve/reject path.

### 7. Structured rejection receipts and `next_action` (Phase 4 ✅)

Every 4xx/409 response gains an additive envelope (existing `ok`/`error` fields
stay):

```json
{
  "ok": false,
  "error": "assignment_fenced: ticket 42 is owned by dave (generation 7)",
  "code": "assignment_fenced",
  "effects_applied": false,
  "retryable": false,
  "next_steps": ["stop_writing", "escalate_to_human"],
  "next_action": "escalate",
  "data": {"ticket_id": 42, "current_assignee": "dave", "generation": 7}
}
```

- `code` is stable and machine-readable.
- `effects_applied` says whether any state was committed. `false` means a retry is
  safe; `true` means the caller must reconcile before retrying.
- `retryable` is a boolean; `next_steps` is an ordered list of actions.
- `next_action` is the single recommended action for an LLM:
  `retry`, `wait`, `reassign`, `re_onboard`, `escalate`, `stop`.
- `data` carries structured context (never secret plaintext).

The mapping is centralized in the gateway (`sendRejection` and the new
`writeReceipt` helper), not duplicated per handler.

### 8. Safe idempotent replay (Phase 4 ✅)

Write endpoints accept `Idempotency-Key` (and keep the existing message `id` as a
fallback). The server stores:

```sql
CREATE TABLE idempotency_keys (
  actor       TEXT NOT NULL,
  key         TEXT NOT NULL,
  body_hash   TEXT NOT NULL,
  status_code INTEGER NOT NULL,
  response    TEXT NOT NULL,
  created_at  INTEGER NOT NULL,
  PRIMARY KEY (actor, key)
);
```

Rules:

- The key is scoped to the authenticated actor. A different actor with the same
  key is a different request.
- The body hash must match. A key hit with a different body is `409
  idempotency_conflict` (never replay someone else's result).
- A replay returns the original status/body and adds `X-Idempotency-Replay: 1`.
- Only 2xx responses are stored; 429/5xx are never replayed.
- Concurrent in-flight calls for the same `(actor, key)` are serialized by a
  ref-counted per-key mutex. The row is written immediately after the handler
  returns 2xx; the message `id` UNIQUE constraint remains the last line of
  defence.
- Supported routes: `POST /messages`, `/runs`, `/runs/{id}/cancel`,
  `/admin/runs`, `/admin/runs/{id}/cancel`, ticket claim/renew/abandon/deps/
  decision-gate, and admin ticket reassign/abandon/reopen/deps/decision-gate.
- Retention follows `message_ttl_days` (`idempotency_keys_pruned` stat).

## Invariants

1. **Messages remain the only write model.** Tickets, DAG edges, assignments and
   gates are projections/commands that can be rebuilt or audited.
2. **No automatic re-dispatch without evidence.** `unverifiable` never triggers a
   reassignment.
3. **One authoritative generation.** Only the latest non-ended assignment may
   mutate a Ticket.
4. **Deterministic gates.** DAG readiness, depth, circuit and authority are
   SQL/Go predicates; no LLM call is on the critical path.
5. **Additive protocol.** New fields are optional; `protocol_version=1` clients
   keep working. A client that ignores `next_action` still sees `error`.
6. **Single binary.** No new daemon; the projector/worker runs in-process.

## Failure modes

| Failure | Behaviour |
|---|---|
| Dependency cancelled | `dep_failed` / `person/dep_failed`; notify assignee; no auto-delivery |
| DAG cycle | Reject edge with `dag_cycle`; existing graph unchanged |
| Stale generation writes | `409 assignment_fenced`; no mutation |
| Three failures | `circuit_broken`; assignment ended; operator notified |
| Delegation too deep | `409 delegation_depth_exceeded`; parent unchanged |
| Silent executor | `unverifiable`; lease paused; operator probe; no reassignment |
| Approval pending past lease | Lease paused; no expiry-driven reassignment |
| Idempotency key reused with new body | `409 idempotency_conflict` |
| Replay after commit | Original response + `X-Idempotency-Replay: 1` |

## Consequences

- Phase 2 adds two tables/columns; Phase 3–4 add columns and one table. All schema
  changes go to both `schema.sql` and `migrations/001_init.sql`.
- `guard.go` changes are security-sensitive: the old static `task.Recipient` check
  must be removed only together with the generation predicate and its tests.
- Prompt text is unaffected until Phase 4's receipt fields are documented for
  clients; if prompt text changes, `PromptVersion` and the distribution test must
  be updated in the same change.
- `client_update` (`receiver_rev`) only changes if `cmd/relay-tail` changes; Phase
  2–4 are server-side and should not nudge receivers unless the transport changes.
- The console needs new views (DAG, liveness, circuit, gate) but the agent API
  stays `GET /tickets`, `POST /messages`, `POST /ack`.

## References

- `docs/ORCA.md` (adoption matrix and Phase 0–5 roadmap)
- ADR-0001 (work items as projection)
- ADR-0008 (relay transport contract)
- `internal/guard/guard.go`, `internal/store/assignments.go`,
  `internal/work/projector.go`
