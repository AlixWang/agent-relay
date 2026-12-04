package gateway

import (
	"net/http"
	"strings"
	"time"

	"github.com/AlixWang/agent-relay/internal/auth"
	"github.com/AlixWang/agent-relay/internal/store"
)

// handleCreateRun creates a Run. Agent callers always become the coordinator;
// the admin variant may name one (default "operator").
func (s *Server) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if !s.checkVersion(w, peer) {
		return
	}
	s.createRun(w, r, peer.ID, false)
}

func (s *Server) handleAdminCreateRun(w http.ResponseWriter, r *http.Request) {
	s.createRun(w, r, auth.OperatorID, true)
}

func (s *Server) createRun(w http.ResponseWriter, r *http.Request, defaultCoordinator string, allowCoordinator bool) {
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "runs are not available")
		return
	}
	var req struct {
		ID          string `json:"id"`
		Objective   string `json:"objective"`
		Coordinator string `json:"coordinator"`
		MaxDepth    int    `json:"max_depth"`
	}
	if r.ContentLength != 0 && !s.readJSON(w, r, &req) {
		return
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		id = auth.NewMessageID("run")
	} else if !auth.ValidID(id) {
		writeErr(w, 400, "bad run id")
		return
	}
	coordinator := strings.TrimSpace(req.Coordinator)
	if !allowCoordinator || coordinator == "" {
		coordinator = defaultCoordinator
	}
	now := time.Now().Unix()
	run, err := s.work.CreateRun(&store.Run{
		ID: id, Objective: strings.TrimSpace(req.Objective), Coordinator: coordinator,
		Status: "active", MaxDepth: req.MaxDepth, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		writeErr(w, 500, "create run: "+err.Error())
		return
	}
	s.notifyAdminEvent("run.created", map[string]any{"id": run.ID, "coordinator": run.Coordinator})
	writeJSON(w, 200, map[string]any{"ok": true, "run": run})
}

func (s *Server) handleListRuns(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if !s.checkVersion(w, peer) {
		return
	}
	s.listRuns(w, r, peer.ID)
}

func (s *Server) handleAdminListRuns(w http.ResponseWriter, r *http.Request) {
	s.listRuns(w, r, strings.TrimSpace(r.URL.Query().Get("participant")))
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request, participant string) {
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "runs are not available")
		return
	}
	p := parsePage(r)
	items, err := s.work.ListRuns(r.URL.Query().Get("status"), participant, p.Size, p.offset())
	if err != nil {
		writeErr(w, 500, "list runs: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "items": items})
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if !s.checkVersion(w, peer) {
		return
	}
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "runs are not available")
		return
	}
	id := r.PathValue("id")
	view, err := s.work.GetRunView(id)
	if err != nil {
		writeErr(w, 500, "run: "+err.Error())
		return
	}
	if view == nil || view.Run == nil {
		writeErr(w, 404, "run not found")
		return
	}
	participant := view.Run.Coordinator == peer.ID
	for _, t := range view.Tickets {
		if t.Assignee == peer.ID || t.Requester == peer.ID {
			participant = true
			break
		}
	}
	if !participant {
		writeErr(w, 403, "not a participant in this run")
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "run": view.Run, "tickets": view.Tickets, "deps": view.Deps,
	})
}

func (s *Server) handleAdminGetRun(w http.ResponseWriter, r *http.Request) {
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "runs are not available")
		return
	}
	s.writeRunView(w, r.PathValue("id"))
}

func (s *Server) writeRunView(w http.ResponseWriter, id string) {
	view, err := s.work.GetRunView(id)
	if err != nil {
		writeErr(w, 500, "run: "+err.Error())
		return
	}
	if view == nil || view.Run == nil {
		writeErr(w, 404, "run not found")
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "run": view.Run, "tickets": view.Tickets, "deps": view.Deps,
	})
}

func (s *Server) handleCancelRun(w http.ResponseWriter, r *http.Request) {
	peer, _ := s.authed(w, r)
	if peer == nil {
		return
	}
	if !s.checkVersion(w, peer) {
		return
	}
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "runs are not available")
		return
	}
	id := r.PathValue("id")
	view, err := s.work.GetRunView(id)
	if err != nil {
		writeErr(w, 500, "run: "+err.Error())
		return
	}
	if view == nil || view.Run == nil {
		writeErr(w, 404, "run not found")
		return
	}
	if view.Run.Coordinator != peer.ID {
		writeErr(w, 403, "only the run coordinator may cancel")
		return
	}
	s.cancelRun(w, id)
}

func (s *Server) handleAdminCancelRun(w http.ResponseWriter, r *http.Request) {
	if s.work == nil {
		writeErr(w, http.StatusServiceUnavailable, "runs are not available")
		return
	}
	s.cancelRun(w, r.PathValue("id"))
}

func (s *Server) cancelRun(w http.ResponseWriter, id string) {
	view, err := s.work.CancelRun(id)
	if err != nil {
		writeErr(w, 500, "cancel run: "+err.Error())
		return
	}
	if view == nil || view.Run == nil {
		writeErr(w, 404, "run not found")
		return
	}
	s.notifyAdminEvent("run.cancelled", map[string]any{"id": id})
	writeJSON(w, 200, map[string]any{
		"ok": true, "run": view.Run, "tickets": view.Tickets, "deps": view.Deps,
	})
}
