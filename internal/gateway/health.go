package gateway

import (
	"net/http"
	"time"
)

// handleAdminHealth is the operator-facing health view for the new
// projection/effects components. Existing /health stays a tiny public probe.
func (s *Server) handleAdminHealth(w http.ResponseWriter, r *http.Request) {
	body := map[string]any{"ok": true}
	if s.work != nil {
		body["work"] = map[string]any{"ready": s.work.Ready(), "last_error": s.work.LastError()}
	}
	if s.effects != nil {
		health, err := s.st.EffectStats(time.Now().Unix())
		if err != nil {
			writeErr(w, 500, "effect stats: "+err.Error())
			return
		}
		body["effects"] = map[string]any{
			"pending": health.Pending, "due": health.Due, "failed": health.Failed,
			"kinds": health.Kinds, "last_error": s.effects.LastError(),
		}
	}
	if s.guard != nil {
		body["policy_version"] = s.guard.PolicyVersion()
		body["policy_rules"] = s.guard.PolicyRules()
		if p, err := s.st.GetPolicyVersion(s.guard.PolicyVersion()); err == nil && p != nil {
			body["policy_snapshot"] = p
		}
	}
	// Transport health (ADR-0008): live stream counts, fencing/write-timeout
	// totals and the pre-auth rejection counter. Always present so the
	// console has a stable shape even before the first stream connects.
	streamBlock := map[string]any{
		"connected_peers": 0, "active_streams": 0,
		"fenced_total": int64(0), "write_timeouts_total": int64(0),
		"pre_auth_rejected_total": s.preAuth.RejectedTotal(), "draining": false,
	}
	if s.stream != nil {
		st := s.stream.Stats()
		streamBlock["connected_peers"] = st.ConnectedPeers
		streamBlock["active_streams"] = st.ActiveStreams
		streamBlock["fenced_total"] = st.FencedTotal
		streamBlock["write_timeouts_total"] = st.WriteTimeoutsTotal
		streamBlock["draining"] = st.Draining
	}
	body["stream"] = streamBlock
	storedKeys := 0
	if orch, err := s.st.CountOrchestrationStats(); err == nil {
		storedKeys = orch.IdempotencyKeys
		body["orchestration"] = map[string]any{
			"active_runs": orch.ActiveRuns, "waiting_deps_tickets": orch.WaitingDepsTickets,
			"circuit_broken_tickets": orch.CircuitBrokenTickets,
			"pending_decision_gates": orch.PendingDecisionGates,
		}
	}
	total, byCode := s.receiptSnapshot()
	body["receipts"] = map[string]any{"rejections_total": total, "by_code": byCode}
	body["idempotency"] = map[string]any{
		"replays_total": s.idemReplays.Load(), "conflicts_total": s.idemConflicts.Load(),
		"stored_keys": storedKeys,
	}
	writeJSON(w, 200, body)
}
