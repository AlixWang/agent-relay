package stream

import "sync"

// AdminEvent is one console event delivered over GET /admin/events/stream.
// Type is "" for a normal event and "close" for a control frame (drain).
type AdminEvent struct {
	Type    string         `json:"type,omitempty"`
	Event   string         `json:"event,omitempty"`
	Data    map[string]any `json:"data,omitempty"`
	Code    CloseCode      `json:"code,omitempty"`
	Reason  string         `json:"reason,omitempty"`
	RetryMs int            `json:"retry_ms,omitempty"`
	Ts      int64          `json:"ts,omitempty"`
}

// AdminSub is one held admin console stream.
type AdminSub struct {
	C         chan AdminEvent
	Done      chan struct{}
	closeOnce sync.Once
}

func (s *AdminSub) closeDone() {
	s.closeOnce.Do(func() { close(s.Done) })
}

// AdminHub fans console events out to operator streams. It is separate from
// the peer hub on purpose: console events (message.created, ticket.updated,
// resource submissions) are operator-only and must never reach an assistant,
// and an admin stream must not consume a peer's stream budget.
type AdminHub struct {
	mu       sync.Mutex
	subs     map[*AdminSub]struct{}
	maxTotal int
	draining bool
}

// NewAdminHub creates the console hub. A non-positive limit defaults to 50.
func NewAdminHub(maxTotal int) *AdminHub {
	if maxTotal <= 0 {
		maxTotal = 50
	}
	return &AdminHub{subs: map[*AdminSub]struct{}{}, maxTotal: maxTotal}
}

// Subscribe registers one admin stream. The caller must Unsubscribe.
func (h *AdminHub) Subscribe() (*AdminSub, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.draining {
		return nil, ErrDraining
	}
	if len(h.subs) >= h.maxTotal {
		return nil, ErrTotalLimit
	}
	s := &AdminSub{C: make(chan AdminEvent, 8), Done: make(chan struct{})}
	h.subs[s] = struct{}{}
	return s, nil
}

// Unsubscribe removes an admin stream. Idempotent.
func (h *AdminHub) Unsubscribe(s *AdminSub) {
	if s == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[s]; !ok {
		return
	}
	delete(h.subs, s)
	s.closeDone()
}

// Publish sends one event to every console stream. Never blocks: a slow
// console drops the event (the console re-fetches on reconnect).
func (h *AdminHub) Publish(ev AdminEvent) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		select {
		case s.C <- ev:
		default:
		}
	}
}

// Drain tells every console stream the server is going away.
func (h *AdminHub) Drain(retryMs int) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.draining = true
	ev := AdminEvent{Type: "close", Code: CodeDraining, Reason: "server draining", RetryMs: retryMs}
	for s := range h.subs {
		select {
		case s.C <- ev:
		default:
			// Make room for the terminal event; a full buffer must not hide
			// the drain from the console.
			select {
			case <-s.C:
			default:
			}
			select {
			case s.C <- ev:
			default:
			}
		}
		s.closeDone()
	}
}

// Counts returns (streams, maxTotal) for tests and health.
func (h *AdminHub) Counts() (int, int) {
	if h == nil {
		return 0, 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs), h.maxTotal
}
