# R3 console approval card — round-2 Codex review fix report (2026-11-28)

- Repo: `/home/hatch/workspace/agent-relay-work`
- Branch: `feature/console-approval-card` (new commit on top of `89de745`; no merge/tag/deploy)
- Review: `~/workspace/codex/r3-review-fix-2026-11-28.md` (round 2)
- Scope: 3 new Highs + 3 new Mediums + the 5 open round-1 partials. The old
  Low (duplicate confirmation dialogs, `muse.js`) remains deferred and was not
  touched.
- Result: all 11 scoped items fixed. No production access, no real
  `allow_once`/`deny`, no probe calls. Every test uses fake sessions or the
  loopback musetest Noise server.

> **Write-path note:** `/home/hatch/workspace` is mounted read-only outside
> this repo in the session sandbox (`touch` returns `Read-only file system`),
> so the requested path
> `~/workspace/relay-console-approval-card-fix2-2026-11-28.md` cannot be
> written. This report is at the repo root under the same name, committed with
> the fix.

## 1. Per-finding changes

### NEW HIGH 1 — stale round ownership at decision dispatch

**Fixed.** `chatApprovalTarget` no longer snapshots the round id sets or the
ambiguity flag at admission. It still pins the transport session and resolved
session id. Association is recomputed:

- before the expensive dispatch path (`chat_approvals.go:1132`), and
- authoritatively from the live job under `job.mu` and the final gate
  (`associationLocked`, `chat_approvals.go:952`, called at
  `chat_approvals.go:1180`).

A user message recorded by a history poll during the list fetch now sets
`roundAmbiguous`, and the final association returns `unassociated`
(`403 approval_unassociated`) with zero POSTs.

Test: `TestChatApprovalDecisionRejectsRoundAmbiguityDuringFetch`
(`chat_approvals_test.go:1256`) blocks the list fetch, calls
`noteRoundEvents` with a second `message.user`, and asserts zero POSTs.

### NEW HIGH 2 — peer deletion / retention pruning bypass the dispatch lock

**Fixed.** Both deletion transactions now share the approval gate:

- Gateway admin delete routes through `Service.CoordinatePeerDeletion`
  (`gateway.go:1366`); the delete callback (including the `muse_accounts`
  delete in `store/submissions.go`) runs while holding `approvalGate` for
  writing. On success it bumps the account generation, clears the card
  snapshot and synchronously invalidates the account's jobs before releasing
  the gate (`chat_approvals.go:1489`, `1656`).
- Retention pruning goes through `Policy.PeerPruner`
  (`retention.go:28-32,97-101`), wired in `main.go:471` to
  `Service.PrunePeers` (`chat_approvals.go:1525`). `PrunePeers` lists the
  accounts the store prune will remove (`ListMuseAccountsForPeerPrune`,
  `store/muse.go:140`), cancels their reads, bumps their generations, runs the
  normal `st.PrunePeers` (it is never skipped), then clears/invalidate before
  unlocking.
- `Revoke`, `Reauthorize`, and peer rebind/account disable in `Update` use the
  same generation bump + synchronous local invalidation.

Tests:

- `TestChatApprovalDecisionRejectsPeerDeletionDuringFetch`
  (`chat_approvals_test.go:1320`): decision blocked in its fetch, coordinated
  peer delete commits, account is gone, job canceled, snapshot empty, zero
  POSTs.
- `TestChatApprovalPrunePeersInvalidatesAdmittedDecision`
  (`chat_approvals_test.go:1365`): the real prune still deletes the stale peer
  (`n=1`), and the admitted decision cannot POST afterwards.
- `TestMuseApprovalDecisionRejectedAfterPeerDeletion`
  (`gateway/muse_approvals_test.go:308`) exercises the admin DELETE route over
  the loopback Noise server; `decideCalls == 0`.
- `TestPeerPrunerHookPerformsAndReportsPrune` (`retention_test.go:583`)
  proves the hook still performs and reports the prune.

### NEW HIGH 3 — a new grant could authorise work admitted under an old grant

**Fixed.** Added an in-memory per-account authorization generation
(`Service.approvalGen`, `muse.go:279-286`):

- Captured at decision admission together with the account row under the read
  gate (`chat_approvals.go:1055-1060`), required to match at the final dispatch
  gate (`1151-1155`), and passed to the confirmer for publication validation.
- Captured at read admission (`beginApprovalRead`,
  `chat_approvals.go:803`) and required to match before list publication
  (`publishApprovalViews`, `chat_approvals.go:729`) and confirmer publication.
- Bumped on grant and revoke (`SetApprovalAccess`), reauthorize, peer
  rebind/account disable (`Update`), account revoke, peer delete and prune.
- Identity changes now invalidate old jobs synchronously
  (`invalidateChatsForAccountLocked`, `chat_approvals.go:1656`); the existing
  upstream-cancel pass stays asynchronous because it performs network I/O.

Tests:

- `TestChatApprovalDecisionRejectsRegrantDuringFetch`
  (`chat_approvals_test.go:1286`): revoke+grant during a blocked fetch returns
  `409 approval_access_changed`, zero POSTs.
- `TestChatApprovalReadDoesNotPublishStaleGrantAfterRegrant`
  (`chat_approvals_test.go:1717`): refresh and poll reads admitted under an old
  grant do not publish after revoke+regrant.

### NEW MEDIUM 1 — expired-card path repopulated revoked/frozen snapshots

**Fixed.** The early `markApprovalExpired` call before the gate was removed.
The expired projection is now written only from inside the final gate, after
the access/target/waiting checks, via
`publishApprovalExpiredLocked` (`chat_approvals.go:1911`) and
`publishApprovalViewIfWaiting` (same job-lock critical section as the status
check). Poll and conflict-refresh publication use
`setApprovalsIfWaiting` (`chat_approvals.go:1797`), so a publication that races
cancellation/completion is dropped instead of writing a card onto a finished
job.

Test: `TestChatApprovalExpiredDoesNotRepublishAfterRevokeOrTerminal`
(`chat_approvals_test.go:1408`) covers a revoke during the fetch and a job
ending during the fetch; the snapshot stays empty in both cases.
`TestChatApprovalExpiredIsReadOnlyAndRejected` still covers the valid case
where the expired card is shown.

### NEW MEDIUM 2 — confirmation could miss the first continuation event

**Fixed.** The continuation baseline is captured synchronously while `job.mu`
is held at dispatch (`confirmerBase := job.LastSeq`,
`chat_approvals.go:1213-1216`) and passed to
`startApprovalConfirmer`/`confirmApprovalDecision`. It is no longer read inside
the goroutine. A history poll recording the first post-decision event during
the POST or before the goroutine starts can no longer move the baseline.

Test: `TestChatApprovalConfirmerCapturesBaselineSynchronously`
(`chat_approvals_test.go:1472`) uses the unexported
`approvalConfirmerStartHook` (nil in production) to move `LastSeq` after the
capture and before the goroutine; the card must become `confirmed`.

### NEW MEDIUM 3 — expired cards accumulated past the 100-card limit

**Fixed.** `setApprovalsLocked` (`chat_approvals.go:1826`) now:

- preserves only locally meaningful decision states
  (`submitted/confirmed/unconfirmed/conflict/failed`);
- drops `expired`, `pending` and empty cards that vanished upstream;
- caps the merged snapshot at `chatApprovalMaxItems` (100), including the
  preserved records.

`upsertApprovalViewLocked` also enforces the cap (evicting an expired record
first) so a late decision response cannot grow the snapshot.

Test: `TestChatApprovalMergedSnapshotDropsExpiredAndRespectsLimit`
(`chat_approvals_test.go:1525`).

### PARTIAL HIGH 2 remainder — revocation/regrant + deletion coordination

**Closed** by NEW HIGH 2 + NEW HIGH 3: generation bumping, synchronous local
invalidation, the gateway deletion seam, the retention hook, and the
before-release snapshot/job invalidation. No separate code path was needed.

### PARTIAL HIGH 3 remainder — job check vs. start of the wire write

**Fixed.** `DecideApproval` now takes `job.mu` for the final cancel/terminal/
session/waiting check, the round association, the eligibility and expiry
checks, and the `approval_deciding` audit (`chat_approvals.go:1169-1220`). The
lock is released by a write-start hook inside the transport:

- `probeDecideOnSessionNotify` guarantees the hook runs exactly once
  (`chat_probe.go:110`);
- the live session implements `serviceCallNotify`; the Noise writer calls the
  hook immediately after the encrypted frame has been handed to the WebSocket
  and before the response is awaited
  (`noise_transport.go:402`, `chat_conn.go`, `chat_live.go`).

Cancellation (`stopChat`), completion (`finish`) and session replacement all
use `job.mu`, so none can commit between the final check and the POST start.
The hook is optional; fakes that do not implement it fall back to releasing
just before the session call. Production `Open` only returns
`liveChatSession`, which implements it.

Test: `TestChatApprovalDecisionSerializesFinalCheckWithWriteStart`
(`chat_approvals_test.go:1597`) holds the fake inside the write hook, starts
`CancelChat`, asserts it blocks until the write starts, and then asserts exactly
one POST.

### PARTIAL MEDIUM 2 remainder — expiry during audit / cached card countdown

**Fixed.**

- Expiry is re-checked at wire dispatch, under `job.mu`, both immediately
  before and immediately after the deciding audit
  (`chat_approvals.go:1189-1212`); an approval that expires during the audit is
  rejected without a POST.
- `approvalViewsLocked` (`chat_approvals.go:1876`) applies the upstream
  timestamp when serving a cached snapshot, using the job's service clock
  (`ChatJob.nowFn`), so a stale pending card is served as read-only `expired`
  before the next poll.
- `muse.js` adds `museApprovalCardExpired` (`muse.js:912`); the live countdown
  tick disables buttons on an expired cached card, and the click handler
  re-checks expiry both before and after the confirmation dialog.

Tests: `TestChatApprovalCachedViewAppliesExpiry`
(`chat_approvals_test.go:1574`) and the JS assertions for
`museApprovalCardExpired` in `_muse-approval-card.test.mjs`.

### PARTIAL MEDIUM 4 remainder — Noise writer wait / deadline / history window

**Fixed, narrowly scoped to approval traffic.**

- `noiseConn.writeMu` is now a `ctxMutex` with `Lock()` (unchanged blocking
  behavior) and `LockContext(ctx)` (`noise_transport.go:120`).
- `sendServiceFrameWithServiceContext`/`...Notify` acquire the writer with the
  caller's context and check `ctx.Err()` before `encryptFrame`, so a timed-out
  call never advances the Noise send nonce (`noise_transport.go:402`).
- Only sentinel `serviceCall` (approval list/decide/probe) and the bounded
  confirmation history read (`HistoryWithin`) use the context-aware path.
  Ordinary chat send/history/cancel and `sendServiceFrame` keep the historical
  blocking mutex path.
- The confirmation history derives its deadline from the same absolute
  confirmation deadline, capped by the ordinary history timeout
  (`chat_approvals.go:1443`).

Tests: `TestNoiseContextAwareWriterHonorsDeadline`,
`TestNoiseContextAwareWriterChecksDeadlineBeforeCipher`, and
`TestNoiseOrdinaryWriterStillBlocks` (`noise_ctxwrite_test.go`), plus
`TestChatApprovalConfirmerHistoryUsesAbsoluteDeadline`
(`chat_approvals_test.go:1660`).

### PARTIAL MEDIUM 5 remainder — read admission vs. revocation

**Fixed.**

- Every approval list/history read is registered before the grant check
  (`beginApprovalRead`, `chat_approvals.go:803`). Identity changes cancel the
  registered reads before waiting for the write gate
  (`cancelApprovalReadsForAccount`, `chat_approvals.go:846`).
- The context-aware transport write checks cancellation after acquiring the
  writer and before encrypting/sending, so a poll queued while enabled does
  not start a real GET after revocation returns.
- Publication re-validates the grant generation under the read gate and writes
  the snapshot atomically with the job-state check; a stale read declines to
  publish (and does not clear a newer snapshot).

Covered by `TestChatApprovalReadDoesNotPublishStaleGrantAfterRegrant`
(refresh + poll), `TestChatApprovalRefreshDoesNotPublishAfterRevocation`,
`TestChatApprovalConfirmerStopsFetchingAfterRevocation`, and the new
generation/deletion tests above.

### Deferred

The old Low (duplicate confirmation dialogs, `muse.js:1160` region) remains
deferred per the user instruction; no click/dialog code in that path was
changed. (The only UI edits are the expiry backstop and the new error-code
text.)

## 2. Verification

Environment: Go `/home/hatch/sdk/go/bin/go`; default `GOCACHE` rejected by the
sandbox, so `GOCACHE=$PWD/.gocache` was used (does not change semantics).

```text
gofmt -l <all changed/new .go files>                    # empty
GOCACHE=$PWD/.gocache go vet ./...                      # exit 0
GOCACHE=$PWD/.gocache go build ./...                    # exit 0
GOCACHE=$PWD/.gocache go test ./... -count=1            # all packages ok
make test-ui-js                                         # 10/10 test files ok
git diff --check                                        # exit 0
```

Additional:

```text
go test -race ./internal/muse/ -run 'TestChatApproval|TestNoiseContext|TestNoiseOrdinary'
# ok
go test -race ./internal/gateway/ -run 'TestMuseApproval|TestMuseChatMutatingProbe'
# ok
go test ./internal/muse/ -run '<all new round-2 tests>' -count=5
# ok (5 consecutive runs)
go test ./internal/gateway/ -run TestMuseApprovalDecisionRejectedAfterPeerDeletion -count=5
# ok
```

The known time-sensitive `internal/muse` flake did not occur: the full
`./...` suite passed twice (`test-full-1.log`, `test-full-2.log` in
`.gocache/`), including the first run after the changes.

All tests use fake sessions or the loopback musetest Noise server. No
production host, probe, token, cookie or real approval was touched.

## 3. Design decisions and open questions

1. **In-memory generation (no DB column).** Chosen as the review suggested:
   in-flight work does not survive a restart, so a persisted generation would
   add migration cost without a security benefit. The counter is per account
   and is bumped only after the identity/switch write succeeds.
2. **Reads do not hold the read gate across the network fetch.** Holding it
   would let a slow list call block revocation (the round-1 test explicitly
   requires revoke not to wait on an in-flight read). Instead reads are
   registered, canceled by the identity change, and validated by generation at
   publication; the context-aware writer refuses to send after cancellation.
3. **Approval revocation does not cancel the whole dialogue.** It bumps the
   generation, cancels outstanding approval reads and clears snapshots, but
   leaves the chat job running so a switch toggle does not kill an unrelated
   conversation. Identity changes (reauthorize, peer rebind, account delete,
   peer delete/prune, account revoke) do invalidate jobs synchronously.
4. **Deletion/revocation can wait for an in-flight dispatch.** The gate write
   waits for a decision that is already in its final check + POST. This is the
   same deliberate trade-off as the round-1 fix (up to the upstream timeout,
   ~20s); it is what guarantees "no POST after the delete/revoke returns".
5. **Write-start hook is optional.** The exact wire-write serialization relies
   on `liveChatSession` implementing `serviceCallNotify`. Production only
   constructs that type; test doubles fall back to releasing before the
   session call. If a future session implementation is added, it must implement
   the optional interface to preserve this property.
6. **Retention hook wiring.** `retention.Policy.PeerPruner` is set in
   `cmd/agent-relay/main.go`, the only production retention caller. A test or
   embedder constructing `retention.New` without the hook keeps the old
   store-only prune; the Muse service is then not in the process.
7. **New error code.** A decision rejected because the grant changed returns
   `409 approval_access_changed` (UI text added). Clients that do not know the
   code still get the generic error path.
8. **Client clock vs. server clock.** The JS live-expiry backstop uses the
   browser clock for immediate button disabling; the server's `s.now()` remains
   authoritative for rejection and the cached-view projection.

## 4. Constraints

- No merge, tag, deploy, `ssh`, or production access.
- No real `allow_once`/`deny`, no probe calls to production, no credential
  reads.
- The commit is a new commit on `feature/console-approval-card` on top of
  `89de745`.
