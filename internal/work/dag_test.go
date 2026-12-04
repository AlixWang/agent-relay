package work

import (
	"context"
	"strconv"
	"testing"

	"github.com/AlixWang/agent-relay/internal/stages"
	"github.com/AlixWang/agent-relay/internal/store"
)

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func mustTicket(t *testing.T, s *Service, id int64) *TicketView {
	t.Helper()
	v, err := s.Get(id)
	if err != nil {
		t.Fatalf("get ticket %d: %v", id, err)
	}
	if v == nil {
		t.Fatalf("ticket %d missing", id)
	}
	return v
}

func visibleIDs(t *testing.T, st store.Store, peer string) map[string]bool {
	t.Helper()
	msgs, err := st.VisibleTo(peer, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, m := range msgs {
		out[m.ID] = true
	}
	return out
}

func TestDAGFanOutFanInUnlocksAfterAllDeps(t *testing.T) {
	st, s := workFixture(t)
	ctx := context.Background()
	if err := st.CreateRun(&store.Run{ID: "run-1", Coordinator: "a", Status: "active",
		MaxDepth: 4, CreatedAt: 1000, UpdatedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	up1 := insert(t, st, &store.Message{ID: "up1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/up1", RunID: "run-1", Payload: "upstream one with real content", CreatedAt: 1000})
	up2 := insert(t, st, &store.Message{ID: "up2", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/up2", RunID: "run-1", Payload: "upstream two with real content", CreatedAt: 1000})
	down := insert(t, st, &store.Message{ID: "down", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/down", RunID: "run-1", DeliveryGate: "deps_waiting",
		DependsOnJSON: `[` + itoa(up1) + `,` + itoa(up2) + `]`,
		Payload:       "downstream waits for both upstream tickets", CreatedAt: 1000})

	var unblocked []int64
	s.OnTaskUnblocked = func(ticketID int64, assignee, threadRoot string) {
		unblocked = append(unblocked, ticketID)
		if assignee != "b" || threadRoot != "a/down" {
			t.Fatalf("unlock callback: id=%d assignee=%q root=%q", ticketID, assignee, threadRoot)
		}
	}
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	dt := mustTicket(t, s, down)
	if dt.DepsState != "waiting_deps" || dt.Stage != stages.WaitingDeps {
		t.Fatalf("downstream before deps: %+v", dt)
	}
	if len(dt.Deps) != 2 {
		t.Fatalf("deps = %+v", dt.Deps)
	}
	if vis := visibleIDs(t, st, "b"); vis["down"] {
		t.Fatalf("gated downstream is visible: %+v", vis)
	}
	if head, err := st.ScopeHead("b", 50); err != nil {
		t.Fatal(err)
	} else {
		for _, m := range head {
			if m.ID == "down" {
				t.Fatal("scope_head delivered a gated downstream task")
			}
		}
	}

	// First upstream completes: still gated.
	insert(t, st, &store.Message{ID: "r1", Sender: "b", Recipient: "a", Kind: "result",
		InReplyTo: "up1", RootID: "a/up1", Payload: "upstream one is done", CreatedAt: 1010})
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(unblocked) != 0 {
		t.Fatalf("unlocked before all deps: %v", unblocked)
	}
	if dt = mustTicket(t, s, down); dt.DepsState != "waiting_deps" {
		t.Fatalf("downstream after one dep: %+v", dt)
	}

	// Second upstream completes: the gate opens and the callback fires.
	insert(t, st, &store.Message{ID: "r2", Sender: "b", Recipient: "a", Kind: "result",
		InReplyTo: "up2", RootID: "a/up2", Payload: "upstream two is done", CreatedAt: 1020})
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(unblocked) != 1 || unblocked[0] != down {
		t.Fatalf("unlock callback: %v", unblocked)
	}
	dt = mustTicket(t, s, down)
	if dt.DepsState != "ready" || dt.Stage != stages.Queued {
		t.Fatalf("downstream after unlock: %+v", dt)
	}
	msg, _ := st.GetBySeq(down)
	if msg == nil || msg.DeliveryGate != "" {
		t.Fatalf("message gate not cleared: %+v", msg)
	}
	if vis := visibleIDs(t, st, "b"); !vis["down"] {
		t.Fatalf("unlocked downstream still invisible: %+v", vis)
	}

	// A full rebuild must reconstruct the DAG and keep the opened state.
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	dt = mustTicket(t, s, down)
	if dt.DepsState != "ready" || len(dt.Deps) != 2 {
		t.Fatalf("rebuild lost DAG: %+v", dt)
	}
}

func TestDAGUpstreamFailurePropagates(t *testing.T) {
	st, s := workFixture(t)
	ctx := context.Background()
	up := insert(t, st, &store.Message{ID: "up", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/up", Payload: "upstream task with real content", CreatedAt: 1000})
	down := insert(t, st, &store.Message{ID: "down", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/down", DeliveryGate: "deps_waiting", DependsOnJSON: `[` + itoa(up) + `]`,
		Payload: "downstream succeeds only if upstream succeeds", CreatedAt: 1000})
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	// Task sender cancels the upstream.
	insert(t, st, &store.Message{ID: "cancel", Sender: "a", Recipient: "b", Kind: "status",
		InReplyTo: "up", RootID: "a/up", Status: "cancelled",
		Payload: "upstream is cancelled by the requester", CreatedAt: 1010})
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	dt := mustTicket(t, s, down)
	if dt.DepsState != "dep_failed" || dt.Stage != stages.PersonDepFailed {
		t.Fatalf("downstream after failed upstream: %+v", dt)
	}
	msg, _ := st.GetBySeq(down)
	if msg == nil || msg.DeliveryGate != "deps_failed" {
		t.Fatalf("message gate = %+v", msg)
	}
	if vis := visibleIDs(t, st, "b"); vis["down"] {
		t.Fatalf("dep_failed downstream is visible: %+v", vis)
	}
}

func TestDAGSettledConditionAcceptsCancelledUpstream(t *testing.T) {
	st, s := workFixture(t)
	ctx := context.Background()
	up := insert(t, st, &store.Message{ID: "up", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/up", Payload: "upstream task with real content", CreatedAt: 1000})
	down := insert(t, st, &store.Message{ID: "down", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/down", DeliveryGate: "deps_waiting", DependsOnJSON: `[` + itoa(up) + `]`,
		Payload: "downstream only needs the upstream to settle", CreatedAt: 1000})
	// Pre-create the ticket edge with condition=settled; ensureTicket's
	// ON CONFLICT DO NOTHING preserves it during Rebuild.
	if err := st.CreateTicket(&store.Ticket{ID: up, ThreadRoot: "a/up", Requester: "a",
		Assignee: "b", State: "open", Stage: stages.Working, CreatedAt: 1000, UpdatedAt: 1000, LastSeq: up}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTicket(&store.Ticket{ID: down, ThreadRoot: "a/down", Requester: "a",
		Assignee: "b", State: "open", Stage: stages.WaitingDeps, DepsState: "waiting_deps",
		CreatedAt: 1000, UpdatedAt: 1000, LastSeq: down}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddTicketDeps(down, []store.TicketDep{{TicketID: down, DependsOnTicketID: up,
		Condition: "settled", CreatedAt: 1000}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	insert(t, st, &store.Message{ID: "cancel", Sender: "a", Recipient: "b", Kind: "status",
		InReplyTo: "up", RootID: "a/up", Status: "cancelled",
		Payload: "upstream cancelled, settled condition is satisfied", CreatedAt: 1010})
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	dt := mustTicket(t, s, down)
	if dt.DepsState != "ready" || dt.Stage != stages.Queued {
		t.Fatalf("settled downstream: %+v", dt)
	}
}

func TestDecisionGatePausesAndResumesLease(t *testing.T) {
	st, s := workFixture(t)
	now := int64(1000)
	s.now = func() int64 { return now }
	ctx := context.Background()
	task := insert(t, st, &store.Message{ID: "t1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t1", Payload: "task needing a remote permission", CreatedAt: now})
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(task, "b", 100); err != nil {
		t.Fatal(err)
	}
	a, _ := st.LatestAssignment(task)
	if a == nil || a.LeaseExpiresAt != 1100 {
		t.Fatalf("claimed assignment: %+v", a)
	}
	if _, err := st.InsertMessageWithPermission(&store.Message{
		ID: "pr1", Sender: "b", Recipient: "a", Kind: "permission_request",
		InReplyTo: "t1", RootID: "a/t1", Payload: "please approve the command",
		CreatedAt: now, Op: "shell.exec", Target: "/tmp/x", Detail: "list",
		ExpiresAt: now + 600,
	}, &store.PermissionRequest{RequestID: "pr1", Thread: "a/t1", Requester: "b",
		Approver: "a", Status: "pending", CreatedAt: now, ExpiresAt: now + 600}); err != nil {
		t.Fatal(err)
	}
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	a, _ = st.LatestAssignment(task)
	if a == nil || a.LeasePausedAt != now {
		t.Fatalf("lease not paused: %+v", a)
	}
	// Resolve the gate 30 seconds later; the lease must be extended by 30.
	now = 1030
	if _, err := st.DecidePermission(&store.Message{ID: "pd1", Sender: "a", Recipient: "b",
		Kind: "permission_decision", InReplyTo: "pr1", RootID: "a/t1",
		Payload: "approved", CreatedAt: now, Decision: "allow"}, "pr1", "allow", now); err != nil {
		t.Fatal(err)
	}
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	a, _ = st.LatestAssignment(task)
	if a == nil || a.LeasePausedAt != 0 {
		t.Fatalf("lease not resumed: %+v", a)
	}
	if a.LeaseExpiresAt != 1130 {
		t.Fatalf("lease expiry = %d, want 1130", a.LeaseExpiresAt)
	}
}

func TestCircuitBreakerIdempotentAndReopen(t *testing.T) {
	st, s := workFixture(t)
	now := int64(1000)
	s.now = func() int64 { return now }
	ctx := context.Background()
	task := insert(t, st, &store.Message{ID: "t1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t1", Payload: "task that will fail repeatedly", CreatedAt: now})
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	first, _ := st.LatestAssignment(task)
	if first == nil {
		t.Fatal("no initial assignment")
	}
	// The same generation's outcome is recorded once only.
	if tripped, err := st.RecordTicketFailure(task, first.ID, "failed", 3, now); err != nil || tripped {
		t.Fatalf("first failure: tripped=%v err=%v", tripped, err)
	}
	if tripped, err := st.RecordTicketFailure(task, first.ID, "failed", 3, now); err != nil || tripped {
		t.Fatalf("duplicate failure: tripped=%v err=%v", tripped, err)
	}
	if tk, _ := st.GetTicket(task); tk.ConsecutiveFailures != 1 {
		t.Fatalf("duplicate failure counted: %+v", tk)
	}
	// Two more generations reach the threshold.
	second, err := st.ReassignTicket(store.AssignmentCommand{TicketID: task, Assignee: "b", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if tripped, _ := st.RecordTicketFailure(task, second.ID, "failed", 3, now); tripped {
		t.Fatal("tripped at 2/3")
	}
	third, err := st.ReassignTicket(store.AssignmentCommand{TicketID: task, Assignee: "b", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if tripped, err := st.RecordTicketFailure(task, third.ID, "failed", 3, now); err != nil || !tripped {
		t.Fatalf("third failure: tripped=%v err=%v", tripped, err)
	}
	tk, _ := st.GetTicket(task)
	if !tk.CircuitBroken || tk.Stage != stages.PersonCircuitBroken {
		t.Fatalf("circuit not broken: %+v", tk)
	}
	if err := s.refresh(task); err != nil {
		t.Fatal(err)
	}
	if v := mustTicket(t, s, task); v.Stage != stages.PersonCircuitBroken || v.Liveness != "exited" {
		t.Fatalf("circuit view: %+v", v)
	}
	// Reassign is refused; Reopen resets the counter and starts a new generation.
	if _, err := s.Reassign(task, "b", 60); err != ErrCircuitBroken {
		t.Fatalf("reassign circuit: %v", err)
	}
	v, err := s.Reopen(task, "b", 60)
	if err != nil {
		t.Fatal(err)
	}
	if v.CircuitBroken || v.ConsecutiveFailures != 0 || v.ReopenCount != 1 {
		t.Fatalf("reopen view: %+v", v)
	}
	if v.Assignment == nil || v.Assignment.AttemptNo <= third.AttemptNo || v.Assignment.FenceEpoch <= third.FenceEpoch {
		t.Fatalf("reopen generation: %+v (previous %+v)", v.Assignment, third)
	}
}

func TestLivenessMatrix(t *testing.T) {
	st, s := workFixture(t)
	now := int64(1000)
	s.now = func() int64 { return now }
	s.SetLivePeersFunc(func() map[string]bool { return map[string]bool{"b": true} })
	// Live: open, running, lease valid, peer present.
	liveID := insert(t, st, &store.Message{ID: "live", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/live", Payload: "live ticket with real content", CreatedAt: now})
	// Unverifiable: open, running, lease valid, but no presence evidence.
	unkID := insert(t, st, &store.Message{ID: "unk", Sender: "a", Recipient: "c", Kind: "task",
		RootID: "a/unk", Payload: "unverifiable ticket with real content", CreatedAt: now})
	// Exited: done ticket.
	doneID := insert(t, st, &store.Message{ID: "done", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/done", Payload: "finished ticket with real content", CreatedAt: now})
	// Waiting deps is exited (no executor yet).
	waitID := insert(t, st, &store.Message{ID: "wait", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/wait", DeliveryGate: "deps_waiting", DependsOnJSON: `[` + itoa(liveID) + `]`,
		Payload: "waiting ticket with real content", CreatedAt: now})
	if err := s.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimTicket(liveID, "b", 100, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReassignTicket(store.AssignmentCommand{TicketID: unkID, Assignee: "c", Now: now}); err != nil {
		t.Fatal(err)
	}
	// Complete the done ticket.
	insert(t, st, &store.Message{ID: "rdone", Sender: "b", Recipient: "a", Kind: "result",
		InReplyTo: "done", RootID: "a/done", Payload: "done result", CreatedAt: now + 1})
	if err := s.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	views, _, err := s.List(store.TicketFilter{}, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[int64]*TicketView{}
	for _, v := range views {
		byID[v.ID] = v
	}
	if got := byID[liveID]; got == nil || got.Liveness != "live" {
		t.Fatalf("live: %+v", got)
	}
	if got := byID[unkID]; got == nil || got.Liveness != "unverifiable" {
		t.Fatalf("unverifiable: %+v", got)
	}
	if got := byID[doneID]; got == nil || got.Liveness != "exited" {
		t.Fatalf("exited: %+v", got)
	}
	if got := byID[waitID]; got == nil || got.Liveness != "exited" || got.LivenessReason != "waiting_deps" {
		t.Fatalf("waiting_deps: %+v", got)
	}
}

func TestAddDepRejectsCycle(t *testing.T) {
	st, s := workFixture(t)
	ctx := context.Background()
	t1 := insert(t, st, &store.Message{ID: "t1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t1", Payload: "first ticket with real content", CreatedAt: 1000})
	t2 := insert(t, st, &store.Message{ID: "t2", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t2", Payload: "second ticket with real content", CreatedAt: 1000})
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDep(t1, t2, "succeeded"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDep(t2, t1, "succeeded"); err == nil {
		t.Fatal("expected cyclic_dependency")
	}
}

// The failed-status path must count once per generation, trip at the
// threshold, and not re-count the old failure after an operator Reopen.
func TestFailureStatusCircuitAndReopenDoesNotRecount(t *testing.T) {
	st, s := workFixture(t)
	now := int64(1000)
	s.now = func() int64 { return now }
	ctx := context.Background()
	task := insert(t, st, &store.Message{ID: "t1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t1", Payload: "task that fails three times", CreatedAt: now})
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(task, "b", 60); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		now += 10
		insert(t, st, &store.Message{ID: "f" + string(rune('1'+i)), Sender: "b", Recipient: "a",
			Kind: "status", Status: "failed", InReplyTo: "t1", RootID: "a/t1",
			Payload: "the current attempt failed", CreatedAt: now})
		if err := s.Pass(ctx); err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			if _, err := s.Reassign(task, "b", 60); err != nil {
				t.Fatal(err)
			}
		}
	}
	tk, _ := st.GetTicket(task)
	if !tk.CircuitBroken || tk.ConsecutiveFailures != 3 || tk.Stage != stages.PersonCircuitBroken {
		t.Fatalf("circuit: %+v", tk)
	}
	// A refresh while circuit-broken must not add a fourth failure.
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if tk, _ = st.GetTicket(task); tk.ConsecutiveFailures != 3 {
		t.Fatalf("refresh recounted: %+v", tk)
	}
	// Reopen resets the counter; the old failed status is not re-counted.
	now += 10
	v, err := s.Reopen(task, "b", 60)
	if err != nil {
		t.Fatal(err)
	}
	if v.CircuitBroken || v.ConsecutiveFailures != 0 {
		t.Fatalf("reopen: %+v", v)
	}
}

func TestSuccessfulSignalResetsFailureCounter(t *testing.T) {
	st, s := workFixture(t)
	now := int64(1000)
	s.now = func() int64 { return now }
	ctx := context.Background()
	task := insert(t, st, &store.Message{ID: "t1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t1", Payload: "task that recovers after a failure", CreatedAt: now})
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(task, "b", 60); err != nil {
		t.Fatal(err)
	}
	now += 10
	insert(t, st, &store.Message{ID: "f1", Sender: "b", Recipient: "a", Kind: "status",
		Status: "failed", InReplyTo: "t1", RootID: "a/t1",
		Payload: "the first attempt failed", CreatedAt: now})
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if tk, _ := st.GetTicket(task); tk.ConsecutiveFailures != 1 {
		t.Fatalf("failure count: %+v", tk)
	}
	now += 10
	insert(t, st, &store.Message{ID: "r1", Sender: "b", Recipient: "a", Kind: "status",
		Status: "ready", InReplyTo: "t1", RootID: "a/t1",
		Payload: "the retry is ready for review", CreatedAt: now})
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if tk, _ := st.GetTicket(task); tk.ConsecutiveFailures != 0 {
		t.Fatalf("failure counter not reset: %+v", tk)
	}
	// A later failure in the same generation counts again after the reset.
	now += 10
	insert(t, st, &store.Message{ID: "f2", Sender: "b", Recipient: "a", Kind: "status",
		Status: "failed", InReplyTo: "t1", RootID: "a/t1",
		Payload: "the retry failed as well", CreatedAt: now})
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if tk, _ := st.GetTicket(task); tk.ConsecutiveFailures != 1 {
		t.Fatalf("second failure not counted: %+v", tk)
	}
}

// ensureTicket must populate the child ticket's parent/depth and inherit the
// parent's RunID/WorkspaceHint on creation and across a full Rebuild.
func TestEnsureTicketInheritsParentMetadata(t *testing.T) {
	st, s := workFixture(t)
	ctx := context.Background()
	if err := st.CreatePeer(&store.Peer{ID: "c", Status: "active", CreatedAt: 900}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateRun(&store.Run{ID: "run-parent", Coordinator: "a", Status: "active",
		MaxDepth: 4, CreatedAt: 1000, UpdatedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	parent := insert(t, st, &store.Message{ID: "parent", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/parent", RunID: "run-parent", WorkspaceHint: "ws-parent",
		Payload: "parent task with real content", CreatedAt: 1000})
	child := insert(t, st, &store.Message{ID: "child", Sender: "b", Recipient: "c", Kind: "task",
		RootID: "a/child", ParentTaskID: "parent",
		Payload: "child task with real content", CreatedAt: 1001})

	check := func() {
		t.Helper()
		pt := mustTicket(t, s, parent)
		ct := mustTicket(t, s, child)
		if ct.ParentTicketID != parent || ct.Depth != 1 {
			t.Fatalf("child parent/depth = %d/%d, want %d/1", ct.ParentTicketID, ct.Depth, parent)
		}
		if ct.RunID != "run-parent" || ct.WorkspaceHint != "ws-parent" {
			t.Fatalf("child inherited run/hint = %q/%q", ct.RunID, ct.WorkspaceHint)
		}
		if pt.ParentTicketID != 0 || pt.Depth != 0 || pt.RunID != "run-parent" || pt.WorkspaceHint != "ws-parent" {
			t.Fatalf("parent metadata = %+v", pt.Ticket)
		}
	}
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	check()
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestReopenSameSecondStartsFreshGeneration(t *testing.T) {
	st, s := workFixture(t)
	now := int64(1000)
	s.now = func() int64 { return now }
	ctx := context.Background()
	task := insert(t, st, &store.Message{ID: "t1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t1", Payload: "task that trips the circuit", CreatedAt: now})
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(task, "b", 60); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		insert(t, st, &store.Message{ID: "f" + string(rune('1'+i)), Sender: "b", Recipient: "a",
			Kind: "status", Status: "failed", InReplyTo: "t1", RootID: "a/t1",
			Payload: "the attempt failed in the same unix second", CreatedAt: now})
		if err := s.Pass(ctx); err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			if _, err := s.Reassign(task, "b", 60); err != nil {
				t.Fatal(err)
			}
		}
	}
	if tk, _ := st.GetTicket(task); !tk.CircuitBroken {
		t.Fatalf("not circuit broken: %+v", tk)
	}
	v, err := s.Reopen(task, "c", 0)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != "open" || v.Stage != stages.Queued || v.CircuitBroken ||
		v.Assignment == nil || v.Assignment.Status != store.AssignmentPending {
		t.Fatalf("reopen view: %+v assignment=%+v", v, v.Assignment)
	}
	// A new failure in the same unix second is scoped by seq, not time.
	insert(t, st, &store.Message{ID: "f-new", Sender: "c", Recipient: "a", Kind: "status",
		Status: "failed", InReplyTo: "t1", RootID: "a/t1",
		Payload: "the fresh generation failed immediately", CreatedAt: now})
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	tk, _ := st.GetTicket(task)
	if tk.ConsecutiveFailures != 1 || tk.CircuitBroken {
		t.Fatalf("same-second failure: %+v", tk)
	}
}

func TestReopenCompletedTicketStartsQueuedGeneration(t *testing.T) {
	st, s := workFixture(t)
	now := int64(1000)
	s.now = func() int64 { return now }
	ctx := context.Background()
	task := insert(t, st, &store.Message{ID: "t1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t1", Payload: "task that completes", CreatedAt: now})
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(task, "b", 60); err != nil {
		t.Fatal(err)
	}
	insert(t, st, &store.Message{ID: "r1", Sender: "b", Recipient: "a", Kind: "result",
		InReplyTo: "t1", RootID: "a/t1", Payload: "done", CreatedAt: now})
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if tk, _ := st.GetTicket(task); tk.State != "done" {
		t.Fatalf("not done: %+v", tk)
	}
	v, err := s.Reopen(task, "b", 0)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != "open" || v.Stage != stages.Queued ||
		v.Assignment == nil || v.Assignment.Status != store.AssignmentPending {
		t.Fatalf("reopened completed: %+v assignment=%+v", v, v.Assignment)
	}
}

func TestReassignAfterFailureStartsQueuedGeneration(t *testing.T) {
	st, s := workFixture(t)
	now := int64(1000)
	s.now = func() int64 { return now }
	ctx := context.Background()
	task := insert(t, st, &store.Message{ID: "t1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t1", Payload: "task that fails once", CreatedAt: now})
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(task, "b", 60); err != nil {
		t.Fatal(err)
	}
	insert(t, st, &store.Message{ID: "f1", Sender: "b", Recipient: "a", Kind: "status",
		Status: "failed", InReplyTo: "t1", RootID: "a/t1",
		Payload: "the first generation failed", CreatedAt: now})
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if tk, _ := st.GetTicket(task); tk.Stage != stages.PersonFailed {
		t.Fatalf("not failed: %+v", tk)
	}
	v, err := s.Reassign(task, "b", 60)
	if err != nil {
		t.Fatal(err)
	}
	if v.Stage != stages.Queued || v.Assignment == nil || v.Assignment.Status != store.AssignmentPending {
		t.Fatalf("reassigned after failure: %+v assignment=%+v", v, v.Assignment)
	}
	if v.ConsecutiveFailures != 1 {
		t.Fatalf("reassignment must preserve failures: %+v", v)
	}
}

func TestDecisionGatePausesAcrossRefreshAndRebuild(t *testing.T) {
	st, s := workFixture(t)
	now := int64(1000)
	s.now = func() int64 { return now }
	ctx := context.Background()
	task := insert(t, st, &store.Message{ID: "t1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t1", Payload: "task needing a gate", CreatedAt: now})
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(task, "b", 60); err != nil {
		t.Fatal(err)
	}
	v, err := s.RequestDecisionGate(task, "a", "please decide")
	if err != nil {
		t.Fatal(err)
	}
	if v.DecisionGate != "pending" || v.Stage != stages.PersonApproval {
		t.Fatalf("gate view: %+v", v)
	}
	a, _ := st.LatestAssignment(task)
	if a.LeasePausedAt != now {
		t.Fatalf("lease not paused: %+v", a)
	}
	// A projector rebuild must not resume a pending gate.
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	a, _ = st.LatestAssignment(task)
	if a.LeasePausedAt != now || a.LeaseExpiresAt != 1060 {
		t.Fatalf("rebuild resumed gate: %+v", a)
	}
	now = 1030
	v, err = s.DecideDecisionGate(task, true, "admin", "ok")
	if err != nil {
		t.Fatal(err)
	}
	if v.DecisionGate != "approved" {
		t.Fatalf("approved view: %+v", v)
	}
	a, _ = st.LatestAssignment(task)
	if a.LeasePausedAt != 0 || a.LeaseExpiresAt != 1090 {
		t.Fatalf("lease not resumed: %+v", a)
	}
}

func TestDecisionGateRejectionIsTerminal(t *testing.T) {
	st, s := workFixture(t)
	now := int64(1000)
	s.now = func() int64 { return now }
	ctx := context.Background()
	task := insert(t, st, &store.Message{ID: "t1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t1", Payload: "task that will be rejected", CreatedAt: now})
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(task, "b", 60); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestDecisionGate(task, "a", "review"); err != nil {
		t.Fatal(err)
	}
	v, err := s.DecideDecisionGate(task, false, "admin", "no")
	if err != nil {
		t.Fatal(err)
	}
	if v.State != "cancelled" || v.Stage != stages.Cancelled || v.DecisionGate != "rejected" {
		t.Fatalf("rejected view: %+v", v)
	}
	a, _ := st.LatestAssignment(task)
	if a.EndedReason != store.AssignmentReasonDecisionRejected {
		t.Fatalf("assignment ending = %q", a.EndedReason)
	}
	// Passing/rebuilding again must not overwrite decision_rejected with
	// ticket_closed.
	if err := s.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	a, _ = st.LatestAssignment(task)
	if a.EndedReason != store.AssignmentReasonDecisionRejected {
		t.Fatalf("rebuild overwrote ending: %+v", a)
	}
	tk, _ := st.GetTicket(task)
	if tk.State != "cancelled" || tk.Stage != stages.Cancelled {
		t.Fatalf("rebuild overwrote state: %+v", tk)
	}
}
