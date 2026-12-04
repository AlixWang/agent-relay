package guard

import (
	"testing"
	"time"

	"github.com/AlixWang/agent-relay/internal/stages"
	"github.com/AlixWang/agent-relay/internal/store"
)

func fencingFixture(t *testing.T) (store.Store, *Guard, int64, *store.Message, int64) {
	t.Helper()
	st := openTestStore(t)
	now := time.Now().Unix()
	g := New(st, Limits{FuseMaxMessages: 100, FuseMaxAgeSecs: 86400, RatePerMinute: 100,
		MaxDelegationDepth: 4, MaxDAGNodes: 100, MaxDAGEdges: 200})
	for _, id := range []string{"a", "b", "c", "d"} {
		if err := st.CreatePeer(&store.Peer{ID: id, Status: "active", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	seq, err := st.InsertMessage(&store.Message{
		ID: "task-1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/task-1", Payload: "task with enough content for the guard", CreatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTicket(&store.Ticket{
		ID: seq, ThreadRoot: "a/task-1", Requester: "a", Assignee: "b",
		State: "open", Stage: stages.Queued, CreatedAt: now, UpdatedAt: now, LastSeq: seq,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnsureAssignment(store.AssignmentCommand{TicketID: seq, Assignee: "b", Now: now}); err != nil {
		t.Fatal(err)
	}
	assigned, err := st.ReassignTicket(store.AssignmentCommand{TicketID: seq, Assignee: "c", Now: now + 1})
	if err != nil {
		t.Fatal(err)
	}
	task, _ := st.GetBySenderID("a", "task-1")
	return st, g, seq, task, assigned.ID
}

func expectCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s, got nil", code)
	}
	rej, ok := err.(*Rejection)
	if !ok || rej.Code != code {
		t.Fatalf("expected %s, got %v", code, err)
	}
}

// The reassignment regression: after A -> B -> C, B is fenced and C owns the
// handshake. Before the fix the static task.Recipient kept B authorized and
// rejected C.
func TestAssignmentFenceAfterReassign(t *testing.T) {
	st, g, ticketID, task, assignmentID := fencingFixture(t)
	now := time.Now().Unix()
	latest, err := st.LatestAssignment(ticketID)
	if err != nil || latest == nil || latest.Assignee != "c" {
		t.Fatalf("latest assignment: %+v %v", latest, err)
	}

	// Old assignee B: every write path is fenced with 409.
	old := []*Envelope{
		{ID: "old-status", To: "a", From: "b", Kind: "status", InReplyTo: task.ID,
			Status: "started", Payload: "old assignee tries to report a started status now"},
		{ID: "old-perm", To: "a", From: "b", Kind: "permission_request", InReplyTo: task.ID,
			Op: "shell.exec", Target: "/tmp/x", Detail: "list", Payload: "old assignee requests a permission now"},
		{ID: "old-result", To: "a", From: "b", Kind: "result", InReplyTo: task.ID,
			Payload: "old assignee tries to finish the task with a result"},
	}
	for _, env := range old {
		_, err := g.Check(env, now)
		expectCode(t, err, "assignment_fenced")
	}

	// Current assignee C: status, permission_request and result all pass.
	ok := []*Envelope{
		{ID: "new-status", To: "a", From: "c", Kind: "status", InReplyTo: task.ID,
			Status: "started", Payload: "current assignee starts the task with a status"},
		{ID: "new-perm", To: "a", From: "c", Kind: "permission_request", InReplyTo: task.ID,
			Op: "shell.exec", Target: "/tmp/x", Detail: "list", Payload: "current assignee requests a permission now"},
		{ID: "new-result", To: "a", From: "c", Kind: "result", InReplyTo: task.ID,
			Payload: "current assignee finishes the task with a result"},
	}
	for _, env := range ok {
		if _, err := g.Check(env, now); err != nil {
			t.Fatalf("%s should pass: %v", env.ID, err)
		}
	}

	// Stale generation ids are fenced even for the right identity.
	_, err = g.Check(&Envelope{ID: "stale-gen", To: "a", From: "c", Kind: "status",
		InReplyTo: task.ID, Status: "progress", AssignmentID: assignmentID + 99,
		Payload: "current assignee uses a stale assignment id for progress"}, now)
	expectCode(t, err, "assignment_fenced")
	_, err = g.Check(&Envelope{ID: "stale-fence", To: "a", From: "c", Kind: "status",
		InReplyTo: task.ID, Status: "progress", FenceEpoch: 999,
		Payload: "current assignee uses a stale fence epoch for progress"}, now)
	expectCode(t, err, "assignment_fenced")

	// An unrelated third party is identity misuse (403), not a fence (409).
	_, err = g.Check(&Envelope{ID: "third", To: "a", From: "d", Kind: "status",
		InReplyTo: task.ID, Status: "progress",
		Payload: "third party tries to write a status on someone else ticket"}, now)
	expectCode(t, err, "permission_not_authorized")

	// The task sender may still cancel.
	if _, err := g.Check(&Envelope{ID: "cancel", To: "b", From: "a", Kind: "status",
		InReplyTo: task.ID, Status: "cancelled",
		Payload: "task sender cancels the work after the reassignment"}, now); err != nil {
		t.Fatalf("sender cancel should pass: %v", err)
	}
}

func TestDelegationDepthExceeded(t *testing.T) {
	st := openTestStore(t)
	now := time.Now().Unix()
	g := New(st, Limits{FuseMaxMessages: 100, FuseMaxAgeSecs: 86400, RatePerMinute: 100,
		MaxDelegationDepth: 4, MaxDAGNodes: 100, MaxDAGEdges: 200})
	if err := st.CreateRun(&store.Run{ID: "run-1", Coordinator: "a", Status: "active",
		MaxDepth: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	seq, err := st.InsertMessage(&store.Message{ID: "parent", Sender: "a", Recipient: "b",
		Kind: "task", RootID: "a/parent", RunID: "run-1",
		Payload: "parent task with enough content for the guard", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTicket(&store.Ticket{ID: seq, ThreadRoot: "a/parent", Requester: "a",
		Assignee: "b", State: "open", Stage: stages.Queued, RunID: "run-1",
		Depth: 1, CreatedAt: now, UpdatedAt: now, LastSeq: seq}); err != nil {
		t.Fatal(err)
	}
	_, err = g.Check(&Envelope{ID: "child", To: "b", From: "a", Kind: "task",
		RunID: "run-1", ParentTaskID: "parent",
		Payload: "child task exceeds the run delegation depth budget"}, now)
	expectCode(t, err, "delegation_depth_exceeded")
}

func TestDependencyFailedUpstreamRejected(t *testing.T) {
	st := openTestStore(t)
	now := time.Now().Unix()
	g := New(st, Limits{FuseMaxMessages: 100, FuseMaxAgeSecs: 86400, RatePerMinute: 100})
	seq, err := st.InsertMessage(&store.Message{ID: "upstream", Sender: "a", Recipient: "b",
		Kind: "task", RootID: "a/upstream", Payload: "upstream task with enough content", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTicket(&store.Ticket{ID: seq, ThreadRoot: "a/upstream", Requester: "a",
		Assignee: "b", State: "cancelled", Stage: stages.Cancelled,
		CreatedAt: now, UpdatedAt: now, LastSeq: seq}); err != nil {
		t.Fatal(err)
	}
	_, err = g.Check(&Envelope{ID: "downstream", To: "b", From: "a", Kind: "task",
		DependsOn: []int64{seq},
		Payload:   "downstream task waits on a cancelled upstream ticket"}, now)
	expectCode(t, err, "dependency_failed")

	// settled accepts a cancelled upstream and does not gate delivery.
	v, err := g.Check(&Envelope{ID: "settled", To: "b", From: "a", Kind: "task",
		DependsOn: []int64{seq}, DepCondition: "settled",
		Payload: "downstream task only needs the upstream to settle"}, now)
	if err != nil {
		t.Fatalf("settled dependency: %v", err)
	}
	if v.DeliveryGate != "" {
		t.Fatalf("settled dependency gated delivery: %+v", v)
	}
}

func TestTaskDAGWaitingGate(t *testing.T) {
	st := openTestStore(t)
	now := time.Now().Unix()
	g := New(st, Limits{FuseMaxMessages: 100, FuseMaxAgeSecs: 86400, RatePerMinute: 100,
		MaxDAGNodes: 10, MaxDAGEdges: 10})
	seq, err := st.InsertMessage(&store.Message{ID: "up", Sender: "a", Recipient: "b",
		Kind: "task", RootID: "a/up", Payload: "upstream task with enough content", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTicket(&store.Ticket{ID: seq, ThreadRoot: "a/up", Requester: "a",
		Assignee: "b", State: "open", Stage: stages.Working, CreatedAt: now,
		UpdatedAt: now, LastSeq: seq}); err != nil {
		t.Fatal(err)
	}
	v, err := g.Check(&Envelope{ID: "down", To: "b", From: "a", Kind: "task",
		DependsOn: []int64{seq, seq}, Payload: "downstream task with one pending dependency"}, now)
	if err != nil {
		t.Fatalf("waiting dependency: %v", err)
	}
	if v.DeliveryGate != "deps_waiting" {
		t.Fatalf("delivery gate = %q", v.DeliveryGate)
	}
	if len(v.NormalizedDeps) != 1 {
		t.Fatalf("deps not deduped: %+v", v.NormalizedDeps)
	}
}

func TestDecisionGateBlocksWorkerReplies(t *testing.T) {
	st, g, ticketID, task, _ := fencingFixture(t)
	now := time.Now().Unix()
	if _, err := st.RequestDecisionGate(ticketID, "a", "need a human", now); err != nil {
		t.Fatal(err)
	}
	for _, env := range []*Envelope{
		{ID: "gate-status", To: "a", From: "c", Kind: "status", InReplyTo: task.ID,
			Status: "started", Payload: "worker tries to progress while a gate is pending"},
		{ID: "gate-result", To: "a", From: "c", Kind: "result", InReplyTo: task.ID,
			Payload: "worker tries to finish while a gate is pending"},
	} {
		_, err := g.Check(env, now)
		expectCode(t, err, "decision_gate_pending")
		rej := err.(*Rejection)
		if rej.Data["ticket_id"] != ticketID || rej.Data["decision_gate"] != "pending" {
			t.Fatalf("decision gate data: %+v", rej.Data)
		}
	}
	// Cancellation and execution-time permission requests remain allowed.
	if _, err := g.Check(&Envelope{ID: "gate-cancel", To: "a", From: "c", Kind: "status",
		InReplyTo: task.ID, Status: "cancelled",
		Payload: "worker stops cleanly while the gate is pending"}, now); err != nil {
		t.Fatalf("cancel should pass: %v", err)
	}
	if _, err := g.Check(&Envelope{ID: "gate-perm", To: "a", From: "c", Kind: "permission_request",
		InReplyTo: task.ID, Op: "shell.exec", Target: "/tmp/x", Detail: "list",
		Payload: "worker asks for a separate execution permission"}, now); err != nil {
		t.Fatalf("permission request should pass: %v", err)
	}
}
