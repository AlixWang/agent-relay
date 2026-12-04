package stream

import (
	"sync"
	"testing"
	"time"
)

func TestSubscribeUnsubscribe(t *testing.T) {
	h := New(2, 10)
	a, err := h.Subscribe("alice")
	if err != nil {
		t.Fatal(err)
	}
	b, err := h.Subscribe("alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Subscribe("alice"); err != ErrPeerLimit {
		t.Fatalf("peer cap: %v", err)
	}
	if n, total := h.Counts("alice"); n != 2 || total != 2 {
		t.Fatalf("counts: %d %d", n, total)
	}
	h.Unsubscribe(a)
	if n, _ := h.Counts("alice"); n != 1 {
		t.Fatalf("after unsub: %d", n)
	}
	h.Unsubscribe(b)
	// Idempotent.
	h.Unsubscribe(b)
	h.Unsubscribe(nil)
	if n, total := h.Counts("alice"); n != 0 || total != 0 {
		t.Fatalf("drained: %d %d", n, total)
	}
}

func TestTotalLimit(t *testing.T) {
	h := New(10, 2)
	if _, err := h.Subscribe("a"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Subscribe("b"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Subscribe("c"); err != ErrTotalLimit {
		t.Fatalf("total cap: %v", err)
	}
}

func TestNotifyAllNonBlocking(t *testing.T) {
	h := New(3, 10)
	s, _ := h.Subscribe("alice")
	// Fill the buffer, then notify again: must not block.
	s.C <- struct{}{}
	h.NotifyAll()
	h.NotifyAll()
	select {
	case <-s.C:
	default:
		t.Fatal("expected at least one ping")
	}
	// At most one more pending (coalesced).
	n := 0
	for {
		select {
		case <-s.C:
			n++
		default:
			goto done
		}
	}
done:
	if n > 1 {
		t.Fatalf("pings coalesced, got %d", n)
	}
}

func TestLivePeers(t *testing.T) {
	var h *Hub
	if got := h.LivePeers(); got != nil {
		t.Fatalf("nil hub: %+v", got)
	}
	h = New(3, 10)
	if got := h.LivePeers(); len(got) != 0 {
		t.Fatalf("empty: %+v", got)
	}
	a, _ := h.Subscribe("alice")
	if got := h.LivePeers(); !got["alice"] {
		t.Fatalf("live: %+v", got)
	}
	h.Unsubscribe(a)
	if got := h.LivePeers(); got["alice"] {
		t.Fatalf("drained: %+v", got)
	}
}

func waitWake(t *testing.T, s *Sub) {
	t.Helper()
	select {
	case <-s.C:
	case <-time.After(time.Second):
		t.Fatalf("peer %s was not woken", s.Peer)
	}
}

func expectNoWake(t *testing.T, s *Sub) {
	t.Helper()
	select {
	case <-s.C:
		t.Fatalf("peer %s woke unexpectedly", s.Peer)
	case <-time.After(50 * time.Millisecond):
	}
}

func waitControl(t *testing.T, s *Sub) ControlEvent {
	t.Helper()
	select {
	case ev := <-s.Ctrl:
		return ev
	case <-time.After(time.Second):
		t.Fatalf("peer %s got no control event", s.Peer)
		return ControlEvent{}
	}
}

func TestNotifyPeersWakesOnlyTargets(t *testing.T) {
	h := New(3, 10)
	a, err := h.Subscribe("alice")
	if err != nil {
		t.Fatal(err)
	}
	b, err := h.Subscribe("bob")
	if err != nil {
		t.Fatal(err)
	}
	defer h.Unsubscribe(a)
	defer h.Unsubscribe(b)

	h.NotifyPeers("alice", "alice") // duplicates coalesce
	waitWake(t, a)
	expectNoWake(t, b)

	// An unknown peer is a no-op, not a broadcast.
	h.NotifyPeers("nobody")
	expectNoWake(t, a)
	expectNoWake(t, b)

	h.NotifyAll()
	waitWake(t, a)
	waitWake(t, b)
}

func TestExclusiveFencesOldGeneration(t *testing.T) {
	h := New(3, 10)
	old, err := h.SubscribeWithOptions("alice", SubscribeOptions{Exclusive: true, ConnID: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if old.Gen != 1 || old.State != StateActive || old.ID != "one" {
		t.Fatalf("first sub: %+v", old)
	}
	cur, err := h.SubscribeWithOptions("alice", SubscribeOptions{Exclusive: true, ConnID: "two"})
	if err != nil {
		t.Fatalf("exclusive reconnect: %v", err)
	}
	if cur.Gen != 2 || cur.ID != "two" {
		t.Fatalf("new sub: %+v", cur)
	}
	ev := waitControl(t, old)
	if ev.Type != "close" || ev.Code != CodeSuperseded || ev.Generation != 2 {
		t.Fatalf("fence event: %+v", ev)
	}
	if old.State != StateFenced {
		t.Fatalf("old state: %s", old.State)
	}
	select {
	case <-old.Done:
	default:
		t.Fatal("old Done not closed")
	}
	if n, total := h.Counts("alice"); n != 1 || total != 1 {
		t.Fatalf("counts after fence: %d/%d", n, total)
	}
	if st := h.Stats(); st.FencedTotal != 1 || st.ConnectedPeers != 1 || st.ActiveStreams != 1 {
		t.Fatalf("stats: %+v", st)
	}
	// The fenced sub is gone: notifying alice only wakes the new generation.
	h.NotifyPeers("alice")
	waitWake(t, cur)
	expectNoWake(t, old)
	h.Unsubscribe(cur)
}

// stream_max_per_peer=1 is the natural relay-tail config: an exclusive
// reconnect must replace the old generation, not trip the per-peer cap.
func TestExclusiveReconnectAtMaxPerPeerOne(t *testing.T) {
	h := New(1, 10)
	old, err := h.SubscribeWithOptions("alice", SubscribeOptions{Exclusive: true})
	if err != nil {
		t.Fatal(err)
	}
	cur, err := h.SubscribeWithOptions("alice", SubscribeOptions{Exclusive: true})
	if err != nil {
		t.Fatalf("exclusive reconnect hit the peer cap: %v", err)
	}
	if cur.Gen != 2 {
		t.Fatalf("generation = %d, want 2", cur.Gen)
	}
	if _, total := h.Counts("alice"); total != 1 {
		t.Fatalf("total streams = %d, want 1", total)
	}
	// A non-exclusive second stream still hits the real cap.
	if _, err := h.Subscribe("alice"); err != ErrPeerLimit {
		t.Fatalf("expected ErrPeerLimit, got %v", err)
	}
	_ = old
	h.Unsubscribe(cur)
}

func TestDrainBroadcastsAndIsConcurrentSafe(t *testing.T) {
	h := New(3, 10)
	subs := make([]*Sub, 0, 4)
	for _, peer := range []string{"a", "b", "c", "d"} {
		s, err := h.Subscribe(peer)
		if err != nil {
			t.Fatal(err)
		}
		subs = append(subs, s)
	}
	h.Drain(2000)
	for _, s := range subs {
		ev := waitControl(t, s)
		if ev.Type != "close" || ev.Code != CodeDraining || ev.RetryMs != 2000 || ev.Reason != "server draining" {
			t.Fatalf("drain event for %s: %+v", s.Peer, ev)
		}
		if s.State != StateDrainOnly {
			t.Fatalf("state after drain: %s", s.State)
		}
		select {
		case <-s.Done:
		default:
			t.Fatalf("%s Done not closed", s.Peer)
		}
	}
	if !h.Stats().Draining {
		t.Fatal("hub not marked draining")
	}
	if _, err := h.Subscribe("new"); err != ErrDraining {
		t.Fatalf("subscribe while draining: %v", err)
	}
	// Concurrent Drain + Unsubscribe must not double-close Done (panic).
	var wg sync.WaitGroup
	for _, s := range subs {
		wg.Add(1)
		go func(s *Sub) {
			defer wg.Done()
			h.Unsubscribe(s)
			h.Unsubscribe(s)
		}(s)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.Drain(1000)
		}()
	}
	wg.Wait()
	if n, total := h.Counts("a"); n != 0 || total != 0 {
		t.Fatalf("counts after drain+unsubscribe: %d/%d", n, total)
	}
}

func TestPushControlAndWriteTimeoutStats(t *testing.T) {
	h := New(3, 10)
	a, _ := h.Subscribe("a")
	b, _ := h.Subscribe("b")
	defer h.Unsubscribe(a)
	defer h.Unsubscribe(b)

	h.PushControl("a", ControlEvent{Type: "nudge", NudgeKind: "resources_update"})
	if ev := waitControl(t, a); ev.Type != "nudge" || ev.NudgeKind != "resources_update" {
		t.Fatalf("nudge: %+v", ev)
	}
	expectNoControl(t, b)

	h.BroadcastControl(ControlEvent{Type: "sync"})
	if ev := waitControl(t, a); ev.Type != "sync" {
		t.Fatalf("broadcast a: %+v", ev)
	}
	if ev := waitControl(t, b); ev.Type != "sync" {
		t.Fatalf("broadcast b: %+v", ev)
	}
	h.RecordWriteTimeout()
	h.RecordWriteTimeout()
	if st := h.Stats(); st.WriteTimeoutsTotal != 2 {
		t.Fatalf("write timeouts: %d", st.WriteTimeoutsTotal)
	}
}

func expectNoControl(t *testing.T, s *Sub) {
	t.Helper()
	select {
	case ev := <-s.Ctrl:
		t.Fatalf("unexpected control for %s: %+v", s.Peer, ev)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestAdminHubPublishAndDrain(t *testing.T) {
	h := NewAdminHub(2)
	a, err := h.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	b, err := h.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Subscribe(); err != ErrTotalLimit {
		t.Fatalf("admin cap: %v", err)
	}
	// Non-blocking: more events than the buffer must not deadlock.
	for i := 0; i < 50; i++ {
		h.Publish(AdminEvent{Event: "message.created", Data: map[string]any{"i": i}})
	}
	for _, s := range []*AdminSub{a, b} {
		select {
		case ev := <-s.C:
			if ev.Event != "message.created" {
				t.Fatalf("event: %+v", ev)
			}
		case <-time.After(time.Second):
			t.Fatal("no admin event")
		}
	}
	h.Drain(2000)
	for _, s := range []*AdminSub{a, b} {
		found := false
		deadline := time.After(time.Second)
		for !found {
			select {
			case ev := <-s.C:
				if ev.Type == "close" && ev.Code == CodeDraining && ev.RetryMs == 2000 {
					found = true
				}
			case <-deadline:
				t.Fatal("no drain event")
			}
		}
		select {
		case <-s.Done:
		default:
			t.Fatal("admin Done not closed on drain")
		}
	}
	if _, err := h.Subscribe(); err != ErrDraining {
		t.Fatalf("subscribe after drain: %v", err)
	}
	var wg sync.WaitGroup
	for _, s := range []*AdminSub{a, b} {
		wg.Add(1)
		go func(s *AdminSub) {
			defer wg.Done()
			h.Unsubscribe(s)
			h.Unsubscribe(s)
			h.Drain(1)
		}(s)
	}
	wg.Wait()
	if n, max := h.Counts(); n != 0 || max != 2 {
		t.Fatalf("admin counts: %d/%d", n, max)
	}
}
