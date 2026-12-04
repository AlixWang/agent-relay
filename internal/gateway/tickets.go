package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/AlixWang/agent-relay/internal/store"
	"github.com/AlixWang/agent-relay/internal/work"
)

// handleAdminTickets lists projected work items. Admin-only: this is a
// read model over messages the admin can already inspect.
func (s *Server) handleAdminTickets(w http.ResponseWriter, r *http.Request) {
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	p := parsePage(r)
	q := r.URL.Query()
	f := store.TicketFilter{
		Stage:    q.Get("stage"),
		State:    q.Get("state"),
		Assignee: q.Get("assignee"),
		Q:        q.Get("q"),
	}
	items, total, err := s.work.List(f, p.Size, p.offset())
	if err != nil {
		writeErr(w, 500, "list tickets: "+err.Error())
		return
	}
	body := withMeta(map[string]any{
		"ok":    true,
		"ready": s.work.Ready(),
		"items": items,
	}, p, total)
	writeJSON(w, 200, body)
}

// handleAdminAttention returns the "what needs a person now" queue plus
// per-stage counts. The work service owns both so this handler stays a thin
// HTTP shell.
func (s *Server) handleAdminAttention(w http.ResponseWriter, r *http.Request) {
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	p := parsePage(r)
	page, err := s.work.AttentionPage(p.Size)
	if err != nil {
		writeErr(w, 500, "attention: "+err.Error())
		return
	}
	body := withMeta(map[string]any{
		"ok":     true,
		"ready":  s.work.Ready(),
		"counts": page.Counts,
		"items":  page.Items,
	}, p, page.Total)
	writeJSON(w, 200, body)
}

// handleMyTickets is the agent-facing read of its own work items. It is a
// projection over messages the peer already received or sent; no admin data
// leaks because the filter is forced to the authenticated identity.
func (s *Server) handleMyTickets(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	p := parsePage(r)
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" {
		state = "open"
	}
	items, total, err := s.work.List(store.TicketFilter{
		Stage: q.Get("stage"), State: state, Assignee: peer.ID, Q: q.Get("q"),
	}, p.Size, p.offset())
	if err != nil {
		writeErr(w, 500, "list tickets: "+err.Error())
		return
	}
	body := withMeta(map[string]any{"ok": true, "items": items}, p, total)
	writeJSON(w, 200, body)
}

// handleMyTicket returns one ticket owned by the authenticated peer.
func (s *Server) handleMyTicket(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "bad ticket id")
		return
	}
	t, err := s.work.Get(id)
	if err != nil {
		writeErr(w, 500, "ticket: "+err.Error())
		return
	}
	if t == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	if t.Assignee != peer.ID {
		writeErr(w, 403, "ticket is assigned to another peer")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "ticket": t})
}

// handleAdminReassign is the operator's explicit reassignment command.
func (s *Server) handleAdminReassign(w http.ResponseWriter, r *http.Request) {
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "bad ticket id")
		return
	}
	var req struct {
		Assignee  string `json:"assignee"`
		LeaseSecs int64  `json:"lease_secs"`
	}
	if !s.readJSON(w, r, &req) {
		return
	}
	if req.Assignee == "" {
		writeErr(w, 400, "assignee is required")
		return
	}
	if peer, _ := s.st.GetPeer(req.Assignee); peer == nil {
		writeErr(w, 404, "unknown assignee")
		return
	}
	t, err := s.work.Reassign(id, req.Assignee, req.LeaseSecs)
	if errors.Is(err, work.ErrCircuitBroken) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok": false, "code": "circuit_broken",
			"error": "circuit_broken: use /admin/tickets/{id}/reopen after review",
		})
		return
	}
	if err != nil {
		s.writeWorkError(w, err)
		return
	}
	if t == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	// The new assignee must learn about the work immediately; the old
	// assignee's stream stays untouched (it no longer owns the ticket).
	s.notifyPeers(req.Assignee)
	s.notifyAdminEvent("ticket.updated", map[string]any{
		"id": id, "assignee": req.Assignee, "stage": t.Stage, "state": t.State,
	})
	writeJSON(w, 200, map[string]any{"ok": true, "ticket": t})
}

// handleMyTicketSubscription lets an assignee follow a related thread for
// context (mode=context) or keep the own thread subscribed. The projector's
// privacy predicate rejects peers who are not participants.
func (s *Server) handleMyTicketSubscription(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "bad ticket id")
		return
	}
	var req struct {
		ThreadRoot string `json:"thread_root"`
		Mode       string `json:"mode"`
	}
	if !s.readJSON(w, r, &req) {
		return
	}
	if req.ThreadRoot == "" {
		writeErr(w, 400, "thread_root is required")
		return
	}
	t, err := s.work.Subscribe(id, peer.ID, req.ThreadRoot, req.Mode)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if t == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "ticket": t})
}

// ticketID parses the {id} path value shared by every ticket command.
func ticketID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

// writeWorkError maps the orchestration sentinels to stable HTTP codes. Every
// rejection is machine-readable so an agent can decide wait/replan/escalate.
func (s *Server) writeWorkError(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	code := ""
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, work.ErrCircuitBroken), errors.Is(err, store.ErrCircuitBroken):
		code, status = "circuit_broken", http.StatusConflict
	case errors.Is(err, store.ErrNotClaimable):
		code, status = "not_claimable", http.StatusConflict
	case errors.Is(err, store.ErrWaitingDeps):
		code, status = "waiting_deps", http.StatusConflict
	case errors.Is(err, store.ErrAssignmentFenced):
		code, status = "assignment_fenced", http.StatusConflict
	case errors.Is(err, store.ErrDecisionGateConflict):
		code, status = "decision_gate_conflict", http.StatusConflict
	default:
		msg := err.Error()
		switch {
		case len(msg) >= 17 && msg[:17] == "cyclic_dependency":
			code, status = "cyclic_dependency", http.StatusConflict
		case len(msg) >= 14 && msg[:14] == "bad_dependency":
			code, status = "bad_dependency", http.StatusBadRequest
		case len(msg) >= 18 && msg[:18] == "dag_limit_exceeded":
			code, status = "dag_limit_exceeded", http.StatusConflict
		}
	}
	if code == "" {
		writeErr(w, status, err.Error())
		return
	}
	s.writeReceipt(w, status, code, err.Error(), nil)
}

func (s *Server) handleMyTicketClaim(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	id, ok := ticketID(r)
	if !ok {
		writeErr(w, 400, "bad ticket id")
		return
	}
	var req struct {
		LeaseSecs int64 `json:"lease_secs"`
	}
	if r.ContentLength != 0 && !s.readJSON(w, r, &req) {
		return
	}
	t, err := s.work.Claim(id, peer.ID, req.LeaseSecs)
	if err != nil {
		s.writeWorkError(w, err)
		return
	}
	if t == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	s.notifyAdminEvent("ticket.claimed", map[string]any{"id": id, "assignee": peer.ID})
	writeJSON(w, 200, map[string]any{"ok": true, "ticket": t})
}

func (s *Server) handleMyTicketRenew(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	id, ok := ticketID(r)
	if !ok {
		writeErr(w, 400, "bad ticket id")
		return
	}
	var req struct {
		AssignmentID int64 `json:"assignment_id"`
		FenceEpoch   int64 `json:"fence_epoch"`
		LeaseSecs    int64 `json:"lease_secs"`
	}
	if r.ContentLength != 0 && !s.readJSON(w, r, &req) {
		return
	}
	t, err := s.work.Renew(id, peer.ID, req.AssignmentID, req.FenceEpoch, req.LeaseSecs)
	if err != nil {
		s.writeWorkError(w, err)
		return
	}
	if t == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "ticket": t})
}

func (s *Server) handleMyTicketAbandon(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	id, ok := ticketID(r)
	if !ok {
		writeErr(w, 400, "bad ticket id")
		return
	}
	t, err := s.work.Get(id)
	if err != nil || t == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	if t.Assignee != peer.ID {
		prior, err := s.st.WasPriorAssignee(id, peer.ID)
		if err != nil {
			s.writeWorkError(w, err)
			return
		}
		if prior {
			s.writeWorkError(w, store.ErrAssignmentFenced)
			return
		}
		writeErr(w, 403, "ticket is assigned to another peer")
		return
	}
	t, err = s.work.Abandon(id)
	if err != nil {
		s.writeWorkError(w, err)
		return
	}
	s.notifyAdminEvent("ticket.abandoned", map[string]any{"id": id, "assignee": peer.ID})
	writeJSON(w, 200, map[string]any{"ok": true, "ticket": t})
}

func (s *Server) handleMyTicketDeps(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	id, ok := ticketID(r)
	if !ok {
		writeErr(w, 400, "bad ticket id")
		return
	}
	t, err := s.work.Get(id)
	if err != nil || t == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	allowed := t.Assignee == peer.ID || t.Requester == peer.ID
	if !allowed && t.RunID != "" {
		run, err := s.st.GetRun(t.RunID)
		if err != nil {
			s.writeWorkError(w, err)
			return
		}
		if run != nil && run.Coordinator == peer.ID {
			allowed = true
		}
	}
	if !allowed {
		writeErr(w, 403, "only the assignee, requester, or run coordinator may edit dependencies")
		return
	}
	s.addTicketDep(w, r, id)
}

func (s *Server) handleAdminTicketAbandon(w http.ResponseWriter, r *http.Request) {
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	id, ok := ticketID(r)
	if !ok {
		writeErr(w, 400, "bad ticket id")
		return
	}
	t, err := s.work.Abandon(id)
	if err != nil {
		s.writeWorkError(w, err)
		return
	}
	if t == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	s.notifyAdminEvent("ticket.abandoned", map[string]any{"id": id, "by": "admin"})
	writeJSON(w, 200, map[string]any{"ok": true, "ticket": t})
}

func (s *Server) handleAdminTicketReopen(w http.ResponseWriter, r *http.Request) {
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	id, ok := ticketID(r)
	if !ok {
		writeErr(w, 400, "bad ticket id")
		return
	}
	var req struct {
		Assignee  string `json:"assignee"`
		LeaseSecs int64  `json:"lease_secs"`
	}
	if r.ContentLength != 0 && !s.readJSON(w, r, &req) {
		return
	}
	t, err := s.work.Reopen(id, req.Assignee, req.LeaseSecs)
	if err != nil {
		s.writeWorkError(w, err)
		return
	}
	if t == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	s.notifyPeers(t.Assignee)
	s.notifyAdminEvent("ticket.reopened", map[string]any{"id": id, "assignee": t.Assignee})
	writeJSON(w, 200, map[string]any{"ok": true, "ticket": t})
}

func (s *Server) handleAdminTicketDeps(w http.ResponseWriter, r *http.Request) {
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	id, ok := ticketID(r)
	if !ok {
		writeErr(w, 400, "bad ticket id")
		return
	}
	s.addTicketDep(w, r, id)
}

func (s *Server) addTicketDep(w http.ResponseWriter, r *http.Request, id int64) {
	var req struct {
		DependsOnTicketID int64  `json:"depends_on_ticket_id"`
		Condition         string `json:"condition"`
	}
	if !s.readJSON(w, r, &req) {
		return
	}
	if req.DependsOnTicketID <= 0 {
		writeErr(w, 400, "depends_on_ticket_id is required")
		return
	}
	t, err := s.work.AddDep(id, req.DependsOnTicketID, req.Condition)
	if err != nil {
		s.writeWorkError(w, err)
		return
	}
	if t == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	s.notifyAdminEvent("ticket.deps_updated", map[string]any{"id": id, "depends_on": req.DependsOnTicketID})
	writeJSON(w, 200, map[string]any{"ok": true, "ticket": t})
}

// ticketActorAllowed reports whether peerID may request a Decision Gate for a
// ticket: its assignee, requester, or the coordinator of its Run.
func (s *Server) ticketActorAllowed(t *store.Ticket, peerID string) (bool, error) {
	if t == nil {
		return false, nil
	}
	if t.Assignee == peerID || t.Requester == peerID {
		return true, nil
	}
	if t.RunID == "" {
		return false, nil
	}
	run, err := s.st.GetRun(t.RunID)
	if err != nil {
		return false, err
	}
	return run != nil && run.Coordinator == peerID, nil
}

// handleMyTicketDecisionGate lets an assignee/requester/coordinator request a
// human decision. Agents can request but never approve or reject.
func (s *Server) handleMyTicketDecisionGate(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	id, ok := ticketID(r)
	if !ok {
		writeErr(w, 400, "bad ticket id")
		return
	}
	t, err := s.work.Get(id)
	if err != nil || t == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	allowed, err := s.ticketActorAllowed(&t.Ticket, peer.ID)
	if err != nil {
		s.writeWorkError(w, err)
		return
	}
	if !allowed {
		if prior, _ := s.st.WasPriorAssignee(id, peer.ID); prior {
			s.writeWorkError(w, store.ErrAssignmentFenced)
			return
		}
		writeErr(w, 403, "only the assignee, requester, or run coordinator may request a decision")
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 && !s.readJSON(w, r, &req) {
		return
	}
	v, err := s.work.RequestDecisionGate(id, peer.ID, req.Reason)
	if err != nil {
		s.writeWorkError(w, err)
		return
	}
	if v == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	now := time.Now().Unix()
	_ = s.st.AppendAudit(peer.ID, "ticket.decision_gate_requested",
		fmt.Sprintf("ticket=%d reason=%s", id, req.Reason), now)
	s.notifyAdminEvent("ticket.updated", map[string]any{
		"id": id, "decision_gate": v.DecisionGate, "stage": v.Stage, "state": v.State,
	})
	writeJSON(w, 200, map[string]any{"ok": true, "ticket": v})
}

// handleAdminTicketDecisionGate is the operator's request/approve/reject API.
func (s *Server) handleAdminTicketDecisionGate(w http.ResponseWriter, r *http.Request) {
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "work items are not available")
		return
	}
	id, ok := ticketID(r)
	if !ok {
		writeErr(w, 400, "bad ticket id")
		return
	}
	var req struct {
		Action  string `json:"action"`
		Approve bool   `json:"approve"`
		Reason  string `json:"reason"`
	}
	if !s.readJSON(w, r, &req) {
		return
	}
	action := strings.TrimSpace(req.Action)
	if action == "" {
		if req.Approve {
			action = "approve"
		} else {
			action = "reject"
		}
	}
	var (
		v   *work.TicketView
		err error
	)
	switch action {
	case "request":
		v, err = s.work.RequestDecisionGate(id, "admin", req.Reason)
	case "approve":
		v, err = s.work.DecideDecisionGate(id, true, "admin", req.Reason)
	case "reject":
		v, err = s.work.DecideDecisionGate(id, false, "admin", req.Reason)
	default:
		writeErr(w, 400, "action must be request|approve|reject")
		return
	}
	if err != nil {
		s.writeWorkError(w, err)
		return
	}
	if v == nil {
		writeErr(w, 404, "ticket not found")
		return
	}
	now := time.Now().Unix()
	auditAction := "ticket.decision_gate_requested"
	switch action {
	case "approve":
		auditAction = "ticket.decision_gate_approved"
	case "reject":
		auditAction = "ticket.decision_gate_rejected"
	}
	_ = s.st.AppendAudit("admin", auditAction,
		fmt.Sprintf("ticket=%d reason=%s", id, req.Reason), now)
	if action == "approve" {
		s.notifyPeers(v.Assignee)
	}
	s.notifyAdminEvent("ticket.updated", map[string]any{
		"id": id, "decision_gate": v.DecisionGate, "stage": v.Stage,
		"state": v.State, "action": action,
	})
	writeJSON(w, 200, map[string]any{"ok": true, "ticket": v})
}
