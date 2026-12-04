package queue

import (
	"context"
	"testing"
	"time"

	"github.com/AlixWang/agent-relay/internal/guard"
	"github.com/AlixWang/agent-relay/internal/store"
	"github.com/AlixWang/agent-relay/internal/work"
)

func openTestStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func testSvc(st store.Store) *Service {
	g := guard.New(st, guard.Limits{FuseMaxMessages: 50, FuseMaxAgeSecs: 86400, RatePerMinute: 60})
	return New(st, g)
}

func mustPeer(t *testing.T, st store.Store, id string) {
	t.Helper()
	now := time.Now().Unix()
	if err := st.CreatePeer(&store.Peer{ID: id, Status: "active", CreatedAt: now}); err != nil {
		t.Fatalf("peer: %v", err)
	}
}

func TestDirectAndAck(t *testing.T) {
	st := openTestStore(t)
	mustPeer(t, st, "muse-a")
	mustPeer(t, st, "muse-b")
	q := testSvc(st)
	now := time.Now().Unix()
	seq, held, _, err := q.Send(&SendRequest{ID: "t1", To: "muse-b", From: "muse-a", Payload: "hi"}, now)
	if err != nil || held || seq == 0 {
		t.Fatalf("send: %v held=%v seq=%d", err, held, seq)
	}
	// Sender does not see their own direct message; recipient does.
	if vis, _ := q.Visible("muse-a", 0, 50); len(vis) != 0 {
		t.Fatalf("sender sees own message: %d", len(vis))
	}
	vis, _ := q.Visible("muse-b", 0, 50)
	if len(vis) != 1 || vis[0].Seq != seq {
		t.Fatalf("recipient view: %+v", vis)
	}
	// Ack hides it; since-cursor advances.
	if _, err := q.AckByID("t1", "muse-b", now); err != nil {
		t.Fatalf("ack: %v", err)
	}
	if vis, _ := q.Visible("muse-b", 0, 50); len(vis) != 0 {
		t.Fatalf("acked message still visible")
	}
	if vis, _ := q.Visible("muse-b", seq, 50); len(vis) != 0 {
		t.Fatalf("since cursor broken")
	}
}

func TestBroadcastFanout(t *testing.T) {
	st := openTestStore(t)
	for _, id := range []string{"muse-a", "muse-b", "muse-c"} {
		mustPeer(t, st, id)
	}
	q := testSvc(st)
	now := time.Now().Unix()
	if _, _, _, err := q.Send(&SendRequest{ID: "b1", To: "*", From: "muse-a", Payload: "broadcast hello everyone"}, now); err != nil {
		t.Fatalf("send: %v", err)
	}
	// Sender excluded; both others see it.
	if vis, _ := q.Visible("muse-a", 0, 50); len(vis) != 0 {
		t.Fatalf("sender sees own broadcast")
	}
	for _, id := range []string{"muse-b", "muse-c"} {
		if vis, _ := q.Visible(id, 0, 50); len(vis) != 1 {
			t.Fatalf("%s should see broadcast", id)
		}
	}
	// One recipient acks; the other still sees it (ack isolation).
	if _, err := q.AckByID("b1", "muse-b", now); err != nil {
		t.Fatalf("ack: %v", err)
	}
	if vis, _ := q.Visible("muse-b", 0, 50); len(vis) != 0 {
		t.Fatalf("muse-b still sees acked broadcast")
	}
	if vis, _ := q.Visible("muse-c", 0, 50); len(vis) != 1 {
		t.Fatalf("muse-c lost broadcast after muse-b ack")
	}
}

func TestHeldInvisibleUntilApproved(t *testing.T) {
	st := openTestStore(t)
	mustPeer(t, st, "muse-a")
	mustPeer(t, st, "muse-b")
	q := testSvc(st)
	now := time.Now().Unix()
	seq, held, _, err := q.Send(&SendRequest{ID: "h1", To: "muse-b", From: "muse-a",
		Payload: "sensitive action here", RequiresApproval: true}, now)
	if err != nil || !held {
		t.Fatalf("send: %v held=%v", err, held)
	}
	if vis, _ := q.Visible("muse-b", 0, 50); len(vis) != 0 {
		t.Fatalf("held message visible before approval")
	}
	if err := st.ApproveMessage(seq, true); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if vis, _ := q.Visible("muse-b", 0, 50); len(vis) != 1 {
		t.Fatalf("approved message not visible")
	}
}

func TestSmokeRetryIdempotent(t *testing.T) {
	st := openTestStore(t)
	mustPeer(t, st, "muse-a")
	q := testSvc(st)
	seq1, id1, err := q.Smoke("muse-a")
	if err != nil || seq1 == 0 || id1 == "" {
		t.Fatalf("smoke: %v %d %s", err, seq1, id1)
	}
	// Immediate retry returns the same smoke, no duplicate row.
	seq2, id2, err := q.Smoke("muse-a")
	if err != nil || seq2 != seq1 || id2 != id1 {
		t.Fatalf("retry: %v %d/%d %s/%s", err, seq1, seq2, id1, id2)
	}
	msgs, _ := st.GetByIDAnySender(id1)
	n := 0
	for _, m := range msgs {
		if m.Sender == "system" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("duplicate smoke rows: %d", n)
	}
}

func TestPermissionDecisionCAS(t *testing.T) {
	st := openTestStore(t)
	mustPeer(t, st, "muse-a")
	mustPeer(t, st, "muse-b")
	q := testSvc(st)
	now := time.Now().Unix()
	// Task a→b.
	if _, _, _, err := q.Send(&SendRequest{ID: "t1", To: "muse-b", From: "muse-a",
		Payload: "do the thing with enough distinct wording to avoid dup detection entirely xxxxxxxxx"}, now); err != nil {
		t.Fatalf("task: %v", err)
	}
	// B starts + requests permission.
	if _, _, _, err := q.Send(&SendRequest{ID: "s1", To: "muse-a", From: "muse-b", Kind: "status",
		InReplyTo: "t1", Status: "started", Payload: "B started executing the delegated task now in detail xxxxx"}, now); err != nil {
		t.Fatalf("started: %v", err)
	}
	if _, _, _, err := q.Send(&SendRequest{ID: "pr1", To: "muse-a", From: "muse-b", Kind: "permission_request",
		InReplyTo: "t1", Op: "shell.exec", Target: "/tmp/x", Detail: "list it",
		Payload: "B needs approval to run the listing command for this step in detail xxxxx"}, now); err != nil {
		t.Fatalf("request: %v", err)
	}
	pr, err := st.GetPermissionRequest("pr1")
	if err != nil || pr == nil || pr.Status != "pending" || pr.ExpiresAt <= now {
		t.Fatalf("perm row: %+v %v", pr, err)
	}
	// A allows: first decision wins.
	seq, _, _, err := q.Send(&SendRequest{ID: "pd1", To: "muse-b", From: "muse-a", Kind: "permission_decision",
		InReplyTo: "pr1", Decision: "allow", Payload: "A approves this one listing operation only in detail x"}, now)
	if err != nil || seq == 0 {
		t.Fatalf("allow: %v", err)
	}
	if pr, _ := st.GetPermissionRequest("pr1"); pr.Status != "allowed" {
		t.Fatalf("row status: %s", pr.Status)
	}
	// Same value replayed with a new id: idempotent 200, no flip.
	seq2, _, _, err := q.Send(&SendRequest{ID: "pd1b", To: "muse-b", From: "muse-a", Kind: "permission_decision",
		InReplyTo: "pr1", Decision: "allow", Payload: "A re-sends the same approval after a retry in detail x"}, now)
	if err != nil || seq2 == 0 {
		t.Fatalf("replay: %v", err)
	}
	// Conflicting flip: 409.
	if _, _, _, err := q.Send(&SendRequest{ID: "pd2", To: "muse-b", From: "muse-a", Kind: "permission_decision",
		InReplyTo: "pr1", Decision: "deny", Payload: "A changes mind and now denies the operation in detail xxx"}, now); err == nil {
		t.Fatal("expected flip rejection")
	} else if r, ok := err.(*guard.Rejection); !ok || r.Code != "permission_already_decided" {
		t.Fatalf("wrong code: %v", err)
	}
	// Exact same decision message id resent: duplicate_id (sender id reuse).
	if _, _, _, err := q.Send(&SendRequest{ID: "pd1", To: "muse-b", From: "muse-a", Kind: "permission_decision",
		InReplyTo: "pr1", Decision: "allow", Payload: "A approves this one listing operation only in detail x"}, now); err == nil {
		t.Fatal("expected duplicate_id")
	} else if r, ok := err.(*guard.Rejection); !ok || r.Code != "duplicate_id" {
		t.Fatalf("wrong code: %v", err)
	}
}

func TestPermissionDecisionExpired(t *testing.T) {
	st := openTestStore(t)
	mustPeer(t, st, "muse-a")
	mustPeer(t, st, "muse-b")
	q := testSvc(st)
	now := time.Now().Unix()
	if _, _, _, err := q.Send(&SendRequest{ID: "t1", To: "muse-b", From: "muse-a",
		Payload: "expiring task with distinct wording to avoid dup detection entirely xxxxx"}, now); err != nil {
		t.Fatalf("task: %v", err)
	}
	if _, _, _, err := q.Send(&SendRequest{ID: "pr1", To: "muse-a", From: "muse-b", Kind: "permission_request",
		InReplyTo: "t1", ExpiresInSecs: 60, Payload: "B needs a quick approval for this step in detail xxxxxxxxxx"}, now); err != nil {
		t.Fatalf("request: %v", err)
	}
	// Decide after expiry: fail-closed 409.
	if _, _, _, err := q.Send(&SendRequest{ID: "pd1", To: "muse-b", From: "muse-a", Kind: "permission_decision",
		InReplyTo: "pr1", Decision: "allow", Payload: "A approves too late after the window closed in detail xx"}, now+61); err == nil {
		t.Fatal("expected permission_expired")
	} else if r, ok := err.(*guard.Rejection); !ok || r.Code != "permission_expired" {
		t.Fatalf("wrong code: %v", err)
	}
}

// A recipient typed in the wrong case lands on the id the peer registered
// with, so the pull sees it. Two peers that differ only by case are refused
// rather than guessed; a name nobody has registered keeps the addressed id.
func TestRecipientCaseFoldsToRegisteredID(t *testing.T) {
	st := openTestStore(t)
	mustPeer(t, st, "muse-a")
	mustPeer(t, st, "Alice")
	q := testSvc(st)
	now := time.Now().Unix()

	if _, _, _, err := q.Send(&SendRequest{ID: "t1", To: "alice", From: "muse-a", Payload: "hi"}, now); err != nil {
		t.Fatalf("send: %v", err)
	}
	vis, _ := q.Visible("Alice", 0, 50)
	if len(vis) != 1 || vis[0].Recipient != "Alice" {
		t.Fatalf("should arrive under the stored id: %+v", vis)
	}
	if vis, _ := q.Visible("alice", 0, 50); len(vis) != 0 {
		t.Fatalf("the wrong-case id must not be a second recipient: %+v", vis)
	}

	mustPeer(t, st, "alice")
	if _, _, _, err := q.Send(&SendRequest{ID: "t2", To: "ALICE", From: "muse-a", Payload: "which one"}, now); err == nil {
		t.Fatal("expected ambiguous_recipient")
	} else if r, ok := err.(*guard.Rejection); !ok || r.Code != "ambiguous_recipient" {
		t.Fatalf("wrong code: %v", err)
	}

	if _, _, _, err := q.Send(&SendRequest{ID: "t3", To: "nobody", From: "muse-a", Payload: "for later"}, now); err != nil {
		t.Fatalf("unregistered recipient must still be accepted: %v", err)
	}
}

// A permission_request is one atomic unit: the message and its decision row
// must both exist, and a duplicate id must not leave an orphan request row.
func TestPermissionRequestIsAtomic(t *testing.T) {
	st := openTestStore(t)
	mustPeer(t, st, "muse-a")
	mustPeer(t, st, "muse-b")
	q := testSvc(st)
	now := time.Now().Unix()
	if _, _, _, err := q.Send(&SendRequest{ID: "t1", To: "muse-b", From: "muse-a",
		Payload: "atomic permission test task with enough distinct wording xxxx"}, now); err != nil {
		t.Fatalf("task: %v", err)
	}
	seq, _, _, err := q.Send(&SendRequest{ID: "pr-atomic", To: "muse-a", From: "muse-b", Kind: "permission_request",
		InReplyTo: "t1", Op: "shell.exec", Target: "/tmp/x", Detail: "list it",
		Payload: "B needs approval to run the listing command for this step xxxxx"}, now)
	if err != nil || seq == 0 {
		t.Fatalf("permission request: %v seq=%d", err, seq)
	}
	pr, err := st.GetPermissionRequest("pr-atomic")
	if err != nil || pr == nil || pr.Status != "pending" {
		t.Fatalf("permission row: %+v %v", pr, err)
	}

	// Duplicate message id with a *different* permission request id: the
	// transaction must roll the permission row back.
	_, err = st.InsertMessageWithPermission(&store.Message{
		ID: "pr-atomic", Sender: "muse-b", Recipient: "muse-a", Kind: "permission_request",
		RootID: "muse-a/t1", ApprovalState: "n/a", Payload: "dup", CreatedAt: now,
	}, &store.PermissionRequest{
		RequestID: "pr-orphan", Thread: "muse-a/t1", Requester: "muse-b",
		Approver: "muse-a", Status: "pending", CreatedAt: now, ExpiresAt: now + 600,
	})
	if err == nil {
		t.Fatal("duplicate message id accepted")
	}
	if orphan, _ := st.GetPermissionRequest("pr-orphan"); orphan != nil {
		t.Fatalf("permission row survived rollback: %+v", orphan)
	}

	// The queue maps the same failure to duplicate_id.
	if _, _, _, err := q.Send(&SendRequest{ID: "pr-atomic", To: "muse-a", From: "muse-b", Kind: "permission_request",
		InReplyTo: "t1", Op: "shell.exec", Target: "/tmp/y", Detail: "again",
		Payload: "B re-sends the same request id after a retry in detail xxxxx"}, now); err == nil {
		t.Fatal("expected duplicate_id")
	} else if r, ok := err.(*guard.Rejection); !ok || r.Code != "duplicate_id" {
		t.Fatalf("wrong code: %v", err)
	}
}

// A held task still needs its DAG edges recorded synchronously, including a
// non-default dep_condition. Otherwise Rebuild falls back to "succeeded".
func TestHeldTaskRecordsSettledDependency(t *testing.T) {
	st := openTestStore(t)
	mustPeer(t, st, "muse-a")
	mustPeer(t, st, "muse-b")
	now := time.Now().Unix()
	up, err := st.InsertMessage(&store.Message{ID: "up", Sender: "muse-a", Recipient: "muse-b",
		Kind: "task", RootID: "muse-a/up", Payload: "upstream task with real content", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTicket(&store.Ticket{ID: up, ThreadRoot: "muse-a/up", Requester: "muse-a",
		Assignee: "muse-b", State: "open", Stage: "working", CreatedAt: now, UpdatedAt: now, LastSeq: up}); err != nil {
		t.Fatal(err)
	}
	q := testSvc(st)
	res, err := q.SendWithMeta(&SendRequest{ID: "held-dep", To: "muse-b", From: "muse-a",
		Kind: "task", RequiresApproval: true, DependsOn: []int64{up}, DepCondition: "settled",
		Payload: "held downstream task with a settled dependency"}, now)
	if err != nil {
		t.Fatalf("send held: %v", err)
	}
	if !res.Held || res.DeliveryGate != "deps_waiting" {
		t.Fatalf("result: %+v", res)
	}
	deps, err := st.TicketDeps(res.Seq)
	if err != nil || len(deps) != 1 || deps[0].Condition != "settled" {
		t.Fatalf("deps before rebuild: %+v %v", deps, err)
	}
	tk, _ := st.GetTicket(res.Seq)
	if tk == nil || tk.Stage != "person/approval" || tk.DepsState != "waiting_deps" {
		t.Fatalf("held ticket: %+v", tk)
	}
	w := work.New(st, 300)
	w.SetPolicyVersion("test")
	if err := w.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	deps, err = st.TicketDeps(res.Seq)
	if err != nil || len(deps) != 1 || deps[0].Condition != "settled" {
		t.Fatalf("deps after rebuild: %+v %v", deps, err)
	}
	tk, _ = st.GetTicket(res.Seq)
	if tk == nil || tk.Stage != "person/approval" || tk.DepsState != "waiting_deps" {
		t.Fatalf("held ticket after rebuild: %+v", tk)
	}
}
