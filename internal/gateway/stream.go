package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/AlixWang/agent-relay/internal/store"
	"github.com/AlixWang/agent-relay/internal/stream"
)

// streamItem mirrors handlePull's per-message shape so SSE and poll clients
// share one parser. Keep both in sync.
func streamItemOf(m *store.Message) map[string]any {
	return map[string]any{
		"seq": m.Seq, "id": m.ID, "from": m.Sender, "to": m.Recipient,
		"kind": m.Kind, "in_reply_to": m.InReplyTo, "thread": m.RootID,
		"payload": m.Payload, "created_at": m.CreatedAt,
		"approval_state": m.ApprovalState,
		"status":         m.Status, "op": m.Op, "target": m.Target,
		"detail": m.Detail, "decision": m.Decision, "expires_at": m.ExpiresAt,
	}
}

// sseWriter owns one held response. Every write goes through here so the
// per-frame deadline (ADR-0008) cannot be forgotten on a new frame kind.
//
// The deadline is set before Write and cleared after Flush. When the
// ResponseWriter does not support deadlines (httptest.ResponseRecorder),
// http.ErrNotSupported is ignored: the write still happens, it just has no
// timeout. A real write error is counted and ends the stream.
type sseWriter struct {
	w       http.ResponseWriter
	fl      http.Flusher
	rc      *http.ResponseController
	timeout time.Duration
	onError func()
}

func newSSEWriter(w http.ResponseWriter, fl http.Flusher, timeout time.Duration, onError func()) *sseWriter {
	return &sseWriter{
		w: w, fl: fl, rc: http.NewResponseController(w),
		timeout: timeout, onError: onError,
	}
}

// write sends one already-formatted SSE frame (or comment) and flushes it.
func (sw *sseWriter) write(frame string) bool {
	if sw.timeout > 0 {
		if err := sw.rc.SetWriteDeadline(time.Now().Add(sw.timeout)); err != nil &&
			!errors.Is(err, http.ErrNotSupported) {
			// Not fatal: the connection may still accept the write. The
			// deadline is a safety net, not a correctness requirement.
		}
	}
	if _, err := sw.w.Write([]byte(frame)); err != nil {
		sw.fail()
		return false
	}
	if sw.fl != nil {
		sw.fl.Flush()
	}
	if sw.timeout > 0 {
		_ = sw.rc.SetWriteDeadline(time.Time{})
	}
	return true
}

func (sw *sseWriter) fail() {
	if sw.onError != nil {
		sw.onError()
	}
}

// handleStream serves GET /messages/stream (DESIGN §4.4b, ADR-0008).
//
// Two delivery modes share the endpoint:
//
//   - mode=cursor (default, also mode=""): the legacy since/Last-Event-ID
//     cursor. 100% backward compatible.
//   - mode=scope_head: per-scope FIFO. The store returns only the oldest
//     unacked message per scope above the read watermark, so one stalled
//     message blocks its own scope and nothing else. A per-connection
//     `emitted` map suppresses re-sending the same head on unrelated wake-ups
//     until the peer acks it.
//
// Optional exclusive=1 fences older connections of the same peer with a 4409
// control frame (single-live-receiver guarantee). conn_id is an optional
// client label.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	peer, tok := s.authed(w, r)
	if peer == nil {
		return
	}
	if !s.checkVersion(w, peer) {
		return
	}
	forID := r.URL.Query().Get("for")
	if forID == "" {
		forID = peer.ID
	}
	if forID != peer.ID {
		writeErr(w, 403, "for must match your authenticated identity")
		return
	}
	mode := r.URL.Query().Get("mode")
	switch mode {
	case "", "cursor", "scope_head":
	default:
		writeErr(w, 400, "mode must be cursor or scope_head")
		return
	}
	// Resume cursor: explicit ?since= wins, else Last-Event-ID, else 0.
	// Invalid values fall back to 0 (full replay, still bounded by limit).
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if r.URL.Query().Get("since") == "" {
		if lid := r.Header.Get("Last-Event-ID"); lid != "" {
			since, _ = strconv.ParseInt(lid, 10, 64)
		}
	}
	if s.stream == nil {
		writeErr(w, 503, "stream unavailable")
		return
	}
	exclusive := r.URL.Query().Get("exclusive")
	sub, err := s.stream.SubscribeWithOptions(forID, stream.SubscribeOptions{
		Exclusive: exclusive == "1" || exclusive == "true",
		ConnID:    r.URL.Query().Get("conn_id"),
	})
	if err != nil {
		switch {
		case errors.Is(err, stream.ErrDraining):
			w.Header().Set("Retry-After", "2")
			writeJSON(w, 503, map[string]any{"ok": false, "error": err.Error()})
		case errors.Is(err, stream.ErrPeerLimit), errors.Is(err, stream.ErrTotalLimit):
			w.Header().Set("Retry-After", "10")
			writeJSON(w, 429, map[string]any{"ok": false, "error": err.Error()})
		default:
			writeErr(w, 500, "stream failed")
		}
		return
	}
	defer s.stream.Unsubscribe(sub)

	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)

	timeout := time.Duration(s.cfg.StreamWriteTimeoutSecs) * time.Second
	sw := newSSEWriter(w, fl, timeout, func() { s.stream.RecordWriteTimeout() })

	keepalive := time.Duration(s.cfg.StreamKeepaliveSecs) * time.Second
	if keepalive <= 0 {
		keepalive = 20 * time.Second
	}
	ticker := time.NewTicker(keepalive)
	defer ticker.Stop()

	last := since
	emitted := map[string]int64{}
	writeMessage := func(m *store.Message) bool {
		item := streamItemOf(m)
		body, _ := json.Marshal(item)
		return sw.write(fmt.Sprintf("id: %d\nevent: message\nretry: 3000\ndata: %s\n\n", m.Seq, body))
	}
	writeControl := func(ev stream.ControlEvent) bool {
		body, _ := json.Marshal(ev)
		return sw.write("event: control\ndata: " + string(body) + "\n\n")
	}

	emit := func() bool {
		// Revalidate identity on every wake-up: a revoked token or a
		// suspended peer must drop the stream, not keep receiving. The close
		// reason travels in a control frame before the connection ends.
		if alive, code, reason := s.streamAlive(tok.ID, forID); !alive {
			writeControl(stream.ControlEvent{Type: "close", Code: code, Reason: reason})
			return false
		}
		if mode == "scope_head" {
			msgs, err := s.queue.ScopeHead(forID, 200)
			if err != nil {
				return true // transient DB error: stay open, retry next ping
			}
			for _, m := range msgs {
				key := store.ScopeKey(m)
				if key != "" && m.Seq <= emitted[key] {
					continue
				}
				if !writeMessage(m) {
					return false
				}
				if key != "" {
					emitted[key] = m.Seq
				}
				if m.Seq > last {
					last = m.Seq
				}
			}
			return true
		}
		// Drain, do not sample. A single Visible(forID, last, 200) call used
		// to leave a backlog deeper than 200 stranded until some unrelated
		// message arrived — with the stream otherwise quiet, forever.
		for {
			msgs, err := s.queue.Visible(forID, last, 200)
			if err != nil {
				return true // transient DB error: stay open, retry next ping
			}
			for _, m := range msgs {
				if !writeMessage(m) {
					return false
				}
				if m.Seq > last {
					last = m.Seq
				}
			}
			if len(msgs) < 200 {
				break
			}
		}
		return true
	}

	// Backlog first, then incremental.
	if !emit() {
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.C:
			if !emit() {
				return
			}
		case ev := <-sub.Ctrl:
			if !writeControl(ev) {
				return
			}
			if ev.Type == "close" {
				return
			}
		case <-sub.Done:
			// Drain what the hub queued (the close frame may have been
			// written before Done was observed) and leave.
			for {
				select {
				case ev := <-sub.Ctrl:
					if !writeControl(ev) {
						return
					}
				default:
					return
				}
			}
		case <-ticker.C:
			// Comment ping: keeps proxies alive, wakes nothing.
			if !sw.write(": ping\n\n") {
				return
			}
		}
	}
}

// streamAlive re-checks that the token behind a held stream is still valid
// and the peer still exists and unsuspended. Mid-stream revocation or
// suspension drops the connection with a structured close code so the client
// can distinguish "re-onboard" (4401) from "operator suspended me" (4403).
func (s *Server) streamAlive(tokID int64, peerID string) (bool, stream.CloseCode, string) {
	toks, err := s.st.ListTokensByPeer(peerID)
	if err != nil {
		return true, 0, "" // fail open on DB error; next loop retries
	}
	found := false
	for _, t := range toks {
		if t.ID == tokID && t.RevokedAt == 0 {
			found = true
			break
		}
	}
	if !found {
		return false, stream.CodeTokenRevoked, "token revoked or expired"
	}
	p, err := s.st.GetPeer(peerID)
	if err != nil {
		return true, 0, "" // fail open on DB error
	}
	if p == nil {
		return false, stream.CodeTokenRevoked, "peer deleted"
	}
	if p.Status == "suspended" {
		return false, stream.CodePeerSuspended, "peer suspended"
	}
	return true, 0, ""
}

// handleAdminEventsStream serves GET /admin/events/stream: the operator
// console's live event feed (message.created, message.acked, ticket.updated,
// resource submissions). Admin session only; no peer ever reads this.
func (s *Server) handleAdminEventsStream(w http.ResponseWriter, r *http.Request) {
	if s.adminStream == nil {
		writeErr(w, 503, "admin stream unavailable")
		return
	}
	sub, err := s.adminStream.Subscribe()
	if err != nil {
		if errors.Is(err, stream.ErrDraining) {
			w.Header().Set("Retry-After", "2")
			writeJSON(w, 503, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		w.Header().Set("Retry-After", "10")
		writeJSON(w, 429, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	defer s.adminStream.Unsubscribe(sub)

	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)

	timeout := time.Duration(s.cfg.StreamWriteTimeoutSecs) * time.Second
	onErr := func() {}
	if s.stream != nil {
		onErr = func() { s.stream.RecordWriteTimeout() }
	}
	sw := newSSEWriter(w, fl, timeout, onErr)

	keepalive := time.Duration(s.cfg.StreamKeepaliveSecs) * time.Second
	if keepalive <= 0 {
		keepalive = 20 * time.Second
	}
	ticker := time.NewTicker(keepalive)
	defer ticker.Stop()

	writeEvent := func(ev stream.AdminEvent) bool {
		body, _ := json.Marshal(ev)
		if ev.Type == "close" {
			return sw.write("event: control\ndata: " + string(body) + "\n\n")
		}
		return sw.write("event: admin\ndata: " + string(body) + "\n\n")
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-sub.C:
			if !writeEvent(ev) {
				return
			}
			if ev.Type == "close" {
				return
			}
		case <-sub.Done:
			for {
				select {
				case ev := <-sub.C:
					if !writeEvent(ev) {
						return
					}
				default:
					return
				}
			}
		case <-ticker.C:
			if !sw.write(": ping\n\n") {
				return
			}
		}
	}
}
