package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AlixWang/agent-relay/internal/store"
	"github.com/AlixWang/agent-relay/internal/stream"
)

// openPeerStream starts GET /messages/stream and waits until the hub has
// registered the subscription, so a subsequent send cannot race the handler.
func openPeerStream(t *testing.T, f *fixture, peer, query string) (*safeRecorder, context.CancelFunc, chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	url := "/messages/stream?for=" + peer
	if query != "" {
		url += "&" + query
	}
	req := httptest.NewRequest("GET", url, nil)
	req = req.WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+f.tok[peer])
	rec := newSafeRecorder()
	done := make(chan struct{})
	go func() { f.mux.ServeHTTP(rec, req); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if n, _ := f.srv.stream.Counts(peer); n > 0 {
			return rec, cancel, done
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("stream for %s never subscribed: %q", peer, rec.bodyString())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitBody(t *testing.T, rec *safeRecorder, done chan struct{}, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(rec.bodyString(), want) {
		select {
		case <-done:
			t.Fatalf("stream closed before %q arrived: %q", want, rec.bodyString())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("never saw %q in %q", want, rec.bodyString())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// scope_head must deliver exactly one unacked message per scope and advance
// to the next one immediately after POST /ack, without a reconnect.
func TestStreamScopeHeadFIFOAndAckAdvances(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "claw")
	f.srv.SetStream(stream.New(3, 100))

	rec, cancel, done := openPeerStream(t, f, "bob", "mode=scope_head&since=0")
	defer func() { cancel(); <-done }()

	if code, out := f.do(t, "POST", "/messages", map[string]any{
		"id": "m1", "to": "bob", "from": "alice", "payload": "first message with real content",
	}, f.tok["alice"]); code != 200 {
		t.Fatalf("send m1: %d %+v", code, out)
	}
	waitBody(t, rec, done, `"id":"m1"`)

	// Same thread: the second message is behind m1 in the same scope and
	// must not be emitted until m1 is acked.
	if code, out := f.do(t, "POST", "/messages", map[string]any{
		"id": "m2", "to": "bob", "from": "alice", "in_reply_to": "m1", "payload": "second message with real content",
	}, f.tok["alice"]); code != 200 {
		t.Fatalf("send m2: %d %+v", code, out)
	}
	time.Sleep(250 * time.Millisecond)
	if body := rec.bodyString(); strings.Contains(body, `"id":"m2"`) {
		t.Fatalf("scope_head emitted the second message before ack: %q", body)
	}

	if code, out := f.do(t, "POST", "/ack", map[string]any{"message_id": "m1"}, f.tok["bob"]); code != 200 || out["acked"] != float64(1) {
		t.Fatalf("ack: %d %+v", code, out)
	}
	waitBody(t, rec, done, `"id":"m2"`)
}

func TestStreamRevokedTokenGetsControl4401(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.srv.SetStream(stream.New(3, 100))

	rec, cancel, done := openPeerStream(t, f, "alice", "since=0")
	defer cancel()
	toks, _ := f.srv.st.ListTokensByPeer("alice")
	for _, tk := range toks {
		if err := f.srv.st.RevokeToken(tk.ID, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	f.srv.stream.NotifyAll()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("revoked stream did not close")
	}
	body := rec.bodyString()
	if !strings.Contains(body, "event: control") || !strings.Contains(body, `"code":4401`) {
		t.Fatalf("missing 4401 control frame: %q", body)
	}
}

// The precise wake-up rule: the direct recipient and open-ticket subscribers
// of the thread wake; an unrelated peer does not.
func TestNotifyMessageTargetsIsDirected(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "muse")
	f.registerPeer(t, "carol", "muse")
	f.registerPeer(t, "dave", "muse")
	h := stream.New(3, 100)
	f.srv.SetStream(h)

	bob, _ := h.Subscribe("bob")
	carol, _ := h.Subscribe("carol")
	dave, _ := h.Subscribe("dave")
	defer h.Unsubscribe(bob)
	defer h.Unsubscribe(carol)
	defer h.Unsubscribe(dave)

	now := time.Now().Unix()
	if err := f.srv.st.CreateTicket(&store.Ticket{
		ID: 1, ThreadRoot: "alice/t1", Requester: "alice", Assignee: "dave",
		State: "open", Stage: "queued", CreatedAt: now, UpdatedAt: now, LastSeq: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.st.SubscribeTicket(1, "alice/t1", "context", now); err != nil {
		t.Fatal(err)
	}

	f.srv.notifyMessageTargets("bob", "alice/t1", "alice")
	waitChan(t, bob.C, "bob")
	waitChan(t, dave.C, "dave (ticket subscriber)")
	select {
	case <-carol.C:
		t.Fatal("unrelated peer was woken by a directed message")
	case <-time.After(100 * time.Millisecond):
	}
}

func waitChan(t *testing.T, ch chan struct{}, who string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatalf("%s was not woken", who)
	}
}

func TestAdminEventsStreamPublishesAndDrains(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	admin := stream.NewAdminHub(5)
	f.srv.SetAdminStream(admin)
	cookie := f.adminLogin(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := httptest.NewRequest("GET", "/admin/events/stream", nil)
	req = req.WithContext(ctx)
	req.AddCookie(&http.Cookie{Name: "agent_relay_admin", Value: cookie})
	rec := newSafeRecorder()
	done := make(chan struct{})
	go func() { f.mux.ServeHTTP(rec, req); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if n, _ := admin.Counts(); n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("admin stream never subscribed: %q", rec.bodyString())
		}
		time.Sleep(5 * time.Millisecond)
	}

	if code, out := f.doCookie(t, "POST", "/admin/messages", map[string]any{
		"to": "alice", "kind": "task", "payload": "hello",
	}, cookie); code != 200 {
		t.Fatalf("admin send: %d %+v", code, out)
	}
	waitBody(t, rec, done, `"event":"message.created"`)
	if !strings.Contains(rec.bodyString(), "event: admin") {
		t.Fatalf("missing admin frame: %q", rec.bodyString())
	}

	admin.Drain(2000)
	waitBody(t, rec, done, `"code":4503`)
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("admin stream did not close on drain")
	}
	if !strings.Contains(rec.bodyString(), "server draining") {
		t.Fatalf("drain reason missing: %q", rec.bodyString())
	}
}

func TestStreamModeValidation(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.srv.SetStream(stream.New(3, 100))
	req := httptest.NewRequest("GET", "/messages/stream?for=alice&mode=bogus", nil)
	req.Header.Set("Authorization", "Bearer "+f.tok["alice"])
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("bad mode: %d, want 400", rec.Code)
	}
}

// A held message is a barrier in scope_head: it is not delivered until the
// operator approves it, and the approval wakes the assignee immediately.
func TestStreamScopeHeadApprovalBarrier(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "claw")
	f.srv.SetStream(stream.New(3, 100))

	rec, cancel, done := openPeerStream(t, f, "bob", "mode=scope_head&since=0")
	defer func() { cancel(); <-done }()

	code, out := f.do(t, "POST", "/messages", map[string]any{
		"id": "held1", "to": "bob", "from": "alice", "requires_approval": true,
		"payload": "held message with enough real content",
	}, f.tok["alice"])
	if code != 202 || out["held"] != true {
		t.Fatalf("held send: %d %+v", code, out)
	}
	time.Sleep(250 * time.Millisecond)
	if body := rec.bodyString(); strings.Contains(body, `"id":"held1"`) {
		t.Fatalf("pending message was delivered: %q", body)
	}

	cookie := f.adminLogin(t)
	seq := int64(out["seq"].(float64))
	if code, out := f.doCookie(t, "POST", "/admin/messages/approve",
		map[string]any{"seq": seq, "approve": true}, cookie); code != 200 {
		t.Fatalf("approve: %d %+v", code, out)
	}
	waitBody(t, rec, done, `"id":"held1"`)
}
