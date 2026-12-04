package store

import (
	"errors"
	"testing"
)

func TestDecisionGatePauseResumeAndReject(t *testing.T) {
	st, t1, t2 := runFixture(t)
	a1, err := st.EnsureAssignment(AssignmentCommand{TicketID: t1, Assignee: "b", LeaseSecs: 60, Now: 1000})
	if err != nil {
		t.Fatal(err)
	}
	tk, err := st.RequestDecisionGate(t1, "alice", "need approval", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if tk.DecisionGate != "pending" || tk.Stage != "person/approval" || tk.DecisionRequestedBy != "alice" {
		t.Fatalf("gate request: %+v", tk)
	}
	a1, _ = st.GetAssignment(a1.ID)
	if a1.LeasePausedAt != 1000 {
		t.Fatalf("lease not paused: %+v", a1)
	}
	// Idempotent request must not move lease_paused_at.
	if _, err := st.RequestDecisionGate(t1, "bob", "second reason", 1010); err != nil {
		t.Fatal(err)
	}
	a1, _ = st.GetAssignment(a1.ID)
	if a1.LeasePausedAt != 1000 {
		t.Fatalf("idempotent request moved pause: %+v", a1)
	}
	tk, err = st.DecideDecisionGate(t1, true, "admin", "approved", 1030)
	if err != nil {
		t.Fatal(err)
	}
	if tk.DecisionGate != "approved" || tk.DecisionDecidedBy != "admin" || tk.DecisionDecidedAt != 1030 {
		t.Fatalf("approved: %+v", tk)
	}
	a1, _ = st.GetAssignment(a1.ID)
	if a1.LeasePausedAt != 0 || a1.LeaseExpiresAt != 1090 {
		t.Fatalf("lease not resumed: %+v", a1)
	}
	if _, err := st.DecideDecisionGate(t1, true, "admin", "", 1040); err != nil {
		t.Fatalf("idempotent approve: %v", err)
	}
	if _, err := st.DecideDecisionGate(t1, false, "admin", "", 1041); !errors.Is(err, ErrDecisionGateConflict) {
		t.Fatalf("conflicting decision: %v", err)
	}

	// Rejection cancels the ticket and ends the assignment as decision_rejected.
	a2, err := st.EnsureAssignment(AssignmentCommand{TicketID: t2, Assignee: "b", LeaseSecs: 60, Now: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestDecisionGate(t2, "alice", "review", 1000); err != nil {
		t.Fatal(err)
	}
	tk, err = st.DecideDecisionGate(t2, false, "admin", "no", 1010)
	if err != nil {
		t.Fatal(err)
	}
	if tk.DecisionGate != "rejected" || tk.State != "cancelled" || tk.Stage != "cancelled" || tk.EndedAt != 1010 {
		t.Fatalf("rejected: %+v", tk)
	}
	a2, _ = st.GetAssignment(a2.ID)
	if a2.Status != AssignmentEnded || a2.EndedReason != AssignmentReasonDecisionRejected ||
		a2.Outcome != AssignmentReasonDecisionRejected {
		t.Fatalf("rejected assignment: %+v", a2)
	}
	if _, err := st.DecideDecisionGate(t2, false, "admin", "", 1020); err != nil {
		t.Fatalf("idempotent reject: %v", err)
	}
	// Reopen clears the decision gate metadata and reopens the ticket.
	if _, err := st.ReopenTicket(t2, "b", 60, 1030); err != nil {
		t.Fatal(err)
	}
	tk, _ = st.GetTicket(t2)
	if tk.DecisionGate != "none" || tk.DecisionDecidedBy != "" || tk.DecisionDecidedAt != 0 ||
		tk.State != "open" || tk.Stage != "queued" {
		t.Fatalf("reopen decision gate: %+v", tk)
	}
}

func TestDecisionGateErrorsAndStats(t *testing.T) {
	st, t1, _ := runFixture(t)
	if _, err := st.RequestDecisionGate(t1, "alice", "", 1000); err != nil {
		t.Fatal(err)
	}
	// A cancelled ticket cannot request again.
	if _, err := st.DecideDecisionGate(t1, false, "admin", "", 1001); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestDecisionGate(t1, "alice", "", 1002); !errors.Is(err, ErrNotClaimable) {
		t.Fatalf("closed ticket request: %v", err)
	}
	// Circuit-broken tickets are refused too.
	if err := st.CreateTicket(&Ticket{ID: 99, ThreadRoot: "x", Requester: "a", Assignee: "b",
		State: "open", Stage: "queued", CircuitBroken: true, CreatedAt: 1000, UpdatedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestDecisionGate(99, "a", "", 1000); !errors.Is(err, ErrCircuitBroken) {
		t.Fatalf("circuit request: %v", err)
	}
	if _, err := st.RequestDecisionGate(9999, "a", "", 1000); err != nil {
		t.Fatalf("missing ticket should be nil,nil: %v", err)
	}
	stats, err := st.CountOrchestrationStats()
	if err != nil {
		t.Fatal(err)
	}
	if stats.PendingDecisionGates != 0 {
		t.Fatalf("pending stats = %+v", stats)
	}
}

func TestIdempotencyStoreRoundTrip(t *testing.T) {
	st, _, _ := runFixture(t)
	rec := &IdempotencyRecord{Actor: "alice", Key: "k1", BodyHash: "h1",
		StatusCode: 200, Response: `{"ok":true}`, CreatedAt: 1000}
	if err := st.PutIdempotencyKey(rec); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetIdempotencyKey("alice", "k1")
	if err != nil || got == nil || got.BodyHash != "h1" || got.StatusCode != 200 {
		t.Fatalf("get: %+v %v", got, err)
	}
	// Actor isolation.
	if got, _ := st.GetIdempotencyKey("bob", "k1"); got != nil {
		t.Fatalf("actor leaked: %+v", got)
	}
	if n, _ := st.CountIdempotencyKeys(); n != 1 {
		t.Fatalf("count = %d", n)
	}
	if n, err := st.PruneIdempotencyKeys(1500); err != nil || n != 1 {
		t.Fatalf("prune = %d %v", n, err)
	}
}
