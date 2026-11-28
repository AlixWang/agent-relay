package muse

// chat_approvals.go is the R3 console approval card backend. It discovers
// pending Muse runtime approvals only while a direct-chat job is waiting,
// projects them into metadata-only view records, associates them with the
// current turn, and (when the member's approval switch is on) submits one
// operator-chosen deny/allow_once decision.
//
// Deliberate data boundary: payload, observed_command, cmdline_paths, reason,
// rich_explanation, file paths and any other upstream text are parsed only to
// be discarded. No such value enters a job snapshot, audit row or server log.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AlixWang/agent-relay/internal/store"
)

var (
	// chatApprovalPollInterval is deliberately independent from the ~2s
	// history poll: one approvals response is large, so the waiting job starts
	// at 10s and backs off on failures. Tests shorten these variables.
	chatApprovalPollInterval  = 10 * time.Second
	chatApprovalPollTimeout   = 9 * time.Second
	chatApprovalBackoffMax    = 60 * time.Second
	chatApprovalConfirmWindow = 30 * time.Second
	chatApprovalConfirmEvery  = 10 * time.Second
)

const (
	chatApprovalMaxItems         = 100
	chatApprovalMaxRoundIDs      = 128
	chatApprovalStatePending     = "pending"
	chatApprovalStateSubmitted   = "submitted"
	chatApprovalStateConfirmed   = "confirmed"
	chatApprovalStateUnconfirmed = "unconfirmed"
	chatApprovalStateConflict    = "conflict"
	chatApprovalStateFailed      = "failed"
)

// ChatApprovalView is the console-facing approval card record. It carries only
// metadata: no payload, command, reason, explanation or file path.
type ChatApprovalView struct {
	ApprovalID         string   `json:"approval_id"`
	Status             string   `json:"status"`
	State              string   `json:"state"`
	Method             string   `json:"method,omitempty"`
	Display            string   `json:"display,omitempty"`
	Path               string   `json:"path,omitempty"` // scheme://host for network methods only
	RequestExpiresAtMS int64    `json:"request_expires_at_ms,omitempty"`
	ScopeKeys          []string `json:"scope_keys"`
	DecisionOptions    []string `json:"decision_options"` // safe kinds only: deny, allow_once
	TurnGrantEligible  bool     `json:"turn_grant_eligible"`
	TurnDenyEligible   bool     `json:"turn_deny_eligible"`
	AllowOnce          bool     `json:"allow_once"`
	Deny               bool     `json:"deny"`
	Actionable         bool     `json:"actionable"`
	Association        string   `json:"association"` // round | session | unassociated
	AssociationReason  string   `json:"association_reason,omitempty"`
	Decision           string   `json:"decision,omitempty"`
	StatusChanged      bool     `json:"status_changed,omitempty"`
	AgentContinued     string   `json:"agent_continued,omitempty"` // yes | no | unknown
	Frozen             bool     `json:"frozen,omitempty"`
}

// ChatApprovalDecisionResult is the safe response of one decision request.
// State is "submitted" for a 2xx; it never claims the decision took effect.
type ChatApprovalDecisionResult struct {
	State          string            `json:"state"`
	UpstreamStatus int               `json:"upstream_status,omitempty"`
	Approval       *ChatApprovalView `json:"approval,omitempty"`
}

type chatApprovalScope struct {
	sessionScopeID       string
	threadID             string
	toolCallID           string
	messageID            string
	submissionMessageID  string
	streamOwnerMessageID string
	keys                 map[string]bool
}

type chatApprovalRecord struct {
	view         ChatApprovalView
	scope        chatApprovalScope
	hasOptions   bool
	offered      map[string]bool
	grantPresent bool
	denyPresent  bool
	grantOK      bool
	denyOK       bool
}

// approvalScopeKeyNames is the metadata-key list used when an upstream record
// carries scope fields at the top level (the full pending record shape) rather
// than in a nested scope object.
var approvalScopeKeyNames = []string{
	"session_scope_id", "thread_id", "tool_call_id", "message_id",
	"submission_message_id", "stream_owner_message_id",
	"request_id", "task_id", "agent_id", "root_agent_id",
	"root_message_execution_id", "runtime_request_trace",
	"requester_source", "resume_kind", "resume_strategy",
}

// parseChatApprovals accepts both the wrapped {ok,result:{...}} and bare
// envelope shapes, and both pending list names. It never returns an error for
// one malformed item: that item is skipped and the rest of the list remains
// available. Missing fields degrade the card to read-only in buildApprovalViews.
func parseChatApprovals(raw []byte) ([]chatApprovalRecord, error) {
	payload, _, err := unwrapMuseResultEnvelope(raw)
	if err != nil {
		return nil, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(payload, &top); err != nil {
		return nil, err
	}
	merged := map[string]*chatApprovalRecord{}
	order := make([]string, 0, 4)
	// Compact summaries first (they carry display/scope/options), then full
	// records fill any missing fields (method/eligibility/host/scheme/port).
	for _, key := range []string{"pending_approvals", "pending"} {
		rawList, ok := top[key]
		if !ok || len(rawList) == 0 || string(rawList) == "null" {
			continue
		}
		var list []json.RawMessage
		if err := json.Unmarshal(rawList, &list); err != nil {
			return nil, fmt.Errorf("muse approvals %s: %w", key, err)
		}
		for _, item := range list {
			rec, rerr := decodeChatApproval(item)
			if rerr != nil || rec == nil || rec.view.ApprovalID == "" {
				continue
			}
			id := rec.view.ApprovalID
			if existing := merged[id]; existing != nil {
				mergeChatApproval(existing, rec)
				continue
			}
			merged[id] = rec
			order = append(order, id)
		}
	}
	out := make([]chatApprovalRecord, 0, len(order))
	for _, id := range order {
		out = append(out, *merged[id])
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].view.ApprovalID < out[j].view.ApprovalID
	})
	return out, nil
}

func decodeChatApproval(raw json.RawMessage) (*chatApprovalRecord, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if len(m) == 0 {
		return nil, nil
	}
	id := approvalString(m["approval_id"])
	if id == "" {
		return nil, nil
	}
	status := strings.ToLower(approvalString(m["status"]))
	state := status
	if state == "" {
		state = "unknown"
	}
	rec := &chatApprovalRecord{
		view: ChatApprovalView{
			ApprovalID: id,
			Status:     status,
			State:      state,
			ScopeKeys:  []string{},
		},
		offered: map[string]bool{},
	}
	rec.view.Method = sanitizeApprovalMethod(approvalString(m["method"]))
	display := m["display"]
	if display == nil {
		display = m["display_name"]
	}
	rec.view.Display = approvalDisplayLabel(display)
	rec.view.RequestExpiresAtMS = approvalInt64(m["request_expires_at_ms"])
	rec.view.Path = approvalNetworkOrigin(m, rec.view.Method)
	rec.scope = approvalScopeFrom(m)

	opts, hasOpts := parseApprovalDecisionOptions(m["decision_options"])
	rec.hasOptions = hasOpts
	for _, kind := range opts {
		rec.offered[kind] = true
	}
	rec.grantOK, rec.grantPresent = approvalBoolField(m, "turn_grant_eligible")
	rec.denyOK, rec.denyPresent = approvalBoolField(m, "turn_deny_eligible")
	rec.recompute()
	return rec, nil
}

func (r *chatApprovalRecord) recompute() {
	r.view.TurnGrantEligible = r.grantPresent && r.grantOK
	r.view.TurnDenyEligible = r.denyPresent && r.denyOK
	r.view.AllowOnce = r.hasOptions && r.offered["allow_once"] && r.view.TurnGrantEligible
	r.view.Deny = r.hasOptions && r.offered["deny"] && r.view.TurnDenyEligible
	// Only the two decision kinds the product may ever send are exposed. In
	// particular allow_always (and any broader allow_*) is dropped here, even
	// if the upstream offered it, and never reaches the console.
	safe := make([]string, 0, 2)
	if r.hasOptions && r.offered["deny"] {
		safe = append(safe, ChatProbeDecisionDeny)
	}
	if r.hasOptions && r.offered["allow_once"] {
		safe = append(safe, ChatProbeDecisionAllowOnce)
	}
	r.view.DecisionOptions = safe
}

// mergeChatApproval fills missing compact/full fields from src. It never
// overwrites a value that is already present, so the compact summary's short
// display label wins over the full record's display_name.
func mergeChatApproval(dst, src *chatApprovalRecord) {
	if dst.view.Status == "" {
		dst.view.Status = src.view.Status
	}
	if dst.view.State == "" || dst.view.State == "unknown" {
		dst.view.State = src.view.State
	}
	if dst.view.Method == "" {
		dst.view.Method = src.view.Method
	}
	if dst.view.Display == "" {
		dst.view.Display = src.view.Display
	}
	if dst.view.Path == "" {
		dst.view.Path = src.view.Path
	}
	if dst.view.RequestExpiresAtMS == 0 {
		dst.view.RequestExpiresAtMS = src.view.RequestExpiresAtMS
	}
	if !dst.hasOptions && src.hasOptions {
		dst.hasOptions = true
		for k := range src.offered {
			dst.offered[k] = true
		}
	}
	if !dst.grantPresent && src.grantPresent {
		dst.grantPresent, dst.grantOK = true, src.grantOK
	}
	if !dst.denyPresent && src.denyPresent {
		dst.denyPresent, dst.denyOK = true, src.denyOK
	}
	mergeApprovalScope(&dst.scope, src.scope)
	keys := map[string]bool{}
	for _, k := range dst.view.ScopeKeys {
		keys[k] = true
	}
	for _, k := range src.view.ScopeKeys {
		keys[k] = true
	}
	dst.view.ScopeKeys = sortedApprovalKeys(keys)
	dst.recompute()
}

func mergeApprovalScope(dst *chatApprovalScope, src chatApprovalScope) {
	if dst.sessionScopeID == "" {
		dst.sessionScopeID = src.sessionScopeID
	}
	if dst.threadID == "" {
		dst.threadID = src.threadID
	}
	if dst.toolCallID == "" {
		dst.toolCallID = src.toolCallID
	}
	if dst.messageID == "" {
		dst.messageID = src.messageID
	}
	if dst.submissionMessageID == "" {
		dst.submissionMessageID = src.submissionMessageID
	}
	if dst.streamOwnerMessageID == "" {
		dst.streamOwnerMessageID = src.streamOwnerMessageID
	}
	if dst.keys == nil {
		dst.keys = map[string]bool{}
	}
	for k := range src.keys {
		dst.keys[k] = true
	}
}

func approvalScopeFrom(m map[string]any) chatApprovalScope {
	scope := chatApprovalScope{keys: map[string]bool{}}
	var nested map[string]any
	if raw, ok := m["scope"]; ok {
		if mm, ok := raw.(map[string]any); ok {
			nested = mm
			for k := range mm {
				scope.keys[k] = true
			}
		}
	}
	lookup := func(key string) string {
		if nested != nil {
			if v := approvalString(nested[key]); v != "" {
				return v
			}
		}
		if v := approvalString(m[key]); v != "" {
			// Only expose scope-like top-level keys to the console.
			scope.keys[key] = true
			return v
		}
		return ""
	}
	if nested == nil {
		for _, key := range approvalScopeKeyNames {
			if approvalString(m[key]) != "" {
				scope.keys[key] = true
			}
		}
	}
	scope.sessionScopeID = lookup("session_scope_id")
	scope.threadID = lookup("thread_id")
	scope.toolCallID = lookup("tool_call_id")
	scope.messageID = lookup("message_id")
	scope.submissionMessageID = lookup("submission_message_id")
	scope.streamOwnerMessageID = lookup("stream_owner_message_id")
	return scope
}

func sortedApprovalKeys(keys map[string]bool) []string {
	out := make([]string, 0, len(keys))
	for k := range keys {
		switch strings.ToLower(k) {
		case "", "payload", "observed_command", "cmdline_paths", "reason",
			"rich_explanation", "path", "body", "content":
			continue
		}
		out = append(out, k)
	}
	sort.Strings(out)
	if out == nil {
		return []string{}
	}
	return out
}

func parseApprovalDecisionOptions(raw any) ([]string, bool) {
	if raw == nil {
		return nil, false
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(list))
	for _, item := range list {
		kind := ""
		switch t := item.(type) {
		case string:
			kind = strings.ToLower(strings.TrimSpace(t))
		case map[string]any:
			kind = strings.ToLower(approvalString(t["kind"]))
		}
		if kind == "" || seen[kind] {
			continue
		}
		seen[kind] = true
		out = append(out, kind)
	}
	return out, true
}

func approvalBoolField(m map[string]any, key string) (bool, bool) {
	raw, ok := m[key]
	if !ok || raw == nil {
		return false, false
	}
	switch t := raw.(type) {
	case bool:
		return t, true
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "true", "1", "yes":
			return true, true
		case "false", "0", "no":
			return false, true
		}
	case float64:
		return t != 0, true
	case json.Number:
		n, err := t.Int64()
		return err == nil && n != 0, err == nil
	}
	return false, false
}

func approvalString(raw any) string {
	switch t := raw.(type) {
	case string:
		return strings.TrimSpace(t)
	case json.Number:
		return t.String()
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return ""
}

func approvalInt64(raw any) int64 {
	switch t := raw.(type) {
	case float64:
		if t <= 0 {
			return 0
		}
		return int64(t)
	case json.Number:
		n, err := t.Int64()
		if err != nil {
			return 0
		}
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n
	}
	return 0
}

func approvalDisplayLabel(raw any) string {
	switch t := raw.(type) {
	case string:
		return sanitizeApprovalLabel(t)
	case map[string]any:
		for _, key := range []string{"label", "label_text", "title", "name", "summary", "text"} {
			if s := approvalString(t[key]); s != "" {
				return sanitizeApprovalLabel(s)
			}
		}
	}
	return ""
}

func sanitizeApprovalLabel(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if n := len([]rune(s)); n > 120 {
		s = string([]rune(s)[:120])
	}
	return s
}

func sanitizeApprovalMethod(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if n := len(s); n > 40 {
		s = s[:40]
	}
	if s == "" {
		return ""
	}
	for _, r := range s {
		if (r < 'A' || r > 'Z') && r != '.' && r != '_' && r != '-' {
			return ""
		}
	}
	return s
}

// approvalNetworkOrigin returns scheme://host for the three network methods
// named in the brief. It drops path/query/fragment entirely so a file path or
// URL path can never be rendered. Other methods (including file tools) yield "".
func approvalNetworkOrigin(m map[string]any, method string) string {
	switch method {
	case "CONNECT", "GET", "POST":
	default:
		return ""
	}
	host := approvalString(m["host"])
	if host == "" {
		return ""
	}
	host = strings.TrimSpace(strings.SplitN(host, "/", 2)[0])
	host = strings.TrimSpace(strings.SplitN(host, "?", 2)[0])
	host = strings.TrimSpace(strings.SplitN(host, "#", 2)[0])
	if host == "" || strings.ContainsAny(host, "\x00\r\n \t@") {
		return ""
	}
	scheme := strings.ToLower(approvalString(m["scheme"]))
	if scheme == "" {
		if method == "CONNECT" {
			scheme = "tcp"
		} else {
			scheme = "https"
		}
	}
	if !approvalSchemeOK(scheme) {
		scheme = "https"
	}
	if port := approvalInt64(m["port"]); port > 0 {
		if _, _, err := net.SplitHostPort(host); err != nil {
			defaultPort := (scheme == "https" && port == 443) || (scheme == "http" && port == 80) ||
				(scheme == "tcp" && port == 443)
			if !defaultPort && port <= 65535 {
				host = net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(int(port)))
			}
		}
	}
	return scheme + "://" + host
}

func approvalSchemeOK(s string) bool {
	if s == "" || len(s) > 16 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '+' && r != '-' && r != '.' {
			return false
		}
	}
	return true
}

// associateChatApproval applies D4. A missing resolved session id or a scope
// mismatch is unassociated; a session-only match is read-only ("session"); a
// matching round-level message/tool id is decisible ("round"). It never falls
// back to time-based guessing.
func associateChatApproval(rec *chatApprovalRecord, job *ChatJob) (string, string) {
	if rec == nil || job == nil {
		return "unassociated", "no_record"
	}
	sid := job.resolvedSessionIDValue()
	if sid == "" {
		return "unassociated", "session_unresolved"
	}
	sc := rec.scope
	if sc.sessionScopeID == "" && sc.threadID == "" {
		return "unassociated", "scope_missing"
	}
	sessionOK := (sc.sessionScopeID != "" && sc.sessionScopeID == sid) ||
		(sc.threadID != "" && sc.threadID == sid)
	if !sessionOK {
		return "unassociated", "scope_mismatch"
	}
	hasMsg := sc.messageID != ""
	hasTool := sc.toolCallID != ""
	if !hasMsg && !hasTool {
		return "session", "session_only"
	}
	messageIDs, toolIDs, ambiguous := job.approvalRoundSnapshot()
	if ambiguous {
		return "unassociated", "round_ambiguous"
	}
	if hasMsg && !messageIDs[sc.messageID] {
		return "unassociated", "message_mismatch"
	}
	if hasTool && !toolIDs[sc.toolCallID] {
		return "unassociated", "tool_call_mismatch"
	}
	return "round", ""
}

func buildApprovalViews(records []chatApprovalRecord, job *ChatJob) []ChatApprovalView {
	out := make([]ChatApprovalView, 0, len(records))
	for i := range records {
		rec := &records[i]
		if rec.view.Status != "" && rec.view.Status != chatApprovalStatePending {
			continue
		}
		assoc, reason := associateChatApproval(rec, job)
		v := rec.view
		v.Association = assoc
		v.AssociationReason = reason
		// A record without an explicit pending status is not decisible: the
		// missing field degrades to read-only instead of guessing.
		pending := v.State == chatApprovalStatePending
		v.Actionable = pending && assoc == "round" && (v.AllowOnce || v.Deny)
		if v.ScopeKeys == nil {
			v.ScopeKeys = []string{}
		}
		if v.DecisionOptions == nil {
			v.DecisionOptions = []string{}
		}
		out = append(out, v)
		if len(out) >= chatApprovalMaxItems {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ApprovalID < out[j].ApprovalID })
	return out
}

// chatApprovalPoller is the waiting-job single-flight scheduler. One job has
// at most one approvals request in flight; the next attempt is skipped while
// the previous one is outstanding and failures back off exponentially.
type chatApprovalPoller struct {
	mu       sync.Mutex
	next     time.Time
	inFlight bool
	failures int
}

func (p *chatApprovalPoller) due(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.inFlight && (p.next.IsZero() || !now.Before(p.next))
}

func (p *chatApprovalPoller) begin(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inFlight {
		return false
	}
	p.inFlight = true
	return true
}

func (p *chatApprovalPoller) finish(now time.Time, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inFlight = false
	if ok {
		p.failures = 0
		p.next = now.Add(chatApprovalPollInterval)
		return
	}
	p.failures++
	backoff := chatApprovalPollInterval
	for i := 1; i < p.failures && backoff < chatApprovalBackoffMax; i++ {
		backoff *= 2
	}
	if backoff > chatApprovalBackoffMax {
		backoff = chatApprovalBackoffMax
	}
	p.next = now.Add(backoff)
}

func (p *chatApprovalPoller) deferFor(now time.Time, d time.Duration) {
	p.mu.Lock()
	p.next = now.Add(d)
	p.mu.Unlock()
}

func (s *Service) maybePollApprovals(ctx context.Context, sess chatSession, job *ChatJob, p *chatApprovalPoller) {
	if s == nil || sess == nil || job == nil || p == nil {
		return
	}
	now := time.Now()
	if !p.due(now) {
		return
	}
	if !s.chatApprovalEnabled(job.AccountID) {
		job.clearApprovals()
		p.deferFor(now, chatApprovalPollInterval)
		return
	}
	if !p.begin(now) {
		return
	}
	go s.pollApprovals(ctx, sess, job, p)
}

func (s *Service) pollApprovals(ctx context.Context, sess chatSession, job *ChatJob, p *chatApprovalPoller) {
	ok := false
	defer func() { p.finish(time.Now(), ok) }()
	probe, supported := sess.(chatProbeSession)
	if !supported {
		return
	}
	resp, err := callApprovalsService(ctx, probe, chatApprovalPollTimeout)
	if err != nil || resp == nil || resp.Status < 200 || resp.Status >= 300 {
		return
	}
	records, err := parseChatApprovals(resp.Body)
	if err != nil {
		return
	}
	if job.statusValue() != ChatStatusWaiting || job.cancelRequested() {
		return
	}
	if !s.chatApprovalEnabled(job.AccountID) {
		job.clearApprovals()
		ok = true
		return
	}
	job.setApprovals(buildApprovalViews(records, job))
	ok = true
}

func (s *Service) chatApprovalEnabled(accountID string) bool {
	if s == nil || accountID == "" {
		return false
	}
	a, err := s.st.GetMuseAccount(accountID)
	return err == nil && a != nil && a.Enabled && a.ApprovalEnabled
}

func (s *Service) fetchChatApprovalRecords(ctx context.Context, job *ChatJob) ([]chatApprovalRecord, error) {
	if job == nil {
		return nil, ErrChatNotFound
	}
	sess := job.currentSession()
	if sess == nil {
		return nil, ErrChatNotActive
	}
	probe, ok := sess.(chatProbeSession)
	if !ok {
		return nil, ErrChatNotActive
	}
	resp, err := callApprovalsService(ctx, probe, chatApprovalPollTimeout)
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.Status < 200 || resp.Status >= 300 {
		return nil, fmt.Errorf("muse approvals status %d", responseStatus(resp))
	}
	return parseChatApprovals(resp.Body)
}

func responseStatus(resp *appResponse) int {
	if resp == nil {
		return 0
	}
	return resp.Status
}

func (s *Service) refreshApprovalsForJob(ctx context.Context, job *ChatJob, overrideID, overrideState string) {
	records, err := s.fetchChatApprovalRecords(ctx, job)
	if err != nil {
		return
	}
	views := buildApprovalViews(records, job)
	if overrideID != "" {
		for i := range views {
			if views[i].ApprovalID == overrideID {
				views[i].State = overrideState
				views[i].Actionable = false
				break
			}
		}
	}
	job.setApprovals(views)
}

// DecideApproval is the single decision entry point. Validation order matters:
// malformed ids/decisions are rejected before any upstream call; account/job
// state is then checked; the approval is re-fetched and re-associated (TOCTOU);
// the deciding audit is written fail-closed; only then is sentinel called.
func (s *Service) DecideApproval(ctx context.Context, chatID, approvalID, decision string) (*ChatApprovalDecisionResult, error) {
	if s == nil {
		return nil, admissionErr(503, "muse_chat_disabled", 0)
	}
	chatID = strings.TrimSpace(chatID)
	approvalID = strings.TrimSpace(approvalID)
	decision = strings.ToLower(strings.TrimSpace(decision))
	if chatID == "" || !chatSessionIDPattern.MatchString(chatID) {
		return nil, admissionErr(400, "invalid_chat_id", 0)
	}
	if !chatApprovalIDPattern.MatchString(approvalID) {
		return nil, admissionErr(400, "invalid_approval_id", 0)
	}
	switch decision {
	case ChatProbeDecisionDeny, ChatProbeDecisionAllowOnce:
	case "allow_always":
		// Same service-layer guardrail as ProbeDecide: long-lived grants are
		// unreachable from the console, not merely hidden in the UI.
		return nil, admissionErr(400, "allow_always_forbidden", 0)
	default:
		return nil, admissionErr(400, "invalid_decision", 0)
	}

	job, err := s.activeChatJobForApproval(chatID)
	if err != nil {
		return nil, err
	}
	account, aerr := s.st.GetMuseAccount(job.AccountID)
	if aerr != nil {
		return nil, &ChatAdmissionError{Status: 500, Code: "muse_store_error"}
	}
	if account == nil {
		return nil, ErrNotFound
	}
	if !account.ApprovalEnabled {
		return nil, admissionErr(403, "muse_approval_access_required", 0)
	}
	if !account.Enabled {
		return nil, admissionErr(409, "muse_account_disabled", 0)
	}

	key := account.ID + "\x00" + approvalID
	s.approvalMu.Lock()
	if s.approvalDeciding == nil {
		s.approvalDeciding = map[string]bool{}
	}
	if s.approvalDeciding[key] {
		s.approvalMu.Unlock()
		return nil, admissionErr(409, "already_deciding", 0)
	}
	s.approvalDeciding[key] = true
	s.approvalMu.Unlock()
	defer func() {
		s.approvalMu.Lock()
		delete(s.approvalDeciding, key)
		s.approvalMu.Unlock()
	}()

	records, ferr := s.fetchChatApprovalRecords(ctx, job)
	if ferr != nil {
		if errors.Is(ferr, ErrChatNotActive) || errors.Is(ferr, ErrChatNotFound) {
			return nil, ErrChatNotActive
		}
		return nil, admissionErr(502, "muse_approval_unavailable", 0)
	}
	var rec *chatApprovalRecord
	for i := range records {
		if records[i].view.ApprovalID == approvalID {
			rec = &records[i]
			break
		}
	}
	if rec == nil || rec.view.State != chatApprovalStatePending {
		return nil, admissionErr(409, "approval_not_pending", 0)
	}
	assoc, _ := associateChatApproval(rec, job)
	if assoc != "round" {
		return nil, admissionErr(403, "approval_unassociated", 0)
	}
	switch decision {
	case ChatProbeDecisionDeny:
		if !rec.view.Deny {
			return nil, admissionErr(403, "decision_not_allowed", 0)
		}
	case ChatProbeDecisionAllowOnce:
		if !rec.view.AllowOnce {
			return nil, admissionErr(403, "decision_not_allowed", 0)
		}
	}
	// Re-check the switch after the TOCTOU re-fetch: an operator may have
	// turned it off while the list request was in flight.
	if !s.chatApprovalEnabled(job.AccountID) {
		return nil, admissionErr(403, "muse_approval_access_required", 0)
	}

	now := s.now().Unix()
	decidingDetail := fmt.Sprintf("chat=%s peer=%s approval=%s decision=%s scope_match=yes",
		chatAuditValue(chatID), chatAuditValue(job.PeerID), chatAuditValue(approvalID), chatAuditValue(decision))
	if err := s.st.AppendAudit("admin", "muse.chat.approval_deciding",
		truncate(decidingDetail, chatAuditDetail), now); err != nil {
		// Fail closed: without the "who tried to decide" row, no upstream call.
		log.Printf("muse chat: approval_deciding audit failed for %s: %v", approvalID, err)
		return nil, admissionErr(503, "muse_audit_unavailable", 0)
	}

	res, derr := s.ProbeDecide(ctx, chatID, approvalID, decision, ChatProbeVariantWithID)
	result := "transport"
	upstreamStatus := 0
	if res != nil {
		upstreamStatus = res.Status
		result = approvalResultClass(res.Status)
	}
	decidedDetail := fmt.Sprintf("chat=%s approval=%s decision=%s result=%s upstream_status=%d",
		chatAuditValue(chatID), chatAuditValue(approvalID), chatAuditValue(decision), result, upstreamStatus)
	if err := s.st.AppendAudit("system", "muse.chat.approval_decided",
		truncate(decidedDetail, chatAuditDetail), s.now().Unix()); err != nil {
		// The upstream decision already happened; never roll it back or hide it.
		log.Printf("muse chat: approval_decided audit failed for %s: %v", approvalID, err)
	}

	if derr != nil {
		var ce *ChatAdmissionError
		if errors.As(derr, &ce) {
			return nil, ce
		}
		if errors.Is(derr, ErrChatNotActive) || errors.Is(derr, ErrChatNotFound) {
			return nil, ErrChatNotActive
		}
		job.updateApprovalState(approvalID, chatApprovalStateFailed, decision, false, "")
		return nil, admissionErr(502, "muse_approval_unknown", 0)
	}
	switch {
	case upstreamStatus >= 200 && upstreamStatus < 300:
		// Make sure the response carries the current card even if the async
		// poller had not yet stored its first snapshot.
		view := rec.view
		view.Association = assoc
		view.Actionable = assoc == "round" && (view.AllowOnce || view.Deny)
		job.upsertApprovalView(view)
		job.updateApprovalState(approvalID, chatApprovalStateSubmitted, decision, false, "")
		s.startApprovalConfirmer(job, approvalID, decision)
		return &ChatApprovalDecisionResult{
			State: chatApprovalStateSubmitted, UpstreamStatus: upstreamStatus,
			Approval: job.approvalByID(approvalID),
		}, nil
	case upstreamStatus == http.StatusConflict:
		job.updateApprovalState(approvalID, chatApprovalStateConflict, decision, false, "")
		s.refreshApprovalsForJob(ctx, job, approvalID, chatApprovalStateConflict)
		return nil, admissionErr(409, "approval_conflict", 0)
	default:
		job.updateApprovalState(approvalID, chatApprovalStateFailed, decision, false, "")
		return nil, admissionErr(502, "muse_approval_failed", 0)
	}
}

func (s *Service) activeChatJobForApproval(chatID string) (*ChatJob, error) {
	s.chatMu.Lock()
	job := s.chatJobs[chatID]
	s.chatMu.Unlock()
	if job == nil {
		return nil, ErrChatNotFound
	}
	job.mu.Lock()
	terminal := isChatTerminal(job.Status)
	sess := job.session
	job.mu.Unlock()
	if terminal || sess == nil {
		return nil, ErrChatNotActive
	}
	return job, nil
}

func approvalResultClass(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "2xx"
	case status >= 400 && status < 500:
		return "4xx"
	case status >= 500:
		return "5xx"
	default:
		return "transport"
	}
}

func (s *Service) startApprovalConfirmer(job *ChatJob, approvalID, decision string) {
	if job == nil {
		return
	}
	go s.confirmApprovalDecision(job, approvalID, decision, job.LastSeqValue())
}

// confirmApprovalDecision re-reads the approval state and history for up to the
// 30s confirmation window. A 2xx alone never becomes "confirmed": the card
// shows confirmed only when the approval left pending AND the agent produced a
// new assistant/tool event. Otherwise it stays unconfirmed.
func (s *Service) confirmApprovalDecision(job *ChatJob, approvalID, decision string, baseSeq int64) {
	deadline := time.Now().Add(chatApprovalConfirmWindow)
	statusChanged := false
	continued := "unknown"
	for {
		if isChatTerminal(job.statusValue()) {
			break
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		wait := chatApprovalConfirmEvery
		if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		<-timer.C
		if isChatTerminal(job.statusValue()) {
			// Freeze at the last known state; the console must not poll again.
			break
		}
		if records, err := s.fetchChatApprovalRecords(context.Background(), job); err == nil {
			found := false
			for i := range records {
				if records[i].view.ApprovalID == approvalID {
					found = true
					if records[i].view.State != chatApprovalStatePending {
						statusChanged = true
					}
					break
				}
			}
			if !found {
				// A resolved decision disappears from the pending list.
				statusChanged = true
			}
		}
		continued = s.approvalAgentContinued(job, baseSeq)
		if statusChanged && continued == "yes" {
			break
		}
	}
	state := chatApprovalStateUnconfirmed
	if statusChanged && continued == "yes" {
		state = chatApprovalStateConfirmed
	}
	job.updateApprovalState(approvalID, state, decision, statusChanged, continued)
}

func (s *Service) approvalAgentContinued(job *ChatJob, baseSeq int64) string {
	if job == nil {
		return "unknown"
	}
	if r := job.replyValue(); r != nil {
		return "yes"
	}
	sess := job.currentSession()
	if sess == nil {
		return "unknown"
	}
	ctx, cancel := context.WithTimeout(context.Background(), chatApprovalPollTimeout)
	defer cancel()
	hist, err := sess.History(ctx, job.SessionID, 20, 0)
	if err != nil {
		return "unknown"
	}
	for _, ev := range hist.ChatEvents {
		if ev.Seq <= baseSeq {
			continue
		}
		if ev.EventName == "message.assistant" || strings.HasPrefix(ev.EventName, "tool.") {
			return "yes"
		}
	}
	return "no"
}

// SetApprovalAccess flips the per-member approval switch (D6). Enabling needs
// the same deploy/identity preconditions as chat access; disabling is always
// allowed and immediately clears any card snapshot for that account.
func (s *Service) SetApprovalAccess(accountID string, enabled bool, reason, actor string) (*Account, error) {
	if s == nil {
		return nil, admissionErr(503, "muse_chat_disabled", 0)
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		actor = "admin"
	}
	a, err := s.st.GetMuseAccount(accountID)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, ErrNotFound
	}
	now := s.now().Unix()
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "console"
	}
	action := "muse.chat.approval_access_revoke"
	if enabled {
		if !s.opts.DirectChatEnabled {
			return nil, admissionErr(409, "deploy_flag_off", 0)
		}
		if !a.Enabled {
			return nil, admissionErr(409, "muse_account_disabled", 0)
		}
		if a.AuthState == "needs_reauth" {
			return nil, admissionErr(409, "muse_needs_reauth", 0)
		}
		if a.AuthState != "ok" {
			return nil, admissionErr(409, "muse_account_unverified", 0)
		}
		action = "muse.chat.approval_access_grant"
	}
	detail := fmt.Sprintf("account=%s peer=%s by=%s reason=%s source=console",
		chatAuditValue(a.ID), chatAuditValue(a.PeerID), chatAuditValue(actor), chatAuditValue(reason))
	if err := s.st.SetMuseApprovalAccess(a.ID, enabled, actor, action,
		truncate(detail, chatAuditDetail), now); err != nil {
		return nil, err
	}
	if !enabled {
		s.clearApprovalsForAccount(a.ID)
	}
	return s.Get(a.ID)
}

func (s *Service) clearApprovalsForAccount(accountID string) {
	s.chatMu.Lock()
	jobs := make([]*ChatJob, 0, 4)
	for _, job := range s.chatJobs {
		if job.AccountID == accountID {
			jobs = append(jobs, job)
		}
	}
	s.chatMu.Unlock()
	for _, job := range jobs {
		job.clearApprovals()
	}
}

func (s *Service) auditApprovalAccessReset(a *store.MuseAccount, reason string, now int64) {
	if a == nil {
		return
	}
	detail := fmt.Sprintf("account=%s peer=%s reason=%s",
		chatAuditValue(a.ID), chatAuditValue(a.PeerID), chatAuditValue(reason))
	if err := s.st.AppendAudit("system", "muse.chat.approval_access_reset",
		truncate(detail, chatAuditDetail), now); err != nil {
		log.Printf("muse chat: audit approval_access_reset failed for %s: %v", a.ID, err)
	}
}

// --- ChatJob metadata helpers -------------------------------------------------

func (j *ChatJob) setResolvedSessionID(sid string) {
	j.mu.Lock()
	j.resolvedSID = strings.TrimSpace(sid)
	j.mu.Unlock()
}

func (j *ChatJob) resolvedSessionIDValue() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.resolvedSID != "" {
		return j.resolvedSID
	}
	if j.SessionID != "" {
		return j.SessionID
	}
	return ""
}

func (j *ChatJob) setUserMessageID(id string) {
	j.mu.Lock()
	j.userMessageID = strings.TrimSpace(id)
	j.mu.Unlock()
}

func (j *ChatJob) noteRoundEvents(events []chatEvent) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.roundMessageIDs == nil {
		j.roundMessageIDs = map[string]bool{}
	}
	if j.roundToolCallIDs == nil {
		j.roundToolCallIDs = map[string]bool{}
	}
	cutoff := j.UserSeq
	if cutoff <= 0 {
		cutoff = j.Baseline
	}
	for _, ev := range events {
		if ev.Seq < cutoff {
			continue
		}
		if ev.EventName == "message.user" && j.UserSeq > 0 && ev.Seq > j.UserSeq {
			// The member (or another writer) posted another user message while
			// this turn is open: round ownership is ambiguous, so no approval
			// from this window may become decisible.
			j.roundAmbiguous = true
		}
		mid := eventMessageID(ev)
		if ev.Seq == j.UserSeq && ev.EventName == "message.user" && mid != "" {
			j.userMessageID = mid
		}
		if ev.Seq > cutoff || (j.UserSeq == 0 && ev.Seq >= cutoff) {
			if mid != "" {
				addApprovalID(j.roundMessageIDs, mid)
			}
			addApprovalID(j.roundToolCallIDs, ev.ToolCallID)
			addApprovalID(j.roundToolCallIDs, ev.Payload.ToolCallID)
			addApprovalID(j.roundToolCallIDs, ev.CallID)
			addApprovalID(j.roundToolCallIDs, ev.Payload.CallID)
		}
	}
}

func addApprovalID(set map[string]bool, id string) {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 256 || len(set) >= chatApprovalMaxRoundIDs {
		return
	}
	set[id] = true
}

func (j *ChatJob) approvalRoundSnapshot() (map[string]bool, map[string]bool, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	msg := make(map[string]bool, len(j.roundMessageIDs)+1)
	for k := range j.roundMessageIDs {
		msg[k] = true
	}
	if j.userMessageID != "" {
		msg[j.userMessageID] = true
	}
	tool := make(map[string]bool, len(j.roundToolCallIDs))
	for k := range j.roundToolCallIDs {
		tool[k] = true
	}
	return msg, tool, j.roundAmbiguous
}

// setApprovals merges the latest upstream snapshot with local decision state.
// A card that is already submitting/submitted/confirmed must survive the
// moment its approval disappears from the pending list: the confirmer still
// needs a place to publish confirmed/unconfirmed. Pending cards that vanish
// upstream are dropped.
func (j *ChatJob) setApprovals(views []ChatApprovalView) {
	j.mu.Lock()
	defer j.mu.Unlock()
	previous := make(map[string]ChatApprovalView, len(j.approvals))
	for _, v := range j.approvals {
		previous[v.ApprovalID] = v
	}
	out := make([]ChatApprovalView, 0, len(views)+len(j.approvals))
	seen := make(map[string]bool, len(views))
	for _, v := range views {
		if v.ScopeKeys == nil {
			v.ScopeKeys = []string{}
		}
		if v.DecisionOptions == nil {
			v.DecisionOptions = []string{}
		}
		if old, ok := previous[v.ApprovalID]; ok && old.State != "" && old.State != chatApprovalStatePending {
			v.State = old.State
			v.Decision = old.Decision
			v.StatusChanged = old.StatusChanged
			v.AgentContinued = old.AgentContinued
			v.Actionable = false
		}
		out = append(out, v)
		seen[v.ApprovalID] = true
	}
	for _, old := range j.approvals {
		if seen[old.ApprovalID] || old.State == "" || old.State == chatApprovalStatePending {
			continue
		}
		out = append(out, old)
	}
	j.approvals = out
}

func (j *ChatJob) clearApprovals() {
	j.mu.Lock()
	j.approvals = nil
	j.mu.Unlock()
}

func (j *ChatJob) approvalViewsLocked() []ChatApprovalView {
	out := make([]ChatApprovalView, 0, len(j.approvals))
	terminal := isChatTerminal(j.Status)
	for _, v := range j.approvals {
		if v.ScopeKeys == nil {
			v.ScopeKeys = []string{}
		}
		if v.DecisionOptions == nil {
			v.DecisionOptions = []string{}
		}
		if terminal {
			v.Frozen = true
			v.Actionable = false
		}
		out = append(out, v)
	}
	return out
}

func (j *ChatJob) upsertApprovalView(v ChatApprovalView) {
	if v.ApprovalID == "" {
		return
	}
	if v.ScopeKeys == nil {
		v.ScopeKeys = []string{}
	}
	if v.DecisionOptions == nil {
		v.DecisionOptions = []string{}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := range j.approvals {
		if j.approvals[i].ApprovalID != v.ApprovalID {
			continue
		}
		// Preserve a state already advanced by a concurrent confirmer.
		if j.approvals[i].State != "" && j.approvals[i].State != chatApprovalStatePending {
			v.State = j.approvals[i].State
			v.Decision = j.approvals[i].Decision
			v.StatusChanged = j.approvals[i].StatusChanged
			v.AgentContinued = j.approvals[i].AgentContinued
		}
		j.approvals[i] = v
		return
	}
	j.approvals = append(j.approvals, v)
}

func (j *ChatJob) updateApprovalState(approvalID, state, decision string, statusChanged bool, continued string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := range j.approvals {
		if j.approvals[i].ApprovalID != approvalID {
			continue
		}
		j.approvals[i].State = state
		if decision != "" {
			j.approvals[i].Decision = decision
		}
		j.approvals[i].StatusChanged = statusChanged
		if continued != "" {
			j.approvals[i].AgentContinued = continued
		}
		if state != chatApprovalStatePending {
			j.approvals[i].Actionable = false
		}
		return
	}
}

func (j *ChatJob) approvalByID(approvalID string) *ChatApprovalView {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := range j.approvals {
		if j.approvals[i].ApprovalID == approvalID {
			v := j.approvals[i]
			if v.ScopeKeys == nil {
				v.ScopeKeys = []string{}
			}
			if v.DecisionOptions == nil {
				v.DecisionOptions = []string{}
			}
			return &v
		}
	}
	return nil
}

func (j *ChatJob) replyValue() *ChatReply {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.Reply
}
