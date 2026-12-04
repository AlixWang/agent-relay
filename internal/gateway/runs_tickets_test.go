package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/AlixWang/agent-relay/internal/store"
	"github.com/AlixWang/agent-relay/internal/work"
)

func wireWork(t *testing.T, f *fixture) *work.Service {
	t.Helper()
	w := work.New(f.srv.st, 300)
	w.SetPolicyVersion("test-policy")
	f.srv.SetWork(w)
	return w
}

func TestRunsCRUDAndCancel(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "claw")
	w := wireWork(t, f)

	code, out := f.do(t, "POST", "/runs", map[string]any{
		"objective": "ship the DAG", "max_depth": 3,
	}, f.tok["alice"])
	if code != 200 || out["ok"] != true {
		t.Fatalf("create run: %d %+v", code, out)
	}
	run := out["run"].(map[string]any)
	runID := run["id"].(string)
	if run["coordinator"] != "alice" || run["status"] != "active" {
		t.Fatalf("run: %+v", run)
	}

	code, out = f.do(t, "GET", "/runs", nil, f.tok["alice"])
	if code != 200 {
		t.Fatalf("list runs: %d", code)
	}
	if items := out["items"].([]any); len(items) != 1 {
		t.Fatalf("alice runs: %+v", items)
	}
	code, out = f.do(t, "GET", "/runs", nil, f.tok["bob"])
	if code != 200 || len(out["items"].([]any)) != 0 {
		t.Fatalf("bob should not see alice run: %d %+v", code, out)
	}

	code, _ = f.do(t, "GET", "/runs/"+runID, nil, f.tok["alice"])
	if code != 200 {
		t.Fatalf("get run: %d", code)
	}
	code, _ = f.do(t, "GET", "/runs/"+runID, nil, f.tok["bob"])
	if code != 403 {
		t.Fatalf("bob get run: %d, want 403", code)
	}
	code, out = f.do(t, "POST", "/runs/"+runID+"/cancel", nil, f.tok["alice"])
	if code != 200 {
		t.Fatalf("cancel run: %d %+v", code, out)
	}
	if got := out["run"].(map[string]any)["status"]; got != "cancelled" {
		t.Fatalf("run status after cancel: %v", got)
	}

	// Admin surface sees and creates runs for any coordinator.
	cookie := f.adminLogin(t)
	code, out = f.doAuth(t, "GET", "/admin/runs", nil, cookie)
	if code != 200 || len(out["items"].([]any)) != 1 {
		t.Fatalf("admin list runs: %d %+v", code, out)
	}
	code, out = f.doAuth(t, "POST", "/admin/runs", map[string]any{
		"id": "run-admin", "coordinator": "bob", "objective": "admin run",
	}, cookie)
	if code != 200 || out["run"].(map[string]any)["coordinator"] != "bob" {
		t.Fatalf("admin create run: %d %+v", code, out)
	}
	code, _ = f.doAuth(t, "GET", "/admin/runs/run-admin", nil, cookie)
	if code != 200 {
		t.Fatalf("admin get run: %d", code)
	}
	code, _ = f.doAuth(t, "POST", "/admin/runs/run-admin/cancel", nil, cookie)
	if code != 200 {
		t.Fatalf("admin cancel run: %d", code)
	}
	_ = w
}

func TestTaskDAGUnlockAndTicketCommands(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "claw")
	w := wireWork(t, f)
	ctx := context.Background()

	code, out := f.do(t, "POST", "/runs", map[string]any{"objective": "dag"}, f.tok["alice"])
	if code != 200 {
		t.Fatalf("run: %d %+v", code, out)
	}
	runID := out["run"].(map[string]any)["id"].(string)

	code, out = f.do(t, "POST", "/messages", map[string]any{
		"id": "up1", "to": "bob", "from": "alice", "run_id": runID,
		"payload": "upstream task with enough content",
	}, f.tok["alice"])
	if code != 200 {
		t.Fatalf("upstream: %d %+v", code, out)
	}
	upSeq := int64(out["seq"].(float64))
	if err := w.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}

	code, out = f.do(t, "POST", "/messages", map[string]any{
		"id": "down1", "to": "bob", "from": "alice", "run_id": runID,
		"depends_on": []int64{upSeq},
		"payload":    "downstream task waits for the upstream ticket",
	}, f.tok["alice"])
	if code != 200 || out["delivery_gate"] != "deps_waiting" {
		t.Fatalf("downstream: %d %+v", code, out)
	}
	downSeq := int64(out["seq"].(float64))

	// Gated: not in the delivery view, and claim refuses with waiting_deps.
	code, out = f.do(t, "GET", "/messages?for=bob", nil, f.tok["bob"])
	if code != 200 {
		t.Fatalf("pull: %d", code)
	}
	for _, it := range out["items"].([]any) {
		if it.(map[string]any)["id"] == "down1" {
			t.Fatalf("gated downstream delivered: %+v", out)
		}
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(downSeq)+"/claim", nil, f.tok["bob"])
	if code != 409 || out["code"] != "waiting_deps" {
		t.Fatalf("claim waiting: %d %+v", code, out)
	}

	// Complete the upstream; the projector unlocks the downstream.
	code, _ = f.do(t, "POST", "/messages", map[string]any{
		"id": "r1", "to": "alice", "from": "bob", "kind": "result",
		"in_reply_to": "up1", "payload": "upstream is done",
	}, f.tok["bob"])
	if code != 200 {
		t.Fatalf("result: %d", code)
	}
	if err := w.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	code, out = f.do(t, "GET", "/messages?for=bob", nil, f.tok["bob"])
	found := false
	for _, it := range out["items"].([]any) {
		if it.(map[string]any)["id"] == "down1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("unlocked downstream missing: %+v", out)
	}

	// Claim -> renew -> stale fence -> abandon -> admin reopen -> claim.
	code, out = f.do(t, "POST", "/tickets/"+itoa(downSeq)+"/claim",
		map[string]any{"lease_secs": 60}, f.tok["bob"])
	if code != 200 {
		t.Fatalf("claim: %d %+v", code, out)
	}
	tk := out["ticket"].(map[string]any)
	asg := tk["assignment"].(map[string]any)
	assignmentID := int64(asg["id"].(float64))
	fence := int64(asg["fence_epoch"].(float64))
	if asg["status"] != "running" || fence < 1 {
		t.Fatalf("claimed assignment: %+v", asg)
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(downSeq)+"/renew", map[string]any{
		"assignment_id": assignmentID, "fence_epoch": fence, "lease_secs": 120,
	}, f.tok["bob"])
	if code != 200 {
		t.Fatalf("renew: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(downSeq)+"/renew", map[string]any{
		"assignment_id": assignmentID, "fence_epoch": fence + 9, "lease_secs": 120,
	}, f.tok["bob"])
	if code != 409 || out["code"] != "assignment_fenced" {
		t.Fatalf("stale renew: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(downSeq)+"/abandon", nil, f.tok["bob"])
	if code != 200 {
		t.Fatalf("abandon: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(downSeq)+"/claim", nil, f.tok["bob"])
	if code != 409 || out["code"] != "not_claimable" {
		t.Fatalf("claim abandoned: %d %+v", code, out)
	}
	cookie := f.adminLogin(t)
	code, out = f.doAuth(t, "POST", "/admin/tickets/"+itoa(downSeq)+"/reopen",
		map[string]any{"assignee": "bob", "lease_secs": 60}, cookie)
	if code != 200 {
		t.Fatalf("reopen: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(downSeq)+"/claim", nil, f.tok["bob"])
	if code != 200 {
		t.Fatalf("claim after reopen: %d %+v", code, out)
	}

	// Health exposes the orchestration block.
	code, out = f.doAuth(t, "GET", "/admin/health", nil, cookie)
	if code != 200 {
		t.Fatalf("health: %d", code)
	}
	orch, ok := out["orchestration"].(map[string]any)
	if !ok {
		t.Fatalf("orchestration health missing: %+v", out)
	}
	for _, key := range []string{"active_runs", "waiting_deps_tickets", "circuit_broken_tickets"} {
		if _, ok := orch[key]; !ok {
			t.Fatalf("health key %s missing: %+v", key, orch)
		}
	}
}

func TestAdminDepsCycleAndReassignFenceHTTP(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "claw")
	f.registerPeer(t, "carol", "claw")
	f.registerPeer(t, "dave", "claw")
	w := wireWork(t, f)
	ctx := context.Background()

	code, out := f.do(t, "POST", "/messages", map[string]any{
		"id": "t1", "to": "bob", "from": "alice", "payload": "first ticket with real content",
	}, f.tok["alice"])
	if code != 200 {
		t.Fatalf("t1: %d %+v", code, out)
	}
	t1 := int64(out["seq"].(float64))
	code, out = f.do(t, "POST", "/messages", map[string]any{
		"id": "t2", "to": "bob", "from": "alice", "payload": "second ticket with real content",
	}, f.tok["alice"])
	if code != 200 {
		t.Fatalf("t2: %d %+v", code, out)
	}
	t2 := int64(out["seq"].(float64))
	if err := w.Rebuild(ctx); err != nil {
		t.Fatal(err)
	}
	cookie := f.adminLogin(t)
	code, out = f.doAuth(t, "POST", "/admin/tickets/"+itoa(t1)+"/deps",
		map[string]any{"depends_on_ticket_id": t2}, cookie)
	if code != 200 {
		t.Fatalf("add dep: %d %+v", code, out)
	}
	code, out = f.doAuth(t, "POST", "/admin/tickets/"+itoa(t2)+"/deps",
		map[string]any{"depends_on_ticket_id": t1}, cookie)
	if code != 409 || out["code"] != "cyclic_dependency" {
		t.Fatalf("cycle: %d %+v", code, out)
	}

	// Reassign t1 from bob to carol: bob is fenced, carol may write, dave 403.
	code, out = f.doAuth(t, "POST", "/admin/tickets/"+itoa(t1)+"/reassign",
		map[string]any{"assignee": "carol"}, cookie)
	if code != 200 {
		t.Fatalf("reassign: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/messages", map[string]any{
		"id": "old-status", "to": "alice", "from": "bob", "kind": "status",
		"in_reply_to": "t1", "status": "started", "payload": "old assignee status after reassign",
	}, f.tok["bob"])
	if code != 409 || out["code"] != "assignment_fenced" {
		t.Fatalf("old assignee: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/messages", map[string]any{
		"id": "new-status", "to": "alice", "from": "carol", "kind": "status",
		"in_reply_to": "t1", "status": "started", "payload": "new assignee starts the ticket",
	}, f.tok["carol"])
	if code != 200 {
		t.Fatalf("new assignee: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/messages", map[string]any{
		"id": "third-status", "to": "alice", "from": "dave", "kind": "status",
		"in_reply_to": "t1", "status": "progress", "payload": "third party writes a status",
	}, f.tok["dave"])
	if code != 403 {
		t.Fatalf("third party: %d %+v", code, out)
	}
}

func TestRenewAndAbandonFencingHTTP(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "claw")
	f.registerPeer(t, "carol", "claw")
	f.registerPeer(t, "dave", "claw")
	wireWork(t, f)

	code, out := f.do(t, "POST", "/runs", map[string]any{"objective": "fencing"}, f.tok["carol"])
	if code != 200 {
		t.Fatalf("run: %d %+v", code, out)
	}
	runID := out["run"].(map[string]any)["id"].(string)
	code, out = f.do(t, "POST", "/messages", map[string]any{
		"id": "fence-task", "to": "bob", "from": "alice", "run_id": runID,
		"payload": "task for assignment fencing with real content",
	}, f.tok["alice"])
	if code != 200 {
		t.Fatalf("task: %d %+v", code, out)
	}
	tid := int64(out["seq"].(float64))

	code, out = f.do(t, "POST", "/tickets/"+itoa(tid)+"/claim",
		map[string]any{"lease_secs": 60}, f.tok["bob"])
	if code != 200 {
		t.Fatalf("claim: %d %+v", code, out)
	}
	asg := out["ticket"].(map[string]any)["assignment"].(map[string]any)
	oldID := int64(asg["id"].(float64))
	oldFence := int64(asg["fence_epoch"].(float64))

	cookie := f.adminLogin(t)
	code, out = f.doAuth(t, "POST", "/admin/tickets/"+itoa(tid)+"/reassign",
		map[string]any{"assignee": "carol"}, cookie)
	if code != 200 {
		t.Fatalf("reassign: %d %+v", code, out)
	}
	// Old assignee, old generation and no generation both fence.
	for _, body := range []map[string]any{
		{"assignment_id": oldID, "fence_epoch": oldFence, "lease_secs": 60},
		{"lease_secs": 60},
	} {
		code, out = f.do(t, "POST", "/tickets/"+itoa(tid)+"/renew", body, f.tok["bob"])
		if code != 409 || out["code"] != "assignment_fenced" {
			t.Fatalf("old assignee renew %+v: %d %+v", body, code, out)
		}
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(tid)+"/abandon", nil, f.tok["bob"])
	if code != 409 || out["code"] != "assignment_fenced" {
		t.Fatalf("prior abandon: %d %+v", code, out)
	}

	code, out = f.do(t, "POST", "/tickets/"+itoa(tid)+"/claim", nil, f.tok["carol"])
	if code != 200 {
		t.Fatalf("carol claim: %d %+v", code, out)
	}
	carolAsg := out["ticket"].(map[string]any)["assignment"].(map[string]any)
	carolID := int64(carolAsg["id"].(float64))
	carolFence := int64(carolAsg["fence_epoch"].(float64))
	code, out = f.do(t, "POST", "/tickets/"+itoa(tid)+"/abandon", nil, f.tok["carol"])
	if code != 200 {
		t.Fatalf("carol abandon: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(tid)+"/renew", map[string]any{
		"assignment_id": carolID, "fence_epoch": carolFence, "lease_secs": 60,
	}, f.tok["carol"])
	if code != 409 || out["code"] != "assignment_fenced" {
		t.Fatalf("abandoned renew: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(tid)+"/renew",
		map[string]any{"lease_secs": 60}, f.tok["dave"])
	if code != 409 || out["code"] != "not_claimable" {
		t.Fatalf("unrelated renew: %d %+v", code, out)
	}

	// Lease expiry: the expired generation is fenced, not claimable.
	code, out = f.do(t, "POST", "/messages", map[string]any{
		"id": "lease-task", "to": "bob", "from": "alice", "run_id": runID,
		"payload": "task whose lease will expire before renew",
	}, f.tok["alice"])
	if code != 200 {
		t.Fatalf("lease task: %d %+v", code, out)
	}
	leaseTID := int64(out["seq"].(float64))
	code, out = f.do(t, "POST", "/tickets/"+itoa(leaseTID)+"/claim",
		map[string]any{"lease_secs": 60}, f.tok["bob"])
	if code != 200 {
		t.Fatalf("lease claim: %d %+v", code, out)
	}
	leaseAsg := out["ticket"].(map[string]any)["assignment"].(map[string]any)
	leaseID := int64(leaseAsg["id"].(float64))
	leaseFence := int64(leaseAsg["fence_epoch"].(float64))
	if _, err := f.srv.st.ExpireAssignmentLeasesWithTickets(time.Now().Unix()+3600, 3); err != nil {
		t.Fatal(err)
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(leaseTID)+"/renew", map[string]any{
		"assignment_id": leaseID, "fence_epoch": leaseFence, "lease_secs": 60,
	}, f.tok["bob"])
	if code != 409 || out["code"] != "assignment_fenced" {
		t.Fatalf("expired renew: %d %+v", code, out)
	}
}

func TestDepsAuthorizationAndMaxEdgesHTTP(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "claw")
	f.registerPeer(t, "carol", "claw")
	w := wireWork(t, f)

	code, out := f.do(t, "POST", "/runs", map[string]any{"objective": "deps"}, f.tok["carol"])
	if code != 200 {
		t.Fatalf("run: %d %+v", code, out)
	}
	runID := out["run"].(map[string]any)["id"].(string)
	mk := func(id string) int64 {
		code, out := f.do(t, "POST", "/messages", map[string]any{
			"id": id, "to": "bob", "from": "alice", "run_id": runID,
			"payload": "dependency authorization task with real content " + id,
		}, f.tok["alice"])
		if code != 200 {
			t.Fatalf("task %s: %d %+v", id, code, out)
		}
		return int64(out["seq"].(float64))
	}
	t1, t2, t3 := mk("d1"), mk("d2"), mk("d3")

	// Requester (alice) is neither assignee nor coordinator of t1.
	code, out = f.do(t, "POST", "/tickets/"+itoa(t1)+"/deps",
		map[string]any{"depends_on_ticket_id": t2}, f.tok["alice"])
	if code != 200 {
		t.Fatalf("requester deps: %d %+v", code, out)
	}
	// Coordinator (carol) is neither assignee nor requester of t3.
	code, out = f.do(t, "POST", "/tickets/"+itoa(t3)+"/deps",
		map[string]any{"depends_on_ticket_id": t2}, f.tok["carol"])
	if code != 200 {
		t.Fatalf("coordinator deps: %d %+v", code, out)
	}

	// With two existing edges, a configured cap of one rejects the next edge.
	w.SetMaxDAGEdges(1)
	code, out = f.do(t, "POST", "/tickets/"+itoa(t1)+"/deps",
		map[string]any{"depends_on_ticket_id": t3}, f.tok["alice"])
	if code != 409 || out["code"] != "dag_limit_exceeded" {
		t.Fatalf("max dag edges: %d %+v", code, out)
	}
}

func TestDecisionGateHTTP(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "claw")
	f.registerPeer(t, "carol", "claw")
	wireWork(t, f)

	code, out := f.do(t, "POST", "/runs", map[string]any{"objective": "gate"}, f.tok["carol"])
	if code != 200 {
		t.Fatalf("run: %d %+v", code, out)
	}
	runID := out["run"].(map[string]any)["id"].(string)
	mkTask := func(id string) int64 {
		code, out := f.do(t, "POST", "/messages", map[string]any{
			"id": id, "to": "bob", "from": "alice", "run_id": runID,
			"payload": "decision gate task with real content " + id,
		}, f.tok["alice"])
		if code != 200 {
			t.Fatalf("task %s: %d %+v", id, code, out)
		}
		return int64(out["seq"].(float64))
	}
	tid := mkTask("gate-task")
	code, out = f.do(t, "POST", "/tickets/"+itoa(tid)+"/claim",
		map[string]any{"lease_secs": 60}, f.tok["bob"])
	if code != 200 {
		t.Fatalf("claim: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(tid)+"/decision-gate",
		map[string]any{"reason": "needs a human"}, f.tok["bob"])
	if code != 200 {
		t.Fatalf("request gate: %d %+v", code, out)
	}
	tk := out["ticket"].(map[string]any)
	if tk["decision_gate"] != "pending" || tk["stage"] != "person/approval" {
		t.Fatalf("gate ticket: %+v", tk)
	}
	a, _ := f.srv.st.LatestAssignment(tid)
	if a == nil || a.LeasePausedAt == 0 {
		t.Fatalf("lease not paused: %+v", a)
	}

	// Worker replies are blocked; requester/coordinator requests are idempotent.
	code, out = f.do(t, "POST", "/messages", map[string]any{
		"id": "gate-status", "to": "alice", "from": "bob", "kind": "status",
		"in_reply_to": "gate-task", "status": "started",
		"payload": "worker tries to progress while the gate is pending",
	}, f.tok["bob"])
	if code != 409 || out["code"] != "decision_gate_pending" {
		t.Fatalf("gate status: %d %+v", code, out)
	}
	data, _ := out["data"].(map[string]any)
	if data["ticket_id"] != float64(tid) || data["decision_gate"] != "pending" {
		t.Fatalf("gate data: %+v", out)
	}
	code, out = f.do(t, "POST", "/messages", map[string]any{
		"id": "gate-result", "to": "alice", "from": "bob", "kind": "result",
		"in_reply_to": "gate-task", "payload": "worker tries to finish while gated",
	}, f.tok["bob"])
	if code != 409 || out["code"] != "decision_gate_pending" {
		t.Fatalf("gate result: %d %+v", code, out)
	}
	for _, tok := range []string{f.tok["alice"], f.tok["carol"]} {
		code, out = f.do(t, "POST", "/tickets/"+itoa(tid)+"/decision-gate",
			map[string]any{"reason": "still waiting"}, tok)
		if code != 200 {
			t.Fatalf("idempotent request: %d %+v", code, out)
		}
	}

	cookie := f.adminLogin(t)
	code, out = f.doAuth(t, "POST", "/admin/tickets/"+itoa(tid)+"/decision-gate",
		map[string]any{"action": "approve", "reason": "approved"}, cookie)
	if code != 200 {
		t.Fatalf("approve: %d %+v", code, out)
	}
	if tk := out["ticket"].(map[string]any); tk["decision_gate"] != "approved" {
		t.Fatalf("approved ticket: %+v", tk)
	}
	a, _ = f.srv.st.LatestAssignment(tid)
	if a.LeasePausedAt != 0 {
		t.Fatalf("lease not resumed: %+v", a)
	}
	code, out = f.do(t, "POST", "/messages", map[string]any{
		"id": "gate-status-after", "to": "alice", "from": "bob", "kind": "status",
		"in_reply_to": "gate-task", "status": "started",
		"payload": "worker progresses after approval",
	}, f.tok["bob"])
	if code != 200 {
		t.Fatalf("status after approval: %d %+v", code, out)
	}

	// Rejection cancels the ticket and ends the assignment as decision_rejected.
	rtid := mkTask("gate-reject")
	code, out = f.do(t, "POST", "/tickets/"+itoa(rtid)+"/claim",
		map[string]any{"lease_secs": 60}, f.tok["bob"])
	if code != 200 {
		t.Fatalf("reject claim: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(rtid)+"/decision-gate",
		map[string]any{"reason": "operator review"}, f.tok["alice"])
	if code != 200 {
		t.Fatalf("reject request: %d %+v", code, out)
	}
	code, out = f.doAuth(t, "POST", "/admin/tickets/"+itoa(rtid)+"/decision-gate",
		map[string]any{"action": "reject", "reason": "not approved"}, cookie)
	if code != 200 {
		t.Fatalf("reject: %d %+v", code, out)
	}
	if tk := out["ticket"].(map[string]any); tk["decision_gate"] != "rejected" ||
		tk["state"] != "cancelled" || tk["stage"] != "cancelled" {
		t.Fatalf("rejected ticket: %+v", tk)
	}
	ra, _ := f.srv.st.LatestAssignment(rtid)
	if ra.EndedReason != store.AssignmentReasonDecisionRejected {
		t.Fatalf("rejected ending: %+v", ra)
	}
	code, out = f.do(t, "POST", "/messages", map[string]any{
		"id": "reject-status", "to": "alice", "from": "bob", "kind": "status",
		"in_reply_to": "gate-reject", "status": "progress",
		"payload": "worker tries to continue after rejection",
	}, f.tok["bob"])
	if code != 409 {
		t.Fatalf("status after rejection: %d %+v", code, out)
	}

	// A prior assignee requesting a gate after reassignment is fenced.
	code, out = f.doAuth(t, "POST", "/admin/tickets/"+itoa(tid)+"/reassign",
		map[string]any{"assignee": "carol"}, cookie)
	if code != 200 {
		t.Fatalf("reassign: %d %+v", code, out)
	}
	code, out = f.do(t, "POST", "/tickets/"+itoa(tid)+"/decision-gate",
		map[string]any{"reason": "old owner"}, f.tok["bob"])
	if code != 409 || out["code"] != "assignment_fenced" {
		t.Fatalf("prior gate request: %d %+v", code, out)
	}
}
