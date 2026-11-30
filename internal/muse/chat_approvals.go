package muse

// chat_approvals.go is the R3 console approval card backend. It discovers
// pending Muse runtime approvals only while a direct-chat job is waiting,
// projects them into metadata-only view records, associates them with the
// current turn, and (when the member's approval switch is on) submits one
// operator-chosen deny/allow_once/allow_always decision.
//
// The old D8 red line said the console would never offer allow_always. The
// user explicitly overturned it on 2026-11-29 10:54 ("the card must have both
// allow once and always allow, not only allow once"), after the native Muse
// card was confirmed to offer allow_once even when turn_grant_eligible=false.
// This is an intentional product decision, not a silent relaxation of the
// guardrail.
//
// Deliberate data boundary: payload, observed_command, cmdline_paths, reason,
// rich_explanation, file paths and any other upstream text are parsed only to
// be discarded. No such value enters a job snapshot, audit row or server log.

import (
	"bytes"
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
	chatApprovalStateExpired     = "expired"

	// chatApprovalReasonSessionSinglePending is the only association reason
	// that makes a session-level card decidable. It means: the session check
	// passed, the round/tool ids did not match, exactly one approval is pending
	// in this session, and that approval was requested inside this round's
	// window. The UI labels the binding as session-level, not tool-call-level.
	chatApprovalReasonSessionSinglePending = "session_single_pending"
)

// ChatApprovalView is the console-facing approval card record. It carries only
// metadata: no payload, command, reason, explanation or file path.
type ChatApprovalView struct {
	ApprovalID         string   `json:"approval_id"`
	Status             string   `json:"status"`
	State              string   `json:"state"`
	Method             string   `json:"method,omitempty"`
	Path               string   `json:"path,omitempty"` // scheme://host for network methods only
	RequestExpiresAtMS int64    `json:"request_expires_at_ms,omitempty"`
	ScopeKeys          []string `json:"scope_keys"`
	DecisionOptions    []string `json:"decision_options"` // safe kinds only: deny, allow_once, allow_always
	TurnGrantEligible  bool     `json:"turn_grant_eligible"`
	TurnDenyEligible   bool     `json:"turn_deny_eligible"`
	AllowOnce          bool     `json:"allow_once"`
	AllowAlways        bool     `json:"allow_always"`
	Deny               bool     `json:"deny"`
	Actionable         bool     `json:"actionable"`
	Association        string   `json:"association"` // round | session | unassociated
	// AssociationReason is empty for an exact round match. On a decidable
	// session-level card it is "session_single_pending"; every other value is a
	// read-only diagnostic (session_only, message_mismatch, tool_call_mismatch).
	AssociationReason string `json:"association_reason,omitempty"`
	Decision          string `json:"decision,omitempty"`
	StatusChanged     bool   `json:"status_changed,omitempty"`
	AgentContinued    string `json:"agent_continued,omitempty"` // yes | no | unknown
	Frozen            bool   `json:"frozen,omitempty"`
	// SubmissionDispatched is true after the decide frame was written but
	// before its response (or a terminal transition) was observed. The card is
	// neither pending nor submitted for orphan purposes: the result is unknown
	// and must not be reported as "never submitted".
	SubmissionDispatched bool `json:"submission_dispatched,omitempty"`
	// LastObservedAtMS is the time of the most recent successful /approvals
	// list read that returned this card. FirstActionableAtMS is the first time
	// the console projected the card as decidable. Both are metadata only and
	// drive the two-deadline UI plus the terminal orphan warning.
	LastObservedAtMS    int64 `json:"last_observed_at_ms,omitempty"`
	FirstActionableAtMS int64 `json:"first_actionable_at_ms,omitempty"`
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
	streamOwnerMessageID string
	keys                 map[string]bool
}

type chatApprovalRecord struct {
	view          ChatApprovalView
	scope         chatApprovalScope
	requestedAtMS int64
	hasOptions    bool
	offered       map[string]bool
	// allowAlwaysScoped is true only when an offered allow_always option
	// carried an explicit destination-domain scope label. The card label
	// promises "always allow this site", so an option without that evidence
	// (bare string, missing label, or another scope) must fail closed even
	// though the outer kind is allow_always.
	allowAlwaysScoped bool
	grantPresent      bool
	denyPresent       bool
	grantOK           bool
	denyOK            bool
	// unusable marks an entry that cannot be a card (malformed JSON, missing
	// or rejected approval_id). It is retained only so the session counter can
	// treat it as a possible second pending approval; it is never displayed
	// and never decisible.
	unusable bool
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
// one malformed item: the rest of the list remains available. An item that
// cannot be decoded into a safe card is retained as a non-displayable blocker
// so a second pending approval whose session cannot be excluded still prevents
// session-level binding. Missing fields on a decodable record degrade the card
// to read-only in buildApprovalViews.
//
// A response is only a successful empty list when it actually carries a
// recognizable list array. `200 {}`, `200 {"ok":false}` and `pending:null`
// prove nothing about the pending set: publishing them as an empty snapshot
// would delete older cards and advance the observation clock, suppressing the
// next orphan warning. They are parser errors instead, exactly like a
// transport or JSON failure.
func parseChatApprovals(raw []byte) ([]chatApprovalRecord, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	if rawOK, ok := envelope["ok"]; ok {
		var okValue bool
		if err := json.Unmarshal(rawOK, &okValue); err == nil && !okValue {
			return nil, errors.New("muse approvals: upstream reported ok=false")
		}
	}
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
	blocked := make([]chatApprovalRecord, 0, 1)
	sawList := false
	// Compact summaries first (they carry display/scope/options), then full
	// records fill any missing fields (method/eligibility/host/scheme/port).
	for _, key := range []string{"pending_approvals", "pending"} {
		rawList, ok := top[key]
		if !ok {
			continue
		}
		// null is explicitly "no list evidence", not a successful empty list.
		if bytes.Equal(bytes.TrimSpace(rawList), []byte("null")) {
			continue
		}
		var list []json.RawMessage
		if err := json.Unmarshal(rawList, &list); err != nil {
			return nil, fmt.Errorf("muse approvals %s: %w", key, err)
		}
		sawList = true
		for _, item := range list {
			rec, rerr := decodeChatApproval(item)
			if rerr != nil || rec == nil {
				// Nothing about this entry is trustworthy, including its
				// session. Keep an opaque blocker: it can only make the
				// session gate stricter, never open a card.
				rec = &chatApprovalRecord{unusable: true, offered: map[string]bool{}}
			}
			if rec.unusable || rec.view.ApprovalID == "" {
				blocked = append(blocked, *rec)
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
	if !sawList {
		return nil, errors.New("muse approvals: response carries no pending list array")
	}
	out := make([]chatApprovalRecord, 0, len(order)+len(blocked))
	for _, id := range order {
		out = append(out, *merged[id])
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].view.ApprovalID < out[j].view.ApprovalID
	})
	// Blockers carry no approval_id and sort independently; append them after
	// the real cards. buildApprovalViews drops them before projection.
	out = append(out, blocked...)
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
	status := strings.ToLower(approvalString(m["status"]))
	state := status
	if state == "" {
		state = "unknown"
	}
	rec := &chatApprovalRecord{
		view: ChatApprovalView{
			Status:    status,
			State:     state,
			ScopeKeys: []string{},
		},
		offered: map[string]bool{},
	}
	id := approvalString(m["approval_id"])
	if id == "" || !chatApprovalIDPattern.MatchString(id) {
		// Treat an out-of-shape id as unusable rather than carrying arbitrary
		// upstream text into the card's approval_id field. Status and scope are
		// still parsed so approvalPendingInSession can exclude an entry that
		// positively belongs to another session.
		rec.unusable = true
		rec.scope = approvalScopeFrom(m)
		return rec, nil
	}
	rec.view.ApprovalID = id
	rec.view.Method = sanitizeApprovalMethod(approvalString(m["method"]))
	// Free-text display/display_name from upstream is deliberately dropped.
	// It is operator-facing text we cannot verify, and method + network origin
	// already identify the action without carrying arbitrary upstream prose.
	rec.view.RequestExpiresAtMS = approvalInt64(m["request_expires_at_ms"])
	// requested_at_ms is the upstream request time. It is used only as the
	// Option C round-window gate, never as a binding by itself, and is not
	// projected to the console.
	rec.requestedAtMS = approvalInt64(m["requested_at_ms"])
	rec.view.Path = approvalNetworkOrigin(m, rec.view.Method)
	rec.scope = approvalScopeFrom(m)
	rec.view.ScopeKeys = sortedApprovalKeys(rec.scope.keys)

	opts, allowAlwaysScoped, hasOpts := parseApprovalDecisionOptions(m["decision_options"])
	rec.hasOptions = hasOpts
	rec.allowAlwaysScoped = allowAlwaysScoped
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
	// turn_grant_eligible=false does NOT make allow_once unavailable. It is an
	// upstream hint about turn-level grant bookkeeping, not an availability
	// flag for the options list. Evidence: approval 35127739 (2026-11-29
	// 10:47, chat mc_b3f0d3945fa5a5ae) had turn_grant_eligible=false while
	// the native Muse card still showed "Allow once" for the exact same
	// short_explanation, and the upstream options list contained allow_once.
	// The console therefore follows decision_options for allow_once;
	// approvalDecisionAllowed applies the same rule on the decide path.
	r.view.AllowOnce = r.hasOptions && r.offered[ChatProbeDecisionAllowOnce]
	// The explicit product decision of 2026-11-29 10:54: expose the scoped
	// persistent grant as well. This deliberately overturns the old D8 red
	// line "the console never provides allow_always". It is still limited to
	// what upstream actually offered AND to an option whose label explicitly
	// says the scope is the destination domain. A bare allow_always option
	// (or one with a different scope) is not the grant the button text
	// promises, so it stays unavailable (fail closed).
	r.view.AllowAlways = r.hasOptions && r.offered[ChatProbeDecisionAllowAlways] && r.allowAlwaysScoped
	r.view.Deny = r.hasOptions && r.offered["deny"] && r.view.TurnDenyEligible
	// Only these three decision kinds may ever be sent. allow_session,
	// allow_today and deny_always stay dropped even if upstream offers them.
	// The order is the card order: deny -> allow_once -> allow_always.
	safe := make([]string, 0, 3)
	if r.hasOptions && r.offered["deny"] {
		safe = append(safe, ChatProbeDecisionDeny)
	}
	if r.hasOptions && r.offered[ChatProbeDecisionAllowOnce] {
		safe = append(safe, ChatProbeDecisionAllowOnce)
	}
	if r.view.AllowAlways {
		safe = append(safe, ChatProbeDecisionAllowAlways)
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
	if dst.view.Path == "" {
		dst.view.Path = src.view.Path
	}
	if dst.view.RequestExpiresAtMS == 0 {
		dst.view.RequestExpiresAtMS = src.view.RequestExpiresAtMS
	}
	if dst.requestedAtMS == 0 {
		dst.requestedAtMS = src.requestedAtMS
	}
	if !dst.hasOptions && src.hasOptions {
		dst.hasOptions = true
		for k := range src.offered {
			dst.offered[k] = true
		}
	}
	// Scope evidence is additive: one source may carry the compact label
	// while the other only has the bare pending strings. If no source
	// carried a verified destination-domain label, AllowAlways stays false.
	if src.allowAlwaysScoped {
		dst.allowAlwaysScoped = true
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

// approvalScopeKeyAllowed is the strict allowlist for scope key names that may
// reach the console. It is an allowlist (not a denylist) because an upstream
// record may grow new fields carrying command text, paths or explanations.
func approvalScopeKeyAllowed(key string) bool {
	for _, allowed := range approvalScopeKeyNames {
		if key == allowed {
			return true
		}
	}
	return false
}

func approvalScopeFrom(m map[string]any) chatApprovalScope {
	scope := chatApprovalScope{keys: map[string]bool{}}
	var nested map[string]any
	if raw, ok := m["scope"]; ok {
		if mm, ok := raw.(map[string]any); ok {
			nested = mm
			for k := range mm {
				if approvalScopeKeyAllowed(k) {
					scope.keys[k] = true
				}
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
	scope.streamOwnerMessageID = lookup("stream_owner_message_id")
	return scope
}

func sortedApprovalKeys(keys map[string]bool) []string {
	out := make([]string, 0, len(keys))
	for k := range keys {
		if !approvalScopeKeyAllowed(k) {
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

// parseApprovalDecisionOptions normalises the two upstream shapes:
//   - pending: []string of option kinds (no label metadata);
//   - pending_approvals: []object {kind, label, label_text}.
//
// allow_always is special: the card says "always allow this site", but the
// decide body deliberately sends no scope (the approval record carries it).
// The only evidence that Muse will create a destination-domain grant is the
// option's own label. Return allowAlwaysScoped=true only for the observed
// {kind:"allow_always", label:{kind:"allow_always_scoped",
// scope:"destination_domain"}} shape. A bare string, a missing label, or any
// other scope is parsed but not treated as the scoped grant (fail closed).
func parseApprovalDecisionOptions(raw any) ([]string, bool, bool) {
	if raw == nil {
		return nil, false, false
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, false, false
	}
	seen := map[string]bool{}
	allowAlwaysScoped := false
	out := make([]string, 0, len(list))
	for _, item := range list {
		kind := ""
		switch t := item.(type) {
		case string:
			kind = strings.ToLower(strings.TrimSpace(t))
		case map[string]any:
			kind = strings.ToLower(approvalString(t["kind"]))
			if kind == ChatProbeDecisionAllowAlways && approvalOptionScopeVerified(t) {
				allowAlwaysScoped = true
			}
		}
		if kind == "" || seen[kind] {
			continue
		}
		seen[kind] = true
		out = append(out, kind)
	}
	return out, allowAlwaysScoped, true
}

// approvalOptionScopeVerified reports whether an allow_always option's label
// explicitly promises a destination-domain scope. Both fields must match
// exactly (case-insensitively, after trimming); a missing or malformed label
// is not evidence and stays unverified.
func approvalOptionScopeVerified(option map[string]any) bool {
	label, ok := option["label"].(map[string]any)
	if !ok {
		return false
	}
	kind := strings.ToLower(approvalString(label["kind"]))
	scope := strings.ToLower(approvalString(label["scope"]))
	return kind == "allow_always_scoped" && scope == "destination_domain"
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
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if err != nil {
			// Invalid or out-of-range text is unknown, not a usable
			// timestamp. ParseInt returns MaxInt64 together with an overflow
			// error, which must not pass the round-window gate.
			return 0
		}
		return n
	}
	return 0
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

// chatApprovalBinding is the context used to bind one approval to the current
// job. It is captured once per list read (and once more under the final
// dispatch lock) so a reconnect or history poll cannot split the inputs.
type chatApprovalBinding struct {
	sid              string
	messageIDs       map[string]bool
	toolIDs          map[string]bool
	ambiguous        bool
	pendingInSession int   // pending-or-unknown approvals attributable to sid
	roundStartMS     int64 // send instant in ms; 0 means unknown (fail closed)
}

// associateChatApproval is the round-level association core. It is kept for
// tests and callers without list context: session-level decidability (Option
// C) is applied only by bindApprovalScope, which knows the pending count and
// the round window.
func associateChatApproval(rec *chatApprovalRecord, job *ChatJob) (string, string) {
	if rec == nil || job == nil {
		return "unassociated", "no_record"
	}
	return associateApprovalScope(rec, job.approvalBinding(0))
}

// associateApprovalScope applies D4 without the session-level fallback. A
// matching round-level message/tool id is decisible ("round"); a session match
// whose round ids are absent or unknown is read-only ("session"); a session
// mismatch is unassociated. It never guesses from timing.
func associateApprovalScope(rec *chatApprovalRecord, b chatApprovalBinding) (string, string) {
	if rec == nil {
		return "unassociated", "no_record"
	}
	if b.sid == "" {
		return "unassociated", "session_unresolved"
	}
	sc := rec.scope
	if sc.sessionScopeID == "" && sc.threadID == "" {
		return "unassociated", "scope_missing"
	}
	sessionOK := (sc.sessionScopeID != "" && sc.sessionScopeID == b.sid) ||
		(sc.threadID != "" && sc.threadID == b.sid)
	if !sessionOK {
		return "unassociated", "scope_mismatch"
	}
	hasMsg := sc.messageID != ""
	hasTool := sc.toolCallID != ""
	if !hasMsg && !hasTool {
		return "session", "session_only"
	}
	if b.ambiguous {
		return "unassociated", "round_ambiguous"
	}
	// The exact-round path stays strict: both ids that are present must match.
	// There is no submission_message_id fallback and no tool relaxation.
	if hasMsg && !b.messageIDs[sc.messageID] {
		return "session", "message_mismatch"
	}
	if hasTool && !b.toolIDs[sc.toolCallID] {
		return "session", "tool_call_mismatch"
	}
	return "round", ""
}

// bindApprovalScope applies Option C on top of the round-level association:
// when the session matches but the round/tool ids do not, the card may still be
// decided at SESSION level. All gates are required and fail closed:
//   - the round must not be ambiguous (C never bypasses that gate);
//   - exactly one pending-or-unknown approval may be attributable to the
//     session (see approvalPendingInSession);
//   - requested_at_ms must be present and at or after this round's start.
//
// The exact-round result is returned untouched, so its association/actionable
// behavior does not depend on how many other approvals are pending.
func bindApprovalScope(rec *chatApprovalRecord, b chatApprovalBinding) (string, string) {
	assoc, reason := associateApprovalScope(rec, b)
	if assoc != "session" {
		return assoc, reason
	}
	// session_only reaches here before the core's ambiguity check; enforce the
	// ambiguity gate explicitly so C cannot bypass it on any session path.
	if b.ambiguous {
		return assoc, reason
	}
	if b.pendingInSession != 1 {
		return assoc, reason
	}
	if !approvalRequestedInRound(rec, b.roundStartMS) {
		return assoc, reason
	}
	return "session", chatApprovalReasonSessionSinglePending
}

// approvalRequestedInRound is the round-window gate for Option C. Both bounds
// must be known, otherwise the card stays read-only: an older upstream without
// requested_at_ms, or a job whose send instant was never recorded, is not
// guessed at. When only whole-second send time is available, roundStartMS is
// the start of the next second, so same-second ordering stays unknown. Only
// the lower bound is enforced. A pending approval cannot have been requested
// in the future; an upper bound would add clock-skew false negatives without
// adding safety.
func approvalRequestedInRound(rec *chatApprovalRecord, roundStartMS int64) bool {
	if rec == nil {
		return false
	}
	return rec.requestedAtMS > 0 && roundStartMS > 0 && rec.requestedAtMS >= roundStartMS
}

// approvalBindingActionable reports whether an (association, reason) pair is
// decidable from the console. A plain "session" association is always
// read-only; only the gated session_single_pending reason is actionable.
func approvalBindingActionable(assoc, reason string) bool {
	return assoc == "round" ||
		(assoc == "session" && reason == chatApprovalReasonSessionSinglePending)
}

// approvalPendingInSession counts the approvals that may belong to sid. It is
// deliberately conservative: a record whose status is absent is counted
// because it may still be pending, an undecodable entry is counted because its
// session cannot be excluded, and a record with neither session id is counted
// for the same reason. A record is excluded only when its scope positively
// names another session (see approvalScopeMayBeSession).
//
// Residual TOCTOU: the count comes from the list fetched immediately before
// the view build or decision. A second approval appearing after that fetch is
// not observed, because a second wire read under job.mu would put a network
// round-trip inside the dispatch lock. The round-window gate still limits the
// residual mis-binding to approvals requested during this round.
func approvalPendingInSession(records []chatApprovalRecord, sid string) int {
	if sid == "" {
		return 0
	}
	n := 0
	for i := range records {
		rec := &records[i]
		switch rec.view.Status {
		case "", chatApprovalStatePending:
		default:
			continue
		}
		if !approvalScopeMayBeSession(rec.scope, sid) {
			continue
		}
		n++
	}
	return n
}

// approvalScopeMayBeSession reports whether a record's scope can still belong
// to sid. A nonmatching session_scope_id alone does not prove another session:
// production records put the assistant execution message id in that field and
// the real session id in thread_id. Only a present, nonmatching thread_id
// (with session_scope_id also nonmatching) positively identifies a different
// session; everything else is unresolved and blocks session-level binding.
func approvalScopeMayBeSession(sc chatApprovalScope, sid string) bool {
	if sid == "" {
		return false
	}
	if sc.sessionScopeID == sid || sc.threadID == sid {
		return true
	}
	// With no thread_id, a mismatching session_scope_id is either an
	// execution-message id (production shape) or a field whose meaning is
	// unresolved. Neither is proof that the approval belongs to another
	// session.
	return sc.threadID == ""
}

// approvalExpiredAt applies the upstream-supplied absolute expiry. A missing
// timestamp is not treated as expired; the upstream status remains the only
// source of truth in that case.
func approvalExpiredAt(v *ChatApprovalView, now time.Time) bool {
	return v != nil && v.RequestExpiresAtMS > 0 && now.UnixMilli() >= v.RequestExpiresAtMS
}

// chatApprovalOrphanReport is the terminal classification used by the P0
// warning. It deliberately separates "observed an empty list" from "never
// observed successfully" and only calls a card an intervention candidate when
// the last observation explicitly said pending, was unexpired, was associated
// with this round (round, or the gated session_single_pending binding) and was
// not already submitted locally.
//
// A session match whose message/tool ids did not match (or a session_only card
// that missed the Option C window) is kept separately as SessionReview. It is
// still worth checking in native Muse, but it is not evidence that this round
// left an approval behind, so it must not inflate this job's Candidates.
type chatApprovalOrphanReport struct {
	Observed      string // never | empty | present
	ObservedAt    int64
	Scanned       int
	Pending       int
	Expired       int
	Unbound       int
	Submitted     int
	Dispatched    int
	Unknown       int
	Actionable    int
	Candidates    []ChatApprovalView
	SessionReview []ChatApprovalView
}

func classifyApprovalOrphans(views []ChatApprovalView, observedAtMS, nowMS int64) chatApprovalOrphanReport {
	rep := chatApprovalOrphanReport{ObservedAt: observedAtMS, Scanned: len(views)}
	switch {
	case observedAtMS <= 0:
		rep.Observed = "never"
	case len(views) == 0:
		rep.Observed = "empty"
	default:
		rep.Observed = "present"
	}
	if observedAtMS <= 0 {
		// No successful list read is not evidence of pending work. The job may
		// have finished before the first poll; collecting cards here would turn
		// "never observed" into a false orphan warning.
		return rep
	}
	for i := range views {
		v := &views[i]
		// A decision frame was written but its result was never observed. This
		// card is neither an unsubmitted orphan nor a confirmed submission.
		if v.SubmissionDispatched {
			rep.Dispatched++
			continue
		}
		if v.State == chatApprovalStateExpired || v.Status == chatApprovalStateExpired {
			rep.Expired++
			continue
		}
		// Require explicit pending evidence in both projected fields. An empty
		// or "unknown" status/state is not proof that the card is still
		// pending, and must never become an intervention candidate.
		if v.State == "" || v.Status == "" || v.State == "unknown" {
			rep.Unknown++
			continue
		}
		if v.State != chatApprovalStatePending || v.Status != chatApprovalStatePending {
			rep.Submitted++
			continue
		}
		rep.Pending++
		if v.RequestExpiresAtMS <= 0 || nowMS >= v.RequestExpiresAtMS {
			// A card without an absolute expiry is not a safe "still
			// actionable" promise; treat it like expired for warning purposes.
			rep.Expired++
			continue
		}
		switch v.Association {
		case "round":
			if v.Actionable {
				rep.Actionable++
			}
			rep.Candidates = append(rep.Candidates, *v)
		case "session":
			if v.AssociationReason == chatApprovalReasonSessionSinglePending {
				if v.Actionable {
					rep.Actionable++
				}
				rep.Candidates = append(rep.Candidates, *v)
				continue
			}
			// message_mismatch / tool_call_mismatch / session_only: same
			// session, but not sized evidence for this round. Surface them in
			// their own list instead of counting them as candidates.
			rep.SessionReview = append(rep.SessionReview, *v)
		default:
			rep.Unbound++
		}
	}
	return rep
}

// approvalOrphanCoverage states how much of the UI projection the warning
// actually examined. The console projection is capped at chatApprovalMaxItems;
// when the cap is hit, later cards may be omitted, so the audit must not imply
// complete coverage.
func approvalOrphanCoverage(scanned int) string {
	if scanned >= chatApprovalMaxItems {
		return "capped"
	}
	return "complete"
}

// maybeAuditApprovalOrphan writes at most one muse.chat.approval_orphaned row
// for this job. It is called only after a terminal transition was won. The
// wording is intentionally "last observed pending, upstream state unknown":
// polling stops at the terminal transition, so claiming the card is still
// waiting in Muse would overstate the evidence. Audit failure is logged and
// counted, never returned: releasing the job must not depend on the warning.
//
// Production captures the report at the terminal transition (see ChatJob.finish)
// so a slow database cannot let a candidate expire between the transition and
// the warning. The direct-call fallback exists for tests and for callers that
// already hold a terminal job; it classifies with the caller's clock.
func (s *Service) maybeAuditApprovalOrphan(job *ChatJob, terminal string) {
	if s == nil || job == nil || s.opts.DisableApprovalOrphanNotify {
		return
	}
	job.mu.Lock()
	if job.approvalOrphanWarned {
		job.mu.Unlock()
		return
	}
	job.approvalOrphanWarned = true
	captured := job.approvalOrphanCaptured
	rep := job.approvalOrphanReport
	views := job.approvalOrphanViewsLocked()
	observedAtMS := job.approvalsObservedAtMS
	job.mu.Unlock()

	if !captured {
		rep = classifyApprovalOrphans(views, observedAtMS, s.now().UnixMilli())
	}
	if len(rep.Candidates) == 0 && len(rep.SessionReview) == 0 {
		return
	}
	ids, assocs := approvalOrphanIDs(rep.Candidates)
	reviewIDs := approvalOrphanIDsOnly(rep.SessionReview)
	more := ""
	if len(rep.Candidates) > len(ids) {
		more = fmt.Sprintf("+%d", len(rep.Candidates)-len(ids))
	}
	reviewMore := ""
	if len(rep.SessionReview) > len(reviewIDs) {
		reviewMore = fmt.Sprintf("+%d", len(rep.SessionReview)-len(reviewIDs))
	}
	first := chatApprovalOrphanFirst(rep)
	detail := fmt.Sprintf("chat=%s account=%s peer=%s terminal=%s warning=last_observed_pending_upstream_unknown no_resend=1 observed=%s last_observed_at_ms=%d candidates=%d actionable=%d same_session_review=%d pending=%d expired=%d unbound=%d submitted=%d dispatched=%d unknown=%d scanned=%d cap=%d coverage=%s ids=%s%s associations=%s review_ids=%s%s first_actionable_at_ms=%d request_expires_at_ms=%d",
		chatAuditValue(job.ID), chatAuditValue(job.AccountID), chatAuditValue(job.PeerID),
		chatAuditValue(terminal), rep.Observed, rep.ObservedAt, len(rep.Candidates), rep.Actionable,
		len(rep.SessionReview), rep.Pending, rep.Expired, rep.Unbound, rep.Submitted,
		rep.Dispatched, rep.Unknown, rep.Scanned, chatApprovalMaxItems, approvalOrphanCoverage(rep.Scanned),
		strings.Join(ids, ","), more, strings.Join(assocs, ","),
		strings.Join(reviewIDs, ","), reviewMore,
		first.FirstActionableAtMS, first.RequestExpiresAtMS)
	if err := s.st.AppendAudit("system", "muse.chat.approval_orphaned", truncate(detail, chatAuditDetail), s.now().Unix()); err != nil {
		s.approvalOrphanFailures.Add(1)
		log.Printf("muse chat: approval orphan warning failed chat=%s action=muse.chat.approval_orphaned: %v", job.ID, err)
		return
	}
	s.approvalOrphanWarnings.Add(1)
}

func approvalOrphanIDs(views []ChatApprovalView) ([]string, []string) {
	n := len(views)
	if n > 3 {
		n = 3
	}
	ids := make([]string, 0, n)
	assocs := make([]string, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, chatAuditValue(views[i].ApprovalID))
		assocs = append(assocs, chatAuditValue(views[i].Association))
	}
	return ids, assocs
}

func approvalOrphanIDsOnly(views []ChatApprovalView) []string {
	n := len(views)
	if n > 3 {
		n = 3
	}
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, chatAuditValue(views[i].ApprovalID))
	}
	return ids
}

func chatApprovalOrphanFirst(rep chatApprovalOrphanReport) ChatApprovalView {
	if len(rep.Candidates) > 0 {
		return rep.Candidates[0]
	}
	if len(rep.SessionReview) > 0 {
		return rep.SessionReview[0]
	}
	return ChatApprovalView{}
}

func buildApprovalViews(records []chatApprovalRecord, job *ChatJob, now time.Time) []ChatApprovalView {
	out := make([]ChatApprovalView, 0, len(records))
	if job == nil {
		return out
	}
	// Capture one binding context for the whole list. Session-level Option C
	// is applied only to records whose round association failed; exact-round
	// records keep their result regardless of the pending count. Count with the
	// same sid snapshot so a reconnect cannot split the count from the binding.
	binding := job.approvalBinding(0)
	binding.pendingInSession = approvalPendingInSession(records, binding.sid)
	for i := range records {
		rec := &records[i]
		// Undecodable/idless entries are count-only blockers: they must never
		// become a card because their approval_id (and therefore any decision
		// target) is not trustworthy.
		if rec.unusable || rec.view.ApprovalID == "" {
			continue
		}
		if rec.view.Status != "" && rec.view.Status != chatApprovalStatePending {
			continue
		}
		assoc, reason := bindApprovalScope(rec, binding)
		v := rec.view
		v.Association = assoc
		v.AssociationReason = reason
		// A record without an explicit pending status is not decisible: the
		// missing field degrades to read-only instead of guessing. An expired
		// timestamp is likewise projected as a read-only expired card even
		// while the upstream list still says pending.
		pending := v.State == chatApprovalStatePending
		if pending && approvalExpiredAt(&v, now) {
			v.State = chatApprovalStateExpired
			v.Actionable = false
		} else {
			v.Actionable = pending && approvalBindingActionable(assoc, reason) && (v.AllowOnce || v.AllowAlways || v.Deny)
		}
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
		// Revocation/identity changes already cleared the snapshot under the
		// write side of approvalGate. Do not clear here: a stale scheduling
		// check must not wipe cards published under a newer grant.
		p.deferFor(now, chatApprovalPollInterval)
		return
	}
	if !p.begin(now) {
		return
	}
	s.approvalPolls.Add(1)
	go func() {
		defer s.approvalPolls.Done()
		s.pollApprovals(ctx, sess, job, p)
	}()
}

func (s *Service) pollApprovals(ctx context.Context, sess chatSession, job *ChatJob, p *chatApprovalPoller) {
	ok := false
	defer func() { p.finish(time.Now(), ok) }()
	probe, supported := sess.(chatProbeSession)
	if !supported {
		return
	}
	// Admission is coordinated with revocation: the read is registered before
	// the grant check, so a revoke either completes before the check (disabled
	// here, no GET) or cancels this read's context. Publication re-checks the
	// grant generation under the read gate.
	rctx, gen, done, enabled := s.beginApprovalRead(ctx, job.AccountID)
	if !enabled {
		// The identity change owns snapshot clearing; a stale poll must not
		// wipe a snapshot published under a newer grant.
		ok = true
		return
	}
	defer done()
	resp, err := callApprovalsService(rctx, probe, chatApprovalPollTimeout)
	if err != nil || resp == nil || resp.Status < 200 || resp.Status >= 300 {
		return
	}
	records, err := parseChatApprovals(resp.Body)
	if err != nil {
		return
	}
	s.publishApprovalViews(job, gen, buildApprovalViews(records, job, s.now()), "", "")
	ok = true
}

// publishApprovalViews is the single publication gate for list reads. It holds
// the read side of approvalGate while re-checking the grant generation and
// writes the snapshot under the same job-lock critical section that verifies
// the job is still waiting.
func (s *Service) publishApprovalViews(job *ChatJob, gen uint64, views []ChatApprovalView, overrideID, overrideState string) bool {
	if s == nil || job == nil {
		return false
	}
	s.approvalGate.RLock()
	defer s.approvalGate.RUnlock()
	enabled, current := s.approvalAccess(job.AccountID)
	if !enabled || current != gen {
		// Do not clear here: an identity change already cleared the snapshot,
		// and a newer poll under a fresh grant may have published since. A
		// stale read must only decline to republish.
		return false
	}
	if overrideID != "" {
		for i := range views {
			if views[i].ApprovalID == overrideID {
				views[i].State = overrideState
				views[i].Actionable = false
				break
			}
		}
	}
	return job.setApprovalsIfWaiting(views)
}

// approvalAccess returns the effective approval grant and its generation.
// Callers that need the two values to describe one moment must hold
// approvalGate (read or write): identity changes bump the generation and
// write the account row under the write side.
func (s *Service) approvalAccess(accountID string) (bool, uint64) {
	if s == nil || accountID == "" {
		return false, 0
	}
	a, err := s.st.GetMuseAccount(accountID)
	enabled := err == nil && a != nil && a.Enabled && a.ApprovalEnabled
	return enabled, s.approvalGeneration(accountID)
}

func (s *Service) approvalGeneration(accountID string) uint64 {
	if s == nil || accountID == "" {
		return 0
	}
	s.approvalGenMu.Lock()
	defer s.approvalGenMu.Unlock()
	return s.approvalGen[accountID]
}

// bumpApprovalGenerationLocked invalidates every decision/read already
// admitted for the account. The caller holds approvalGate for writing so no
// admission can observe the new generation before the identity write commits.
func (s *Service) bumpApprovalGenerationLocked(accountID string) uint64 {
	if s == nil || accountID == "" {
		return 0
	}
	s.approvalGenMu.Lock()
	defer s.approvalGenMu.Unlock()
	if s.approvalGen == nil {
		s.approvalGen = map[string]uint64{}
	}
	s.approvalGen[accountID]++
	return s.approvalGen[accountID]
}

func (s *Service) chatApprovalEnabled(accountID string) bool {
	s.approvalGate.RLock()
	defer s.approvalGate.RUnlock()
	enabled, _ := s.approvalAccess(accountID)
	return enabled
}

// beginApprovalRead registers a cancelable approval read for the account and
// then checks the grant under the read side of approvalGate. Registration
// happens first so an identity change that races the check cancels this read;
// the generation captured here must still match at publication.
func (s *Service) beginApprovalRead(parent context.Context, accountID string) (context.Context, uint64, func(), bool) {
	if s == nil || accountID == "" {
		return nil, 0, func() {}, false
	}
	ctx, cancel := context.WithCancel(parent)
	s.approvalReadMu.Lock()
	if s.approvalReads == nil {
		s.approvalReads = map[string]map[uint64]context.CancelFunc{}
	}
	s.approvalReadSeq++
	id := s.approvalReadSeq
	set := s.approvalReads[accountID]
	if set == nil {
		set = map[uint64]context.CancelFunc{}
		s.approvalReads[accountID] = set
	}
	set[id] = cancel
	s.approvalReadMu.Unlock()
	done := func() {
		s.approvalReadMu.Lock()
		if set := s.approvalReads[accountID]; set != nil {
			delete(set, id)
			if len(set) == 0 {
				delete(s.approvalReads, accountID)
			}
		}
		s.approvalReadMu.Unlock()
		cancel()
	}
	s.approvalGate.RLock()
	enabled, gen := s.approvalAccess(accountID)
	s.approvalGate.RUnlock()
	if !enabled {
		done()
		return nil, gen, func() {}, false
	}
	return ctx, gen, done, true
}

// cancelApprovalReadsForAccount cancels in-flight approval list/history reads.
// Identity changes call it before waiting for the approvalGate write side so a
// slow read does not delay revocation; the read context-aware transport write
// also checks cancellation before advancing the Noise send cipher.
func (s *Service) cancelApprovalReadsForAccount(accountID string) {
	if s == nil || accountID == "" {
		return
	}
	s.approvalReadMu.Lock()
	set := s.approvalReads[accountID]
	cancels := make([]context.CancelFunc, 0, len(set))
	for _, cancel := range set {
		cancels = append(cancels, cancel)
	}
	s.approvalReadMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (s *Service) fetchChatApprovalRecords(ctx context.Context, job *ChatJob) ([]chatApprovalRecord, error) {
	return s.fetchChatApprovalRecordsWithin(ctx, job, chatApprovalPollTimeout)
}

// fetchChatApprovalRecordsWithin bounds one list request by timeout. The
// confirmation loop passes the remaining window so a slow list call cannot
// stretch the 30s confirmation past its deadline.
func (s *Service) fetchChatApprovalRecordsWithin(ctx context.Context, job *ChatJob, timeout time.Duration) ([]chatApprovalRecord, error) {
	if job == nil {
		return nil, ErrChatNotFound
	}
	if timeout <= 0 {
		return nil, context.DeadlineExceeded
	}
	sess := job.currentSession()
	if sess == nil {
		return nil, ErrChatNotActive
	}
	probe, ok := sess.(chatProbeSession)
	if !ok {
		return nil, ErrChatNotActive
	}
	return fetchApprovalRecordsOn(ctx, probe, timeout)
}

func fetchApprovalRecordsOn(ctx context.Context, probe chatProbeSession, timeout time.Duration) ([]chatApprovalRecord, error) {
	if probe == nil {
		return nil, ErrChatNotActive
	}
	if timeout <= 0 {
		return nil, context.DeadlineExceeded
	}
	resp, err := callApprovalsService(ctx, probe, timeout)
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
	if job == nil {
		return
	}
	// Do not fetch for display once the switch is off. A read admitted while
	// enabled is registered and canceled by an identity change, so a refresh
	// that loses the race never reaches the wire and cannot publish.
	rctx, gen, done, enabled := s.beginApprovalRead(ctx, job.AccountID)
	if !enabled {
		// The identity change owns snapshot clearing.
		return
	}
	defer done()
	records, err := s.fetchChatApprovalRecords(rctx, job)
	if err != nil {
		return
	}
	s.publishApprovalViews(job, gen, buildApprovalViews(records, job, s.now()), overrideID, overrideState)
}

// chatApprovalTarget pins the session and resolved session id validated at
// admission. DecideApproval uses the same transport for the list fetch and the
// upstream decide call, so a reconnect cannot switch the session between those
// two calls. Round ownership is deliberately NOT snapshotted here: it is
// recomputed from the current job under the final dispatch lock, because a
// history poll during the fetch may mark the round ambiguous.
type chatApprovalTarget struct {
	job   *ChatJob
	sess  chatSession
	probe chatProbeSession
	sid   string
}

// binding applies the round-level association plus the gated session-level
// fallback. pendingInSession is counted from the approval list fetched at
// admission; it is reused under the final dispatch lock (see the TOCTOU note
// on approvalPendingInSession).
func (t *chatApprovalTarget) binding(rec *chatApprovalRecord, pendingInSession int) (string, string) {
	if t == nil || t.job == nil {
		return "unassociated", "no_record"
	}
	b := t.job.approvalBinding(pendingInSession)
	// Use the sid pinned at admission, not a possibly reconnected job's sid.
	b.sid = t.sid
	return bindApprovalScope(rec, b)
}

func (t *chatApprovalTarget) bindingLocked(rec *chatApprovalRecord, pendingInSession int) (string, string) {
	if t == nil || t.job == nil {
		return "unassociated", "no_record"
	}
	b := t.job.approvalBindingLocked(pendingInSession)
	b.sid = t.sid
	return bindApprovalScope(rec, b)
}

// current reports whether the job still points at the pinned session and is
// still in its waiting window. Callers hold approvalGate for reading.
func (t *chatApprovalTarget) current() (bool, string) {
	if t == nil || t.job == nil {
		return false, "chat_not_active"
	}
	t.job.mu.Lock()
	defer t.job.mu.Unlock()
	return t.currentLocked()
}

func (t *chatApprovalTarget) currentLocked() (bool, string) {
	if t == nil || t.job == nil {
		return false, "chat_not_active"
	}
	if isChatTerminal(t.job.Status) || t.job.Canceled || t.job.session != t.sess {
		return false, "chat_not_active"
	}
	if t.job.Status != ChatStatusWaiting {
		return false, "chat_not_waiting"
	}
	if t.job.resolvedSessionIDLocked() != t.sid {
		return false, "chat_not_active"
	}
	return true, ""
}

// activeWaitingApprovalTarget admits a decision only while the job is in the
// waiting window. Preparing/sending/confirming jobs are active but their
// approval window has not opened (or has already closed), so they must not be
// decisible from the console.
func (s *Service) activeWaitingApprovalTarget(chatID string) (*chatApprovalTarget, error) {
	s.chatMu.Lock()
	job := s.chatJobs[strings.TrimSpace(chatID)]
	s.chatMu.Unlock()
	if job == nil {
		return nil, ErrChatNotFound
	}
	job.mu.Lock()
	status := job.Status
	canceled := job.Canceled
	sess := job.session
	sid := job.resolvedSessionIDLocked()
	job.mu.Unlock()
	if isChatTerminal(status) || canceled || sess == nil {
		return nil, ErrChatNotActive
	}
	if status != ChatStatusWaiting {
		return nil, admissionErr(409, "chat_not_waiting", 0)
	}
	probe, ok := sess.(chatProbeSession)
	if !ok {
		return nil, ErrChatNotActive
	}
	return &chatApprovalTarget{job: job, sess: sess, probe: probe, sid: sid}, nil
}

// DecideApproval is the single decision entry point. Validation order matters:
// malformed ids/decisions are rejected before any upstream call; account/job
// state is then checked; the approval is re-fetched and re-associated (TOCTOU);
// the deciding audit is written fail-closed; only then is sentinel called.
//
// The final gate check, deciding audit and upstream call run under the read
// side of approvalGate. SetApprovalAccess and every identity change take the
// write side, so a revoke or peer rebind either completes before this decision
// is admitted or waits until its upstream call has returned.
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
	case ChatProbeDecisionDeny, ChatProbeDecisionAllowOnce, ChatProbeDecisionAllowAlways:
		// allow_always is allowed on purpose. The user explicitly authorized
		// it on 2026-11-29 10:54 and overturned the earlier D8 rule that the
		// console must never issue a persistent grant. The old
		// "allow_always_forbidden" rejection here was that rule, so it has
		// been removed rather than left as a hidden contradiction of the UI.
	default:
		return nil, admissionErr(400, "invalid_decision", 0)
	}

	target, err := s.activeWaitingApprovalTarget(chatID)
	if err != nil {
		return nil, err
	}
	job := target.job
	// Admission reads the account row and the authorization generation under
	// the read gate, so a revoke/regrant cannot be split across the two reads.
	s.approvalGate.RLock()
	account, aerr := s.st.GetMuseAccount(job.AccountID)
	gen := s.approvalGeneration(job.AccountID)
	s.approvalGate.RUnlock()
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
	accountID := account.ID

	// The per-account/per-approval guard covers both the in-flight request and
	// the submitted-awaiting-confirmation phase. It is removed on a non-2xx
	// return, or by the confirmer after its 30s window / terminal card.
	key := accountID + "\x00" + approvalID
	s.approvalMu.Lock()
	if s.approvalDeciding == nil {
		s.approvalDeciding = map[string]bool{}
	}
	if s.approvalDeciding[key] {
		s.approvalMu.Unlock()
		// The entry covers both phases: a request still on the wire keeps the
		// historical already_deciding code, while a 2xx whose confirmer has
		// not finished yet means the card is read-only and a second decision
		// must be rejected as a conflict before dispatch.
		if v := job.approvalByID(approvalID); v != nil && v.State == chatApprovalStateSubmitted {
			return nil, admissionErr(409, "approval_conflict", 0)
		}
		return nil, admissionErr(409, "already_deciding", 0)
	}
	s.approvalDeciding[key] = true
	s.approvalMu.Unlock()
	submitted := false
	defer func() {
		if submitted {
			// The confirmer owns the entry from here; it deletes it when the
			// 30s window (or an early terminal/cancel/revoke exit) ends.
			return
		}
		s.approvalMu.Lock()
		delete(s.approvalDeciding, key)
		s.approvalMu.Unlock()
	}()

	// Use the pinned session, not job.currentSession(): a reconnect during the
	// list fetch must not silently retarget the decide request. Registering
	// the read means a revoke/rebind cancels it instead of letting the GET
	// run after the identity change returns.
	readCtx, readGen, readDone, admitted := s.beginApprovalRead(ctx, accountID)
	if !admitted {
		return nil, admissionErr(403, "muse_approval_access_required", 0)
	}
	if readGen != gen {
		readDone()
		return nil, admissionErr(409, "approval_access_changed", 0)
	}
	records, ferr := fetchApprovalRecordsOn(readCtx, target.probe, chatApprovalPollTimeout)
	readDone()
	if ferr != nil {
		// A canceled read caused by a revoke/regrant is reported as an
		// authorization change, not as an upstream failure.
		if enabled, current := s.approvalAccess(accountID); !enabled {
			return nil, admissionErr(403, "muse_approval_access_required", 0)
		} else if current != gen {
			return nil, admissionErr(409, "approval_access_changed", 0)
		}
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
	// A cheap pre-gate association check avoids holding the dispatch lock for
	// obviously unassociated records. The count comes from the list fetched
	// just above; the authoritative check runs again from the current job state
	// under the final lock below.
	sessionPending := approvalPendingInSession(records, target.sid)
	assoc, reason := target.binding(rec, sessionPending)
	if !approvalBindingActionable(assoc, reason) {
		return nil, admissionErr(403, "approval_unassociated", 0)
	}
	if derr := approvalDecisionAllowed(rec, decision); derr != nil {
		return nil, derr
	}

	s.approvalGate.RLock()
	gateHeld := true
	releaseGate := func() {
		if gateHeld {
			s.approvalGate.RUnlock()
			gateHeld = false
		}
	}
	defer releaseGate()

	// Final gate: the grant must be the same one admitted above, and the job
	// must still be waiting on the pinned session.
	if enabled, current := s.approvalAccess(accountID); !enabled {
		return nil, admissionErr(403, "muse_approval_access_required", 0)
	} else if current != gen {
		return nil, admissionErr(409, "approval_access_changed", 0)
	}
	if current, code := target.current(); !current {
		if code == "chat_not_waiting" {
			return nil, admissionErr(409, code, 0)
		}
		return nil, ErrChatNotActive
	}

	// Serialize the final job check, deciding audit and the start of the wire
	// write under job.mu, the same lock cancellation, completion and session
	// replacement use. The notify hook releases it from inside the transport
	// immediately after the frame has been written but before the response is
	// awaited, so a cancel/complete cannot commit between the check and the
	// POST actually starting.
	job.mu.Lock()
	current, code := target.currentLocked()
	if !current {
		job.mu.Unlock()
		if code == "chat_not_waiting" {
			return nil, admissionErr(409, code, 0)
		}
		return nil, ErrChatNotActive
	}
	// Recompute round ownership from the live job now that another history
	// poll may have marked the round ambiguous during the fetch. The pending
	// count is reused from the list fetched at admission (residual TOCTOU:
	// documented on approvalPendingInSession).
	assoc, reason = target.bindingLocked(rec, sessionPending)
	if !approvalBindingActionable(assoc, reason) {
		job.mu.Unlock()
		return nil, admissionErr(403, "approval_unassociated", 0)
	}
	if derr := approvalDecisionAllowed(rec, decision); derr != nil {
		job.mu.Unlock()
		return nil, derr
	}
	// Expiry is re-checked at wire dispatch: the deciding audit below may
	// block, and an approval that expires during it must still not be sent.
	if approvalExpiredAt(&rec.view, s.now()) {
		job.mu.Unlock()
		s.publishApprovalExpiredLocked(job, rec, assoc, reason)
		return nil, admissionErr(409, "approval_expired", 0)
	}

	now := s.now().Unix()
	// Record which binding admitted the decision. "round" means the exact
	// message/tool ids matched; "session" means the gated Option C path
	// (session_single_pending) was used. Never claim tool-call scope for the
	// session path.
	binding := "round"
	if assoc == "session" {
		binding = "session"
	}
	decidingDetail := fmt.Sprintf("chat=%s peer=%s approval=%s decision=%s binding=%s",
		chatAuditValue(chatID), chatAuditValue(job.PeerID), chatAuditValue(approvalID), chatAuditValue(decision), binding)
	if err := s.st.AppendAudit("admin", "muse.chat.approval_deciding",
		truncate(decidingDetail, chatAuditDetail), now); err != nil {
		job.mu.Unlock()
		// Fail closed: without the "who tried to decide" row, no upstream call.
		log.Printf("muse chat: approval_deciding audit failed for %s: %v", approvalID, err)
		return nil, admissionErr(503, "muse_audit_unavailable", 0)
	}
	// The audit itself may have taken long enough for expiry to pass.
	if approvalExpiredAt(&rec.view, s.now()) {
		job.mu.Unlock()
		s.publishApprovalExpiredLocked(job, rec, assoc, reason)
		return nil, admissionErr(409, "approval_expired", 0)
	}
	// The continuation baseline is the sequence observed at dispatch, read
	// under job.mu. Any event a history poll records after this point (even
	// while the POST is in flight) must count as the agent continuing.
	confirmerBase := job.LastSeq

	// Bound the transport write phase by the approval's own deadline. The
	// sentinel writer acquires its write lock with LockContext and re-checks
	// ctx after acquisition; passing a context whose deadline is the approval
	// expiry therefore turns a lock wait that runs past that deadline into a
	// no-write error instead of a late POST. The probe timeout remains the
	// outer bound (WithTimeout on this context).
	writeCtx := ctx
	if rec.view.RequestExpiresAtMS > 0 {
		var cancel context.CancelFunc
		writeCtx, cancel = context.WithDeadline(ctx, time.UnixMilli(rec.view.RequestExpiresAtMS))
		defer cancel()
	}
	res, derr := probeDecideOnSessionNotify(writeCtx, target.probe, approvalID, decision, ChatProbeVariantWithID, func(started bool) {
		// The hook also fires when no frame was ever written (validation or
		// lock timeout): only a real write marks the card as submitting. The
		// marker is set while still holding job.mu, so a terminal transition
		// that wins after this unlock must exclude it from the orphan warning
		// even though the response has not arrived and the stored state is
		// still pending.
		if started {
			job.markApprovalDispatchedLocked(approvalID)
		}
		job.mu.Unlock()
	})
	result := "transport"
	upstreamStatus := 0
	if res != nil {
		upstreamStatus = res.Status
		result = approvalResultClass(res.Status)
	}
	decidedDetail := fmt.Sprintf("chat=%s approval=%s decision=%s binding=%s result=%s upstream_status=%d",
		chatAuditValue(chatID), chatAuditValue(approvalID), chatAuditValue(decision), binding, result, upstreamStatus)
	if err := s.st.AppendAudit("system", "muse.chat.approval_decided",
		truncate(decidedDetail, chatAuditDetail), s.now().Unix()); err != nil {
		// The upstream decision already happened; never roll it back or hide it.
		log.Printf("muse chat: approval_decided audit failed for %s: %v", approvalID, err)
	}

	if derr != nil {
		// Expiry while waiting for the transport write lock means no frame
		// ever reached the WebSocket: that is a definite approval_expired.
		// If the write had started, the deadline may have expired before the
		// response was observed; the outcome is unknown and must stay 502.
		var te *chatProbeTransportError
		if errors.As(derr, &te) && !te.writeStarted &&
			errors.Is(derr, context.DeadlineExceeded) && approvalExpiredAt(&rec.view, s.now()) {
			s.publishApprovalExpiredLocked(job, rec, assoc, reason)
			return nil, admissionErr(409, "approval_expired", 0)
		}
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
		view.AssociationReason = reason
		view.Actionable = false
		job.upsertApprovalView(view)
		job.updateApprovalState(approvalID, chatApprovalStateSubmitted, decision, false, "")
		// Keep the per-approval submission guard through confirmation. The
		// old single-flight flag died with this request, which let a stale
		// card submit a second decision (and start a second confirmer) after
		// the first 2xx had already made the card read-only.
		submitted = true
		releaseGate()
		s.startApprovalConfirmer(job, approvalID, decision, gen, confirmerBase)
		return &ChatApprovalDecisionResult{
			State: chatApprovalStateSubmitted, UpstreamStatus: upstreamStatus,
			Approval: job.approvalByID(approvalID),
		}, nil
	case upstreamStatus == http.StatusConflict:
		job.updateApprovalState(approvalID, chatApprovalStateConflict, decision, false, "")
		// Refresh outside the read side; refreshApprovalsForJob takes it again
		// for its own enabled check and publication.
		releaseGate()
		s.refreshApprovalsForJob(ctx, job, approvalID, chatApprovalStateConflict)
		return nil, admissionErr(409, "approval_conflict", 0)
	default:
		job.updateApprovalState(approvalID, chatApprovalStateFailed, decision, false, "")
		return nil, admissionErr(502, "muse_approval_failed", 0)
	}
}

// approvalDecisionAllowed checks the decision against the options carried by
// the freshly fetched record. Admission is per-option: turn_grant_eligible is
// not consulted for allow_once or allow_always, because it is an upstream
// hint about turn-level grant bookkeeping, not the list of options the console
// was offered. Any option absent from decision_options stays rejected, and the
// binding/pending/expiry gates are still enforced by the caller.
func approvalDecisionAllowed(rec *chatApprovalRecord, decision string) error {
	if rec == nil {
		return admissionErr(409, "approval_not_pending", 0)
	}
	switch decision {
	case ChatProbeDecisionDeny:
		if !rec.view.Deny {
			return admissionErr(403, "decision_not_allowed", 0)
		}
	case ChatProbeDecisionAllowOnce:
		if !rec.view.AllowOnce {
			return admissionErr(403, "decision_not_allowed", 0)
		}
	case ChatProbeDecisionAllowAlways:
		// Persistent destination-domain grant, explicitly requested by the
		// user on 2026-11-29 10:54. It is admitted only when the fresh
		// upstream list still offers allow_always.
		if !rec.view.AllowAlways {
			return admissionErr(403, "decision_not_allowed", 0)
		}
	}
	return nil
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

// approvalConfirmerStartHook is nil in production. Tests set it to freeze the
// instant between the synchronous baseline capture and the goroutine start so
// they can prove a history poll racing that gap cannot move the baseline.
var approvalConfirmerStartHook func(job *ChatJob, baseSeq int64)

// startApprovalConfirmer starts the 30s confirmation loop with the baseline
// sequence captured synchronously at decision dispatch (under job.mu), not
// read inside the goroutine. A history poll that records the first
// post-decision tool event before this goroutine is scheduled therefore cannot
// move the baseline. The session hold is also taken synchronously: the job may
// reply and end before the first poll, so the worker must hand the connection
// to the confirmer instead of closing it.
func (s *Service) startApprovalConfirmer(job *ChatJob, approvalID, decision string, gen uint64, baseSeq int64) {
	if job == nil {
		return
	}
	if approvalConfirmerStartHook != nil {
		approvalConfirmerStartHook(job, baseSeq)
	}
	submissionKey := job.AccountID + "\x00" + approvalID
	job.holdSessionForApproval()
	s.approvalConfirms.Add(1)
	go func() {
		defer s.approvalConfirms.Done()
		defer job.releaseSessionForApproval()
		// The submission guard is released only when confirmation work is
		// over (the 30s window, an early terminal/cancel/revoke exit, or the
		// card reaching a final state). Until then a second decision is
		// rejected locally instead of racing upstream.
		defer s.finishApprovalSubmission(submissionKey)
		s.confirmApprovalDecision(job, approvalID, decision, baseSeq, gen)
	}()
}

func (s *Service) finishApprovalSubmission(key string) {
	s.approvalMu.Lock()
	delete(s.approvalDeciding, key)
	s.approvalMu.Unlock()
}

// approvalGrantMatches reports whether the grant captured at admission is
// still the current one. It uses the same gate as dispatch/publication.
func (s *Service) approvalGrantMatches(accountID string, gen uint64) bool {
	s.approvalGate.RLock()
	defer s.approvalGate.RUnlock()
	enabled, current := s.approvalAccess(accountID)
	return enabled && current == gen
}

// confirmApprovalDecision re-reads the approval state and history for up to the
// 30s confirmation window. A 2xx alone never becomes "confirmed": the card
// shows confirmed only when the approval left pending AND the agent produced a
// new assistant/tool event. Otherwise it ends unconfirmed.
//
// A terminal job no longer ends the loop early. The common outcome of a
// decision is that it unblocks the job and the job replies within seconds,
// before the confirmer's first 10s poll. The session hold taken by
// startApprovalConfirmer keeps the upstream connection alive for this window,
// so the final confirmed/unconfirmed write still has real evidence behind it;
// the last poll failing or the approval still pending at the deadline yields
// unconfirmed rather than leaving the card at submitted.
func (s *Service) confirmApprovalDecision(job *ChatJob, approvalID, decision string, baseSeq int64, gen uint64) {
	deadline := time.Now().Add(chatApprovalConfirmWindow)
	statusChanged := false
	continued := "unknown"
	for {
		// A revoke/regrant/rebind stops confirmation work that was admitted
		// under an older grant. The account row may even be gone.
		if !s.approvalGrantMatches(job.AccountID, gen) {
			return
		}
		// A user cancellation is an explicit stop. Finalize from whatever
		// evidence was already collected instead of keeping the connection
		// open for the rest of the window.
		if job.cancelRequested() {
			break
		}
		// The job ended and its connection is already gone (the hold lost a
		// race with worker teardown). No upstream re-read can establish
		// confirmation now, so fail closed immediately.
		if job.terminalWithoutSession() {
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
		if !s.approvalGrantMatches(job.AccountID, gen) {
			return
		}
		if job.cancelRequested() {
			break
		}
		if job.terminalWithoutSession() {
			break
		}
		remaining = time.Until(deadline)
		if remaining <= 0 {
			break
		}
		// Register the read so an identity change cancels both the list and
		// the history request, and keep the admitted generation for the
		// publication check below.
		rctx, readGen, done, enabled := s.beginApprovalRead(context.Background(), job.AccountID)
		if !enabled || readGen != gen {
			done()
			return
		}
		// Bound this list request by the remaining window, not by the fixed
		// poll timeout: a slow request must not push the loop past 30s.
		fetchTimeout := chatApprovalPollTimeout
		if remaining < fetchTimeout {
			fetchTimeout = remaining
		}
		rctx, cancel := context.WithDeadline(rctx, deadline)
		records, err := s.fetchChatApprovalRecordsWithin(rctx, job, fetchTimeout)
		if err == nil {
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
		if time.Now().After(deadline) {
			cancel()
			done()
			break
		}
		// History uses the same absolute deadline (and the same cancelable
		// read context) as the list call.
		continued = s.approvalAgentContinued(rctx, job, baseSeq, deadline)
		cancel()
		done()
		if time.Now().After(deadline) {
			break
		}
		if statusChanged && continued == "yes" {
			break
		}
	}
	state := chatApprovalStateUnconfirmed
	if statusChanged && continued == "yes" {
		state = chatApprovalStateConfirmed
	}
	// Publication is coordinated with revocation and validates the original
	// grant; the final write may follow a terminal job (that is the case this
	// loop exists for), but finalizeApprovalState refuses to replace a card
	// that is already confirmed.
	s.approvalGate.RLock()
	defer s.approvalGate.RUnlock()
	enabled, current := s.approvalAccess(job.AccountID)
	if !enabled || current != gen {
		return
	}
	job.finalizeApprovalState(approvalID, state, decision, statusChanged, continued)
}

func (s *Service) approvalAgentContinued(ctx context.Context, job *ChatJob, baseSeq int64, deadline time.Time) string {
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
	// Derive the history deadline from the same absolute confirmation
	// deadline, capped by the ordinary history timeout.
	histDeadline := deadline
	if cap := time.Now().Add(chatApprovalPollTimeout); cap.Before(histDeadline) {
		histDeadline = cap
	}
	hctx, cancel := context.WithDeadline(ctx, histDeadline)
	defer cancel()
	var hist *chatHistoryResponse
	var err error
	if hs, ok := sess.(chatHistoryWithinSession); ok {
		hist, err = hs.HistoryWithin(hctx, job.SessionID, 20, 0)
	} else {
		hist, err = sess.History(hctx, job.SessionID, 20, 0)
	}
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

// CoordinatePeerDeletion runs fn (the peer-deletion transaction) while
// holding the approval dispatch gate for writing and, on success, invalidates
// the peer's Muse account jobs/snapshots. Both the admin delete route and any
// other peer-deletion caller must use this instead of deleting muse_accounts
// behind the service's back: once a decision has read the enabled row it must
// not be able to use the still-open session after the identity is gone.
func (s *Service) CoordinatePeerDeletion(peerID string, fn func() (int64, error)) (int64, error) {
	if s == nil {
		return fn()
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	a, err := s.st.GetMuseAccountByPeer(peerID)
	if err != nil {
		return 0, err
	}
	accountID := ""
	if a != nil {
		accountID = a.ID
		s.cancelApprovalReadsForAccount(accountID)
	}
	s.approvalGate.Lock()
	defer s.approvalGate.Unlock()
	if accountID != "" {
		s.cancelApprovalReadsForAccount(accountID)
		s.bumpApprovalGenerationLocked(accountID)
	}
	n, err := fn()
	if err != nil {
		return n, err
	}
	if accountID != "" {
		s.clearApprovalsForAccountLocked(accountID)
		s.invalidateChatsForAccountLocked(accountID)
	}
	return n, nil
}

// PrunePeers is the retention seam for peer pruning. It performs the normal
// store prune (never silently skips it) but runs it under the approval gate
// after invalidating the affected accounts, so pruning cannot remove a row
// between a decision's admission read and its dispatch.
func (s *Service) PrunePeers(olderThan int64) (int64, error) {
	if s == nil {
		return 0, nil
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	accounts, err := s.st.ListMuseAccountsForPeerPrune(olderThan)
	if err != nil {
		return 0, err
	}
	for _, a := range accounts {
		s.cancelApprovalReadsForAccount(a.ID)
	}
	s.approvalGate.Lock()
	defer s.approvalGate.Unlock()
	for _, a := range accounts {
		s.cancelApprovalReadsForAccount(a.ID)
		s.bumpApprovalGenerationLocked(a.ID)
	}
	n, err := s.st.PrunePeers(olderThan)
	if err != nil {
		return n, err
	}
	for _, a := range accounts {
		s.clearApprovalsForAccountLocked(a.ID)
		s.invalidateChatsForAccountLocked(a.ID)
	}
	return n, nil
}

// SetApprovalAccess flips the per-member approval switch (D6). Enabling needs
// the same deploy/identity preconditions as chat access; disabling is always
// allowed and immediately clears any card snapshot for that account.
//
// It takes opMu so the read-modify-write cannot race a whole-row
// SaveMuseAccount (keepalive, reauthorize, update, chat preparation), and the
// approval gate's write side so a decision already in its final check +
// dispatch either completes first or observes the new value.
func (s *Service) SetApprovalAccess(accountID string, enabled bool, reason, actor string) (*Account, error) {
	if s == nil {
		return nil, admissionErr(503, "muse_chat_disabled", 0)
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		actor = "admin"
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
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
	// Cancel in-flight approval reads before waiting for the write side so a
	// slow list/history call cannot hold revocation past its deadline. The
	// second cancel covers reads admitted in the window before the writer
	// acquired approvalGate.
	s.cancelApprovalReadsForAccount(a.ID)
	s.approvalGate.Lock()
	s.cancelApprovalReadsForAccount(a.ID)
	err = s.st.SetMuseApprovalAccess(a.ID, enabled, actor, action,
		truncate(detail, chatAuditDetail), now)
	if err == nil {
		// Grant and revoke both start a new authorization generation: work
		// admitted under the previous switch value must not be validated by
		// the new one.
		s.bumpApprovalGenerationLocked(a.ID)
		if !enabled {
			s.clearApprovalsForAccountLocked(a.ID)
		}
	}
	s.approvalGate.Unlock()
	if err != nil {
		return nil, err
	}
	updated, gerr := s.st.GetMuseAccount(a.ID)
	if gerr != nil {
		return nil, gerr
	}
	if updated == nil {
		return nil, ErrNotFound
	}
	return s.toAccount(updated), nil
}

// clearApprovalsForAccountLocked clears snapshots for one account. The caller
// must hold approvalGate for writing: that is what prevents an in-flight
// poller/confirmer from republishing a fetched list after revocation.
func (s *Service) clearApprovalsForAccountLocked(accountID string) {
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

// invalidateChatsForAccountLocked synchronously marks the account's active
// jobs canceled and cancels their worker contexts. It performs no network I/O,
// so it is safe while holding approvalGate for writing; the best-effort
// upstream cancel is left to the caller's async cancellation pass.
func (s *Service) invalidateChatsForAccountLocked(accountID string) {
	if s == nil || accountID == "" {
		return
	}
	s.chatMu.Lock()
	jobs := make([]*ChatJob, 0, 4)
	for _, job := range s.chatJobs {
		if job.AccountID == accountID {
			jobs = append(jobs, job)
		}
	}
	s.chatMu.Unlock()
	for _, job := range jobs {
		job.mu.Lock()
		if isChatTerminal(job.Status) {
			job.mu.Unlock()
			continue
		}
		job.Canceled = true
		if job.Cancel == "" {
			job.Cancel = "skipped"
		}
		cancel := job.cancel
		job.mu.Unlock()
		if cancel != nil {
			cancel()
		}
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

func (j *ChatJob) resolvedSessionIDLocked() string {
	if j.resolvedSID != "" {
		return j.resolvedSID
	}
	return j.SessionID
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
	return j.approvalRoundSnapshotLocked()
}

func (j *ChatJob) approvalRoundSnapshotLocked() (map[string]bool, map[string]bool, bool) {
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

// roundStartMSLocked returns this round's start in Unix milliseconds, or 0
// when SentAt was never recorded. 0 is fail-closed: Option C does not apply.
// When only whole-second SentAt is available, the start is rounded up to the
// next second because an approval requested earlier in the send second cannot
// be proven to belong to this round.
func (j *ChatJob) roundStartMSLocked() int64 {
	if j.SentAt <= 0 {
		return 0
	}
	if j.sentAtMS > 0 {
		return j.sentAtMS
	}
	return (j.SentAt + 1) * 1000
}

// approvalBinding captures the session/round context used to bind approvals.
// Callers that need a stable view across a list pass the pending count counted
// from that same list.
func (j *ChatJob) approvalBinding(pendingInSession int) chatApprovalBinding {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.approvalBindingLocked(pendingInSession)
}

func (j *ChatJob) approvalBindingLocked(pendingInSession int) chatApprovalBinding {
	msg, tool, ambiguous := j.approvalRoundSnapshotLocked()
	return chatApprovalBinding{
		sid:              j.resolvedSessionIDLocked(),
		messageIDs:       msg,
		toolIDs:          tool,
		ambiguous:        ambiguous,
		pendingInSession: pendingInSession,
		roundStartMS:     j.roundStartMSLocked(),
	}
}

// setApprovalsIfWaiting publishes a list snapshot only while the job is still
// in its waiting window. The status check and the write share one job-lock
// critical section, so a cancellation/completion cannot interleave and leave a
// freshly written card on a job that already ended.
func (j *ChatJob) setApprovalsIfWaiting(views []ChatApprovalView) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.Canceled || isChatTerminal(j.Status) || j.Status != ChatStatusWaiting {
		return false
	}
	observedAtMS := j.approvalNowMSLocked()
	j.setApprovalsLocked(views, observedAtMS)
	// Record the successful list read even when the list is empty. A zero
	// timestamp therefore means "never successfully read", which the terminal
	// warning and the console must not confuse with an observed empty list.
	j.approvalsObservedAtMS = observedAtMS
	return true
}

func (j *ChatJob) approvalNowMSLocked() int64 {
	if j.nowFn != nil {
		return j.nowFn().UnixMilli()
	}
	return time.Now().UnixMilli()
}

// approvalStateKeepsLocalHistory reports whether a card that vanished from the
// upstream pending list must still be retained locally. These are the states
// the confirmer/decision path writes; "expired" is a projection of an upstream
// pending record and must not accumulate once the record disappears.
func approvalStateKeepsLocalHistory(state string) bool {
	switch state {
	case chatApprovalStateSubmitted, chatApprovalStateConfirmed,
		chatApprovalStateUnconfirmed, chatApprovalStateConflict, chatApprovalStateFailed:
		return true
	}
	return false
}

// setApprovalsLocked merges the latest upstream snapshot with local decision
// state. A card that is already submitting/submitted/confirmed must survive the
// moment its approval disappears from the pending list: the confirmer still
// needs a place to publish confirmed/unconfirmed. Pending and expired cards
// that vanish upstream are dropped, and the merged snapshot is capped at
// chatApprovalMaxItems.
func (j *ChatJob) setApprovalsLocked(views []ChatApprovalView, observedAtMS int64) {
	previous := make(map[string]ChatApprovalView, len(j.approvals))
	for _, v := range j.approvals {
		previous[v.ApprovalID] = v
	}
	limit := chatApprovalMaxItems
	if limit <= 0 {
		limit = 100
	}
	out := make([]ChatApprovalView, 0, limit)
	seen := make(map[string]bool, len(views))
	for _, v := range views {
		if len(out) >= limit {
			break
		}
		if v.ScopeKeys == nil {
			v.ScopeKeys = []string{}
		}
		if v.DecisionOptions == nil {
			v.DecisionOptions = []string{}
		}
		// Every card returned by a successful list read was observed now.
		v.LastObservedAtMS = observedAtMS
		if old, ok := previous[v.ApprovalID]; ok {
			// Observation history is monotonic across refreshes, including
			// refreshes that later lose eligibility.
			if v.FirstActionableAtMS == 0 || (old.FirstActionableAtMS > 0 && old.FirstActionableAtMS < v.FirstActionableAtMS) {
				v.FirstActionableAtMS = old.FirstActionableAtMS
			}
			if old.SubmissionDispatched || j.approvalDispatched[v.ApprovalID] {
				v.SubmissionDispatched = true
			}
			// Merge local state BEFORE computing the first decidable moment:
			// a card forced read-only by an older local state must not record
			// an actionable transition that was never published as decidable.
			if old.State != "" && old.State != chatApprovalStatePending {
				v.State = old.State
				v.Decision = old.Decision
				v.StatusChanged = old.StatusChanged
				v.AgentContinued = old.AgentContinued
				v.Actionable = false
			}
		}
		if v.SubmissionDispatched {
			v.Actionable = false
		}
		if v.FirstActionableAtMS == 0 && v.Actionable && v.State == chatApprovalStatePending {
			v.FirstActionableAtMS = observedAtMS
		}
		out = append(out, v)
		seen[v.ApprovalID] = true
	}
	for _, old := range j.approvals {
		if len(out) >= limit {
			break
		}
		if seen[old.ApprovalID] || !approvalStateKeepsLocalHistory(old.State) {
			continue
		}
		out = append(out, old)
		seen[old.ApprovalID] = true
	}
	j.approvals = out
}

func (j *ChatJob) clearApprovals() {
	j.mu.Lock()
	j.approvals = nil
	j.approvalDispatched = nil
	j.mu.Unlock()
}

// markApprovalDispatchedLocked records that the decide frame for approvalID has
// been written. The caller must hold job.mu, and must have set this before
// releasing it, so the terminal classifier can distinguish "never submitted"
// from "submitted, result unknown".
func (j *ChatJob) markApprovalDispatchedLocked(approvalID string) {
	if approvalID == "" {
		return
	}
	if j.approvalDispatched == nil {
		j.approvalDispatched = map[string]bool{}
	}
	j.approvalDispatched[approvalID] = true
	for i := range j.approvals {
		if j.approvals[i].ApprovalID == approvalID {
			j.approvals[i].SubmissionDispatched = true
			j.approvals[i].Actionable = false
			return
		}
	}
}

// approvalOrphanViewsLocked is the read-only snapshot used to freeze the
// terminal classification. It carries the same in-flight marker the console
// sees, including cards that were not in the last list snapshot.
func (j *ChatJob) approvalOrphanViewsLocked() []ChatApprovalView {
	out := make([]ChatApprovalView, 0, len(j.approvals))
	for _, v := range j.approvals {
		if j.approvalDispatched[v.ApprovalID] {
			v.SubmissionDispatched = true
			v.Actionable = false
		}
		out = append(out, v)
	}
	return out
}

func (j *ChatJob) approvalViewsLocked() []ChatApprovalView {
	out := make([]ChatApprovalView, 0, len(j.approvals))
	terminal := isChatTerminal(j.Status)
	now := time.Now()
	if j.nowFn != nil {
		now = j.nowFn()
	}
	for _, v := range j.approvals {
		if v.ScopeKeys == nil {
			v.ScopeKeys = []string{}
		}
		if v.DecisionOptions == nil {
			v.DecisionOptions = []string{}
		}
		if j.approvalDispatched[v.ApprovalID] {
			v.SubmissionDispatched = true
			v.Actionable = false
		}
		// Apply the upstream timestamp when serving a cached card too: a
		// pending snapshot taken before expiry must not keep enabled buttons
		// (or an actionable flag) until the next successful poll.
		if v.State == chatApprovalStatePending && approvalExpiredAt(&v, now) {
			v.State = chatApprovalStateExpired
			v.Actionable = false
		}
		if terminal {
			v.Frozen = true
			v.Actionable = false
		}
		out = append(out, v)
	}
	return out
}

// publishApprovalExpiredLocked publishes the read-only expired projection of a
// rejected decision, but only while access is still granted and the job is
// still waiting. The caller holds approvalGate for reading (the decision path)
// and must not hold job.mu; the job state is re-checked atomically with the
// write.
func (s *Service) publishApprovalExpiredLocked(job *ChatJob, rec *chatApprovalRecord, association, reason string) {
	if s == nil || job == nil || rec == nil {
		return
	}
	enabled, _ := s.approvalAccess(job.AccountID)
	if !enabled {
		return
	}
	v := rec.view
	v.State = chatApprovalStateExpired
	v.Association = association
	v.AssociationReason = reason
	v.Actionable = false
	job.publishApprovalViewIfWaiting(v)
}

func (j *ChatJob) publishApprovalViewIfWaiting(v ChatApprovalView) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.Canceled || isChatTerminal(j.Status) || j.Status != ChatStatusWaiting {
		return false
	}
	j.upsertApprovalViewLocked(v)
	return true
}

func (j *ChatJob) upsertApprovalView(v ChatApprovalView) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.upsertApprovalViewLocked(v)
}

func (j *ChatJob) upsertApprovalViewLocked(v ChatApprovalView) {
	if v.ApprovalID == "" {
		return
	}
	if v.ScopeKeys == nil {
		v.ScopeKeys = []string{}
	}
	if v.DecisionOptions == nil {
		v.DecisionOptions = []string{}
	}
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
		// A single-card update (2xx, dispatch-time expiry) carries a freshly
		// decoded view: it must not erase the observation history or the
		// in-flight marker recorded by the list/decision path.
		if v.LastObservedAtMS == 0 {
			v.LastObservedAtMS = j.approvals[i].LastObservedAtMS
		}
		if old := j.approvals[i].FirstActionableAtMS; old > 0 && (v.FirstActionableAtMS == 0 || old < v.FirstActionableAtMS) {
			v.FirstActionableAtMS = old
		}
		if j.approvalDispatched[v.ApprovalID] {
			v.SubmissionDispatched = true
			v.Actionable = false
		}
		j.approvals[i] = v
		return
	}
	if len(j.approvals) >= chatApprovalMaxItems {
		// Keep the bound on the merged snapshot: prefer evicting an expired
		// record, otherwise refuse to grow past the cap.
		drop := -1
		for i := range j.approvals {
			if j.approvals[i].State == chatApprovalStateExpired {
				drop = i
				break
			}
		}
		if drop < 0 {
			return
		}
		j.approvals = append(j.approvals[:drop], j.approvals[drop+1:]...)
	}
	j.approvals = append(j.approvals, v)
}

func (j *ChatJob) updateApprovalState(approvalID, state, decision string, statusChanged bool, continued string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.updateApprovalStateLocked(approvalID, state, decision, statusChanged, continued)
}

// finalizeApprovalState publishes the confirmation result even after the job
// reached a terminal status: a decision commonly unblocks the job and the job
// replies within seconds, before the first poll, so leaving the card frozen at
// submitted is exactly the case this write fixes. The write is atomic with the
// job lock, and updateApprovalStateLocked refuses to replace a confirmed card,
// so no later unconfirmed (or any other) write can downgrade it.
func (j *ChatJob) finalizeApprovalState(approvalID, state, decision string, statusChanged bool, continued string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.updateApprovalStateLocked(approvalID, state, decision, statusChanged, continued)
}

// updateApprovalStateLocked applies a transition to an existing card and
// reports whether it wrote. A confirmed card is immutable: every later caller
// (the confirmer and the decision paths) is refused here, under the same lock
// that would perform the write, so "confirmed" can never be downgraded or
// rewritten.
func (j *ChatJob) updateApprovalStateLocked(approvalID, state, decision string, statusChanged bool, continued string) bool {
	for i := range j.approvals {
		if j.approvals[i].ApprovalID != approvalID {
			continue
		}
		if j.approvals[i].State == chatApprovalStateConfirmed {
			return false
		}
		j.approvals[i].State = state
		// Any committed transition ends the "result unknown" phase.
		delete(j.approvalDispatched, approvalID)
		j.approvals[i].SubmissionDispatched = false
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
		return true
	}
	return false
}

func (j *ChatJob) approvalByID(approvalID string) *ChatApprovalView {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := range j.approvals {
		if j.approvals[i].ApprovalID == approvalID {
			v := j.approvals[i]
			if j.approvalDispatched[v.ApprovalID] {
				v.SubmissionDispatched = true
				v.Actionable = false
			}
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
