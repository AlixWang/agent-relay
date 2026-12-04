// Package stream is the in-memory SSE fan-out for assistant delivery
// (DESIGN §4.4b). The database remains the source of truth: Publish only
// wakes subscribers, each of which re-queries VisibleTo for its own peer.
// Direct + broadcast, approval holds and ack filtering all stay in SQL, so
// the hub can never route a message the peer must not see.
//
// The hub is single-process memory by design. Losing it on restart is
// harmless: reconnecting clients resume with since/Last-Event-ID and the
// backlog replay covers the gap.
package stream

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

// ErrPeerLimit is returned when one peer holds too many concurrent streams.
var ErrPeerLimit = errors.New("too many streams for peer")

// ErrTotalLimit is returned when the server holds too many streams overall.
var ErrTotalLimit = errors.New("too many streams")

// Sub is one held stream. C receives a wake-up ping (buffered, never blocks
// Publish). Ctrl carries out-of-band control events (close/nudge/sync) so a
// handler can distinguish "new data" from "stop" without closing C.
//
// Done is closed exactly once when the hub fences, drains or unsubscribes the
// stream; closeOnce makes that safe under concurrent Drain/Subscribe/
// Unsubscribe calls. C is never closed: a subscriber always exits on Done or
// its request context, and GC reclaims the channel.
type Sub struct {
	Peer      string
	C         chan struct{}
	ID        string
	Gen       int64
	Exclusive bool
	State     ConnState
	Ctrl      chan ControlEvent
	Done      chan struct{}

	closeOnce sync.Once
}

// closeDone closes Done at most once.
func (s *Sub) closeDone() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() { close(s.Done) })
}

// Hub tracks live streams.
type Hub struct {
	mu                 sync.Mutex
	subs               map[*Sub]struct{}
	byPeer             map[string]map[*Sub]struct{}
	perPeer            map[string]int
	peerGen            map[string]int64
	maxPerPeer         int
	maxTotal           int
	draining           bool
	fencedTotal        int64
	writeTimeoutsTotal int64
	seq                int64
}

// New creates a Hub. Non-positive limits fall back to sane defaults.
func New(maxPerPeer, maxTotal int) *Hub {
	if maxPerPeer <= 0 {
		maxPerPeer = 3
	}
	if maxTotal <= 0 {
		maxTotal = 500
	}
	return &Hub{
		subs:       map[*Sub]struct{}{},
		byPeer:     map[string]map[*Sub]struct{}{},
		perPeer:    map[string]int{},
		peerGen:    map[string]int64{},
		maxPerPeer: maxPerPeer,
		maxTotal:   maxTotal,
	}
}

// Subscribe registers a non-exclusive stream for peer. The caller must
// Unsubscribe on exit.
func (h *Hub) Subscribe(peer string) (*Sub, error) {
	return h.SubscribeWithOptions(peer, SubscribeOptions{})
}

// SubscribeWithOptions registers a stream with the given contract.
//
// Exclusive subscriptions bump the peer's generation and fence every older
// connection with CodeSuperseded. The old subs are removed and their slots
// released *before* the per-peer cap is checked, so an exclusive reconnect
// with stream_max_per_peer=1 replaces the dead generation instead of getting
// a spurious 429.
func (h *Hub) SubscribeWithOptions(peer string, opts SubscribeOptions) (*Sub, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.draining {
		return nil, ErrDraining
	}
	gen := h.peerGen[peer]
	if opts.Exclusive {
		gen++
		h.peerGen[peer] = gen
		for old := range h.byPeer[peer] {
			h.pushControlLocked(old, ControlEvent{
				Type: "close", Code: CodeSuperseded,
				Reason:     "superseded by newer stream generation",
				Generation: gen,
			})
			old.State = StateFenced
			old.closeDone()
			h.removeLocked(old)
			h.fencedTotal++
		}
	}
	if h.perPeer[peer] >= h.maxPerPeer {
		return nil, ErrPeerLimit
	}
	if len(h.subs) >= h.maxTotal {
		return nil, ErrTotalLimit
	}
	id := opts.ConnID
	if id == "" {
		id = fmt.Sprintf("%s-%d", peer, atomic.AddInt64(&h.seq, 1))
	}
	s := &Sub{
		Peer: peer, C: make(chan struct{}, 1),
		ID: id, Gen: gen, Exclusive: opts.Exclusive, State: StateActive,
		Ctrl: make(chan ControlEvent, 4), Done: make(chan struct{}),
	}
	h.subs[s] = struct{}{}
	if h.byPeer[peer] == nil {
		h.byPeer[peer] = map[*Sub]struct{}{}
	}
	h.byPeer[peer][s] = struct{}{}
	h.perPeer[peer]++
	return s, nil
}

// Unsubscribe removes a stream. Idempotent.
func (h *Hub) Unsubscribe(s *Sub) {
	if s == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[s]; !ok {
		return
	}
	s.State = StateClosed
	s.closeDone()
	h.removeLocked(s)
}

// removeLocked drops a sub from both indexes and releases its peer slot.
func (h *Hub) removeLocked(s *Sub) {
	delete(h.subs, s)
	if peers, ok := h.byPeer[s.Peer]; ok {
		delete(peers, s)
		if len(peers) == 0 {
			delete(h.byPeer, s.Peer)
		}
	}
	if h.perPeer[s.Peer] > 0 {
		h.perPeer[s.Peer]--
		if h.perPeer[s.Peer] == 0 {
			delete(h.perPeer, s.Peer)
		}
	}
}

// NotifyAll wakes every subscriber. Slow consumers keep at most one pending
// ping: the backlog replay on wake-up covers anything missed, so Publish
// never blocks the sender.
func (h *Hub) NotifyAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		select {
		case s.C <- struct{}{}:
		default:
		}
	}
}

// NotifyPeers wakes only the named peers' subscribers. This is the fix for
// the broadcast wake-up storm: a direct message must not make every idle SSE
// receiver re-query the database. Duplicate names are coalesced.
func (h *Hub) NotifyPeers(peers ...string) {
	if h == nil || len(peers) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := make(map[string]struct{}, len(peers))
	for _, p := range peers {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		for s := range h.byPeer[p] {
			select {
			case s.C <- struct{}{}:
			default:
			}
		}
	}
}

// PushControl delivers one control event to a peer's live streams. "*" means
// every subscriber. Never blocks: control events are advisory except close,
// which also closes Done so the handler cannot miss it.
func (h *Hub) PushControl(peer string, ev ControlEvent) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if peer == "*" {
		for s := range h.subs {
			h.pushControlLocked(s, ev)
		}
		return
	}
	for s := range h.byPeer[peer] {
		h.pushControlLocked(s, ev)
	}
}

// BroadcastControl delivers one control event to every subscriber.
func (h *Hub) BroadcastControl(ev ControlEvent) {
	h.PushControl("*", ev)
}

func (h *Hub) pushControlLocked(s *Sub, ev ControlEvent) {
	select {
	case s.Ctrl <- ev:
	default:
		// Buffer full: the subscriber is not reading its control channel.
		// Nudges are lossy by design (the next wake-up or reconnect
		// re-queries). A close must survive: evict one queued event so the
		// terminal frame is not the one dropped, and close Done as a
		// backstop.
		if ev.Type == "close" {
			select {
			case <-s.Ctrl:
			default:
			}
			select {
			case s.Ctrl <- ev:
			default:
			}
			s.closeDone()
		}
	}
}

// Drain puts the hub in drain mode and tells every live stream to reconnect
// elsewhere. New subscriptions fail with ErrDraining. retryMs is the
// client-side reconnect hint carried in the close frame.
func (h *Hub) Drain(retryMs int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.draining = true
	ev := ControlEvent{
		Type: "close", Code: CodeDraining,
		Reason: "server draining", RetryMs: retryMs,
	}
	for s := range h.subs {
		h.pushControlLocked(s, ev)
		s.State = StateDrainOnly
		s.closeDone()
	}
}

// RecordWriteTimeout counts one frame write that missed its deadline.
func (h *Hub) RecordWriteTimeout() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.writeTimeoutsTotal++
	h.mu.Unlock()
}

// Stats returns a consistent snapshot for GET /admin/health.
func (h *Hub) Stats() HubStats {
	if h == nil {
		return HubStats{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	peers := 0
	for _, n := range h.perPeer {
		if n > 0 {
			peers++
		}
	}
	return HubStats{
		ConnectedPeers:     peers,
		ActiveStreams:      len(h.subs),
		FencedTotal:        h.fencedTotal,
		WriteTimeoutsTotal: h.writeTimeoutsTotal,
		Draining:           h.draining,
	}
}

// Counts returns (peer streams, total streams) for tests/metrics.
func (h *Hub) Counts(peer string) (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.perPeer[peer], len(h.subs)
}

// LivePeers returns the set of peers currently holding at least one
// stream. Used by the members console to show SSE vs polling (§4.4b).
// Nil hub → nil (callers treat as "all polling").
func (h *Hub) LivePeers() map[string]bool {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]bool{}
	for peer, n := range h.perPeer {
		if n > 0 {
			out[peer] = true
		}
	}
	return out
}
