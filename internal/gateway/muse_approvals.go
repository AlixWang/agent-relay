package gateway

// muse_approvals.go is the admin-only decision surface for the R3 approval
// card. It intentionally accepts only one field (decision). Approval ids come
// from the path, never from the body; no agent-facing route exists.

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/AlixWang/agent-relay/internal/muse"
)

var chatApprovalDecisionFields = map[string]bool{"decision": true}

// readMuseApprovalJSON is the strict body whitelist for the decide endpoint.
// It deliberately does not reuse readMuseChatJSON: that helper rejects
// "decision" as a structured field, and the probe helper allows unrelated
// probe fields (chat_id/probe/variant) that this endpoint must not accept.
func (s *Server) readMuseApprovalJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 8*1024)
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeChatError(w, 413, "body_too_large", 0, "")
			return false
		}
		writeChatError(w, 400, "bad_json_body", 0, "")
		return false
	}
	for k := range raw {
		if !chatApprovalDecisionFields[k] {
			writeChatError(w, 400, "unknown_field", 0, "")
			return false
		}
	}
	b, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(b, dst) != nil {
		writeChatError(w, 400, "bad_json_body", 0, "")
		return false
	}
	return true
}

func museApprovalError(w http.ResponseWriter, err error) {
	var ce *muse.ChatAdmissionError
	if errors.As(err, &ce) {
		writeChatError(w, ce.Status, ce.Code, ce.RetryAfterSecs, ce.JobID)
		return
	}
	switch {
	case errors.Is(err, muse.ErrChatNotFound):
		writeChatError(w, 404, "unknown_chat", 0, "")
	case errors.Is(err, muse.ErrChatNotActive):
		writeChatError(w, 409, "chat_not_active", 0, "")
	case errors.Is(err, muse.ErrNotFound):
		writeChatError(w, 404, "unknown_muse_account", 0, "")
	default:
		writeChatError(w, 502, "muse_approval_failed", 0, "")
	}
}

func (s *Server) handleAdminMuseChatApprovalDecide(w http.ResponseWriter, r *http.Request) {
	if !s.museReady(w) {
		return
	}
	var req struct {
		Decision string `json:"decision"`
	}
	if !s.readMuseApprovalJSON(w, r, &req) {
		return
	}
	chatID := r.PathValue("id")
	res, err := s.muse.DecideApproval(r.Context(), chatID, r.PathValue("approval_id"), req.Decision)
	if err != nil {
		museApprovalError(w, err)
		return
	}
	out := map[string]any{
		"ok": true, "state": res.State, "chat_id": chatID,
	}
	if res.UpstreamStatus > 0 {
		out["upstream_status"] = res.UpstreamStatus
	}
	if res.Approval != nil {
		out["approval"] = res.Approval
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAdminMuseApprovalAccess(w http.ResponseWriter, r *http.Request) {
	if !s.museReady(w) {
		return
	}
	var req struct {
		Enabled *bool  `json:"enabled"`
		Reason  string `json:"reason"`
	}
	if !s.readMuseChatJSON(w, r, chatAccessFields, &req) {
		return
	}
	if req.Enabled == nil {
		writeChatError(w, 400, "enabled_required", 0, "")
		return
	}
	acct, err := s.muse.SetApprovalAccess(r.PathValue("id"), *req.Enabled, req.Reason, "admin")
	if err != nil {
		museChatError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "account": acct})
}
