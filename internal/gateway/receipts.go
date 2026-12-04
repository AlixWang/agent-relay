package gateway

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
)

// Receipt is the machine-readable error envelope returned to agents. Existing
// ok/error fields stay first-class for old curl clients; the additional fields
// tell an LLM whether a retry is safe and what to do next.
type Receipt struct {
	OK             bool           `json:"ok"`
	Error          string         `json:"error"`
	Code           string         `json:"code,omitempty"`
	EffectsApplied bool           `json:"effects_applied"`
	Retryable      bool           `json:"retryable"`
	NextSteps      []string       `json:"next_steps"`
	NextAction     string         `json:"next_action,omitempty"`
	Data           map[string]any `json:"data,omitempty"`
}

type receiptSpec struct {
	effects bool
	retry   bool
	steps   []string
	action  string
}

// receiptSpecs is the single code → receipt policy table. Keeping it here
// prevents one handler from telling a client "retry" while another says
// "stop" for the same condition.
var receiptSpecs = map[string]receiptSpec{
	"assignment_fenced":          {steps: []string{"stop_writing", "escalate_to_human"}, action: "escalate"},
	"circuit_broken":             {steps: []string{"stop_retrying", "review_failures", "escalate_to_human"}, action: "escalate"},
	"delegation_depth_exceeded":  {steps: []string{"stop_delegating", "escalate_to_human"}, action: "escalate"},
	"cyclic_dependency":          {steps: []string{"fix_dependency_graph"}, action: "stop"},
	"dependency_failed":          {steps: []string{"inspect_dependency", "replan", "escalate_to_human"}, action: "escalate"},
	"waiting_deps":               {steps: []string{"wait_for_dependencies"}, action: "wait"},
	"decision_gate_pending":      {steps: []string{"wait_for_human_decision"}, action: "wait"},
	"decision_gate_conflict":     {steps: []string{"fetch_ticket", "reconcile_decision"}, action: "wait"},
	"not_claimable":              {steps: []string{"inspect_assignment", "escalate_to_human"}, action: "stop"},
	"run_not_active":             {steps: []string{"start_or_reopen_run"}, action: "stop"},
	"dag_limit_exceeded":         {steps: []string{"split_the_run", "escalate_to_human"}, action: "escalate"},
	"idempotency_conflict":       {steps: []string{"use_a_new_key", "inspect_prior_request"}, action: "stop"},
	"duplicate_id":               {effects: true, steps: []string{"treat_as_success"}, action: "stop"},
	"rate_limited":               {retry: true, steps: []string{"wait_retry_after", "retry"}, action: "retry"},
	"pre_auth_rate_limited":      {retry: true, steps: []string{"wait_retry_after", "retry"}, action: "retry"},
	"progress_throttled":         {retry: true, steps: []string{"wait", "retry"}, action: "retry"},
	"status_throttled":           {retry: true, steps: []string{"wait", "retry"}, action: "retry"},
	"permission_rate_limited":    {retry: true, steps: []string{"wait_for_open_permissions", "retry"}, action: "wait"},
	"loop_fuse_tripped":          {steps: []string{"stop", "escalate_to_human"}, action: "escalate"},
	"loop_guard":                 {steps: []string{"stop", "summarize", "escalate_to_human"}, action: "escalate"},
	"permission_already_decided": {effects: true, steps: []string{"treat_as_decided"}, action: "stop"},
	"status_already_terminal":    {effects: true, steps: []string{"treat_as_terminal"}, action: "stop"},
	"permission_expired":         {steps: []string{"request_again", "escalate_to_human"}, action: "reassign"},
	"bad_permission_ref":         {steps: []string{"fix_in_reply_to"}, action: "stop"},
	"ambiguous_recipient":        {steps: []string{"use_exact_peer_id"}, action: "stop"},
	"permission_not_authorized":  {steps: []string{"stop", "escalate_to_human"}, action: "stop"},
	"task_not_allowed":           {steps: []string{"ask_operator", "stop"}, action: "stop"},
	"bad_message":                {steps: []string{"fix_request"}, action: "stop"},
	"bad_dependency":             {steps: []string{"fix_dependency"}, action: "stop"},
	"unauthorized":               {steps: []string{"re_onboard"}, action: "re_onboard"},
	"protocol_outdated":          {steps: []string{"re_onboard", "upgrade_client"}, action: "re_onboard"},
	"forbidden":                  {steps: []string{"stop", "escalate_to_human"}, action: "stop"},
	"not_found":                  {steps: []string{"verify_id"}, action: "stop"},
	"bad_request":                {steps: []string{"fix_request"}, action: "stop"},
	"service_unavailable":        {retry: true, steps: []string{"wait", "retry"}, action: "retry"},
}

func receiptSpecFor(code string) receiptSpec {
	if sp, ok := receiptSpecs[code]; ok {
		return sp
	}
	return receiptSpec{steps: []string{"inspect_error"}, action: "stop"}
}

// writeReceipt emits the standard envelope. It is deliberately a package
// function so legacy writeErr paths can use the same shape without a Server.
func writeReceipt(w http.ResponseWriter, status int, code, msg string, data map[string]any) {
	if rw, ok := w.(interface{ receiptServer() *Server }); ok {
		if srv := rw.receiptServer(); srv != nil {
			srv.recordReceipt(code)
		}
	}
	sp := receiptSpecFor(code)
	steps := sp.steps
	if steps == nil {
		steps = []string{}
	}
	r := Receipt{
		OK: false, Error: msg, Code: code,
		EffectsApplied: sp.effects, Retryable: sp.retry,
		NextSteps: steps, NextAction: sp.action, Data: data,
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(r)
}

// writeReceipt is the Server-aware variant; the package writer records the
// metric through the response-writer wrapper so writeErr paths count too.
func (s *Server) writeReceipt(w http.ResponseWriter, status int, code, msg string, data map[string]any) {
	writeReceipt(w, status, code, msg, data)
}

func (s *Server) recordReceipt(code string) {
	if s == nil {
		return
	}
	s.receiptTotal.Add(1)
	if code == "" {
		code = "unknown"
	}
	v, _ := s.receiptCodes.LoadOrStore(code, &atomic.Int64{})
	v.(*atomic.Int64).Add(1)
}

func (s *Server) receiptSnapshot() (total int64, byCode map[string]int64) {
	if s == nil {
		return 0, map[string]int64{}
	}
	total = s.receiptTotal.Load()
	byCode = map[string]int64{}
	s.receiptCodes.Range(func(k, v any) bool {
		byCode[k.(string)] = v.(*atomic.Int64).Load()
		return true
	})
	return total, byCode
}

// defaultReceiptCode infers a stable code for legacy writeErr(status, msg)
// calls that do not already carry a domain code.
func defaultReceiptCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusRequestEntityTooLarge:
		return "bad_request"
	case http.StatusUpgradeRequired:
		return "protocol_outdated"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusServiceUnavailable:
		return "service_unavailable"
	default:
		return "bad_request"
	}
}

// metricsWriter carries the Server through legacy writeErr calls so every 4xx
// receipt feeds /admin/health, even when the handler does not use the
// Server-aware helper explicitly.
type metricsWriter struct {
	http.ResponseWriter
	s *Server
}

func (m *metricsWriter) receiptServer() *Server { return m.s }

func (m *metricsWriter) Flush() {
	if f, ok := m.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (m *metricsWriter) Unwrap() http.ResponseWriter { return m.ResponseWriter }

func (s *Server) metricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&metricsWriter{ResponseWriter: w, s: s}, r)
	})
}
