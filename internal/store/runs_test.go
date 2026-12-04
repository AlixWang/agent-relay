package store

import (
	"errors"
	"testing"
)

func runFixture(t *testing.T) (Store, int64, int64) {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.CreateRun(&Run{ID: "run-1", Coordinator: "a", Status: "active",
		MaxDepth: 4, CreatedAt: 1000, UpdatedAt: 1000}); err != nil {
		t.Fatal(err)
	}
	t1, _ := st.InsertMessage(&Message{ID: "t1", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t1", RunID: "run-1", Payload: "first", CreatedAt: 1000})
	t2, _ := st.InsertMessage(&Message{ID: "t2", Sender: "a", Recipient: "b", Kind: "task",
		RootID: "a/t2", RunID: "run-1", Payload: "second", CreatedAt: 1000})
	for _, id := range []int64{t1, t2} {
		if err := st.CreateTicket(&Ticket{ID: id, ThreadRoot: "a/t", Requester: "a",
			Assignee: "b", State: "open", Stage: "queued", RunID: "run-1",
			CreatedAt: 1000, UpdatedAt: 1000, LastSeq: id}); err != nil {
			t.Fatal(err)
		}
	}
	return st, t1, t2
}

func TestRunDepsAndCycle(t *testing.T) {
	st, t1, t2 := runFixture(t)
	if err := st.AddTicketDeps(t1, []TicketDep{{TicketID: t1, DependsOnTicketID: t2,
		Condition: "settled", CreatedAt: 1000}}); err != nil {
		t.Fatal(err)
	}
	// Idempotent.
	if err := st.AddTicketDeps(t1, []TicketDep{{TicketID: t1, DependsOnTicketID: t2,
		Condition: "succeeded", CreatedAt: 1000}}); err != nil {
		t.Fatal(err)
	}
	deps, _ := st.TicketDeps(t1)
	if len(deps) != 1 || deps[0].Condition != "settled" {
		t.Fatalf("deps: %+v", deps)
	}
	if cyc, _ := st.HasDependencyCycle(t2, t1); !cyc {
		t.Fatal("t2 -> t1 should be cyclic")
	}
	if cyc, _ := st.HasDependencyCycle(t1, t2); cyc {
		t.Fatal("t1 -> t2 should be allowed")
	}
	if cyc, _ := st.HasDependencyCycle(t1, t1); !cyc {
		t.Fatal("self dependency must be cyclic")
	}
	if n, _ := st.CountRunEdges("run-1"); n != 1 {
		t.Fatalf("run edges = %d", n)
	}
	if n, _ := st.CountRunTickets("run-1"); n != 2 {
		t.Fatalf("run tickets = %d", n)
	}
	if down, _ := st.DownstreamTicketIDs(t2); len(down) != 1 || down[0] != t1 {
		t.Fatalf("downstream: %+v", down)
	}
	if err := st.SetTicketDepsState(t1, "waiting_deps", "deps_waiting", "waiting_deps", 1001); err != nil {
		t.Fatal(err)
	}
	if ids, _ := st.WaitingDepTicketIDs(); len(ids) != 1 || ids[0] != t1 {
		t.Fatalf("waiting ids: %+v", ids)
	}
}

func TestClaimRenewPauseExpireAbandon(t *testing.T) {
	st, t1, _ := runFixture(t)
	// Pool ticket: EnsureAssignment creates a pending "@pool" generation.
	if err := st.UpdateTicket(&Ticket{ID: t1, ThreadRoot: "a/t1", Requester: "a",
		Assignee: "@pool", State: "open", Stage: "queued", RunID: "run-1",
		CreatedAt: 1000, UpdatedAt: 1000, LastSeq: t1}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnsureAssignment(AssignmentCommand{TicketID: t1, Assignee: "@pool", Now: 1000}); err != nil {
		t.Fatal(err)
	}
	a, err := st.ClaimTicket(t1, "b", 100, 1000)
	if err != nil {
		t.Fatalf("claim pool: %v", err)
	}
	if a.Assignee != "b" || a.Status != AssignmentRunning || a.AttemptNo != 1 || a.FenceEpoch != 1 {
		t.Fatalf("claimed: %+v", a)
	}
	if _, err := st.ClaimTicket(t1, "c", 100, 1001); !errors.Is(err, ErrNotClaimable) {
		t.Fatalf("steal active assignment: %v", err)
	}
	if _, err := st.RenewAssignment(t1, "b", a.ID+1, 0, 100, 1002); !errors.Is(err, ErrAssignmentFenced) {
		t.Fatalf("stale assignment id: %v", err)
	}
	if _, err := st.RenewAssignment(t1, "b", a.ID, a.FenceEpoch, 100, 1002); err != nil {
		t.Fatal(err)
	}
	if err := st.PauseAssignmentLease(t1, 1003); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.ExpireAssignmentLeases(2000); n != 0 {
		t.Fatalf("paused lease expired: %d", n)
	}
	if err := st.ResumeAssignmentLease(t1, 1030); err != nil {
		t.Fatal(err)
	}
	a, _ = st.LatestAssignment(t1)
	if a.LeasePausedAt != 0 || a.LeaseExpiresAt != 1129 {
		t.Fatalf("resumed lease: %+v", a)
	}
	tripped, err := st.AbandonAssignment(t1, 3, 1100)
	if err != nil || tripped {
		t.Fatalf("abandon: tripped=%v err=%v", tripped, err)
	}
	if _, err := st.ClaimTicket(t1, "b", 100, 1200); !errors.Is(err, ErrNotClaimable) {
		t.Fatalf("claim abandoned: %v", err)
	}
	if prior, _ := st.WasPriorAssignee(t1, "b"); !prior {
		t.Fatal("b should be a prior assignee")
	}
}

func TestExpireLeaseWithFailuresAndCircuit(t *testing.T) {
	st, t1, _ := runFixture(t)
	a, err := st.EnsureAssignment(AssignmentCommand{TicketID: t1, Assignee: "b", LeaseSecs: 10, Now: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if a.LeaseExpiresAt != 1010 {
		t.Fatalf("lease = %d", a.LeaseExpiresAt)
	}
	ids, err := st.ExpireAssignmentLeasesWithTickets(1020, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != t1 {
		t.Fatalf("expired ids: %+v", ids)
	}
	tk, _ := st.GetTicket(t1)
	if !tk.CircuitBroken || tk.ConsecutiveFailures != 1 {
		t.Fatalf("circuit after max=1: %+v", tk)
	}
	if a, _ := st.LatestAssignment(t1); a.Outcome != AssignmentReasonLease {
		t.Fatalf("outcome = %q", a.Outcome)
	}
}

// Renew must distinguish a stale generation (assignment_fenced) from a peer
// that never owned the ticket (not_claimable), including after reassign,
// abandon and lease expiry.
func TestRenewAssignmentFencing(t *testing.T) {
	st, t1, t2 := runFixture(t)
	now := int64(1000)
	first, err := st.EnsureAssignment(AssignmentCommand{TicketID: t1, Assignee: "b", LeaseSecs: 60, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.ReassignTicket(AssignmentCommand{TicketID: t1, Assignee: "c", LeaseSecs: 60, Now: now + 1})
	if err != nil {
		t.Fatal(err)
	}
	// Old assignee: even without id/epoch hints, prior ownership fences it.
	if _, err := st.RenewAssignment(t1, "b", 0, 0, 60, now+2); !errors.Is(err, ErrAssignmentFenced) {
		t.Fatalf("old assignee renew: %v", err)
	}
	// Old generation id from the old assignee is fenced first.
	if _, err := st.RenewAssignment(t1, "b", first.ID, first.FenceEpoch, 60, now+2); !errors.Is(err, ErrAssignmentFenced) {
		t.Fatalf("old generation renew: %v", err)
	}
	// Current assignee with stale generation is fenced.
	if _, err := st.RenewAssignment(t1, "c", second.ID, second.FenceEpoch+1, 60, now+2); !errors.Is(err, ErrAssignmentFenced) {
		t.Fatalf("stale fence renew: %v", err)
	}
	// Unrelated peer never owned the ticket.
	if _, err := st.RenewAssignment(t1, "dave", 0, 0, 60, now+2); !errors.Is(err, ErrNotClaimable) {
		t.Fatalf("unrelated renew: %v", err)
	}
	// After abandon the current assignee is fenced.
	if _, err := st.AbandonAssignment(t1, 3, now+3); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RenewAssignment(t1, "c", 0, 0, 60, now+4); !errors.Is(err, ErrAssignmentFenced) {
		t.Fatalf("abandoned renew: %v", err)
	}
	// After lease expiry the assignee is fenced too.
	exp, err := st.ReassignTicket(AssignmentCommand{TicketID: t2, Assignee: "e", LeaseSecs: 10, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExpireAssignmentLeasesWithTickets(now+20, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RenewAssignment(t2, "e", exp.ID, exp.FenceEpoch, 60, now+21); !errors.Is(err, ErrAssignmentFenced) {
		t.Fatalf("expired renew: %v", err)
	}
}
