package muse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlixWang/agent-relay/internal/store"
)

func (e *chatTestEnv) enableApprovalAccess(t *testing.T) {
	t.Helper()
	if _, err := e.svc.SetApprovalAccess(e.account.ID, true, "test", "admin"); err != nil {
		t.Fatalf("enable approval access: %v", err)
	}
	if a, err := e.svc.Get(e.account.ID); err != nil || !a.ApprovalEnabled {
		t.Fatalf("approval access not set: %+v (%v)", a, err)
	}
}

func approvalRecord(id string) map[string]any {
	return map[string]any{
		"approval_id": id,
		"status":      "pending",
		"method":      "POST",
		"display":     map[string]any{"label_text": "POST httpbin.org"},
		"decision_options": []any{
			map[string]any{"kind": "deny"},
			map[string]any{"kind": "allow_once"},
			map[string]any{"kind": "allow_always", "label": map[string]any{
				"kind": "allow_always_scoped", "scope": "destination_domain",
			}},
		},
		"turn_grant_eligible":   true,
		"turn_deny_eligible":    true,
		"request_expires_at_ms": float64(1_900_000_100_000),
		"requested_at_ms":       float64(1_899_999_990_000),
		"scope": map[string]any{
			"session_scope_id": "sid_main",
			"thread_id":        "sid_main",
			// Real pending shape: message_id is the assistant message that
			// carries the blocked tool call. While the approval is pending the
			// runtime does not publish that message (or the blocked tool call)
			// to relay-visible history, so neither id is in the round snapshot.
			"message_id":            "assistant-11",
			"tool_call_id":          "tool-11",
			"submission_message_id": "user-11",
		},
		"scheme": "https", "host": "httpbin.org", "port": float64(443),
		"path": "/post?secret=path", "payload": map[string]any{"body": "never-show"},
		"observed_command": "curl secret", "reason": "because",
	}
}

func approvalsBody(records ...map[string]any) []byte {
	payload := map[string]any{
		"ok": true,
		"result": map[string]any{
			"pending":           records,
			"pending_approvals": []any{},
			"recent":            []any{},
			"schema_version":    1,
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func testApprovalJob() *ChatJob {
	return &ChatJob{
		ID: "mc_test", SessionID: "", resolvedSID: "sid_main",
		UserSeq: 11, Baseline: 10, userMessageID: "user-11",
		SentAt:           1_899_999_980,
		sentAtMS:         1_899_999_980_000,
		roundToolCallIDs: map[string]bool{"tool-1": true},
		Status:           ChatStatusWaiting,
	}
}

func testApprovalNow() time.Time {
	return time.Unix(1_900_000_000, 0)
}

func waitApprovalView(t *testing.T, svc *Service, chatID, approvalID string) *ChatApprovalView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if v, err := svc.GetChat(chatID); err == nil {
			for i := range v.Approvals {
				if v.Approvals[i].ApprovalID == approvalID {
					out := v.Approvals[i]
					return &out
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	v, _ := svc.GetChat(chatID)
	t.Fatalf("approval %s not visible on %s: %+v", approvalID, chatID, v)
	return nil
}

func approvalViewByID(views []ChatApprovalView, id string) *ChatApprovalView {
	for i := range views {
		if views[i].ApprovalID == id {
			return &views[i]
		}
	}
	return nil
}

func TestChatApprovalParseSafeProjectionAndOptionShapes(t *testing.T) {
	compact := map[string]any{
		"approval_id": "ap_1", "status": "pending",
		"display": map[string]any{"label_text": "POST httpbin.org"},
		"decision_options": []any{
			"deny", map[string]any{"kind": "allow_once"},
			map[string]any{"kind": "allow_always", "label": map[string]any{
				"kind": "allow_always_scoped", "scope": "destination_domain",
			}},
		},
		"request_expires_at_ms": float64(1_900_000_100_000),
		"scope": map[string]any{"session_scope_id": "sid_main", "thread_id": "sid_main",
			"message_id": "user-11", "tool_call_id": "tool-1",
			"observed_command": "curl secret", "weird_key": "unexpected"},
		"payload": map[string]any{"body": "never-show"},
	}
	full := map[string]any{
		"approval_id": "ap_1", "status": "pending", "method": "POST",
		"turn_grant_eligible": true, "turn_deny_eligible": true,
		"session_scope_id": "sid_main", "message_id": "user-11", "tool_call_id": "tool-1",
		"scheme": "https", "host": "httpbin.org", "port": float64(443), "path": "/post?secret=path",
		"observed_command": "curl secret", "rich_explanation": "never-show",
	}
	body := func() []byte {
		b, _ := json.Marshal(map[string]any{"ok": true, "result": map[string]any{
			"pending": []any{full}, "pending_approvals": []any{compact}, "schema_version": 1,
		}})
		return b
	}()
	records, err := parseChatApprovals(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	views := buildApprovalViews(records, testApprovalJob(), testApprovalNow())
	if len(views) != 1 {
		t.Fatalf("views: %+v", views)
	}
	v := views[0]
	if v.Method != "POST" || v.Path != "https://httpbin.org" {
		t.Fatalf("projection: %+v", v)
	}
	if strings.Join(v.DecisionOptions, ",") != "deny,allow_once,allow_always" {
		t.Fatalf("safe options: %+v", v.DecisionOptions)
	}
	if !v.AllowOnce || !v.AllowAlways || !v.Deny || !v.Actionable || v.Association != "round" {
		t.Fatalf("eligible round view: %+v", v)
	}
	if got := strings.Join(v.ScopeKeys, ","); got != "message_id,session_scope_id,thread_id,tool_call_id" {
		t.Fatalf("scope keys must use the strict allowlist: %q", got)
	}
	raw, _ := json.Marshal(v)
	for _, forbidden := range []string{"never-show", "curl secret", "/post", "payload", "observed_command", "rich_explanation", "label_text", "POST httpbin.org", "weird_key", "unexpected"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("view leaked %q: %s", forbidden, raw)
		}
	}

	// allow_always alone is now a decidable single-button card: the user
	// explicitly asked for it on 2026-11-29, overturning the old D8 ban. It
	// is still limited to what upstream actually offered with a verified
	// destination-domain label.
	allowAlwaysOnly := approvalRecord("ap_2")
	allowAlwaysOnly["decision_options"] = []any{map[string]any{"kind": "allow_always", "label": map[string]any{
		"kind": "allow_always_scoped", "scope": "destination_domain",
	}}}
	allowAlwaysOnly["turn_grant_eligible"] = false
	allowAlwaysOnly["scope"] = map[string]any{"session_scope_id": "sid_main", "message_id": "user-11", "tool_call_id": "tool-1"}
	records, err = parseChatApprovals(approvalsBody(allowAlwaysOnly))
	if err != nil {
		t.Fatalf("parse allow_always: %v", err)
	}
	views = buildApprovalViews(records, testApprovalJob(), testApprovalNow())
	if len(views) != 1 || strings.Join(views[0].DecisionOptions, ",") != "allow_always" ||
		!views[0].AllowAlways || views[0].AllowOnce || views[0].Deny || !views[0].Actionable {
		t.Fatalf("allow_always-only must be decidable: %+v", views)
	}

	// Missing turn eligibility no longer hides allow_once (turn_grant_eligible
	// is not the allow_once gate). Deny still needs turn_deny_eligible, so it
	// stays hidden here. This is the core behaviour change of this task.
	missing := approvalRecord("ap_3")
	missing["decision_options"] = []any{"deny", "allow_once"}
	delete(missing, "turn_grant_eligible")
	delete(missing, "turn_deny_eligible")
	records, err = parseChatApprovals(approvalsBody(missing))
	if err != nil {
		t.Fatalf("parse missing: %v", err)
	}
	views = buildApprovalViews(records, testApprovalJob(), testApprovalNow())
	if len(views) != 1 || !views[0].AllowOnce || views[0].AllowAlways || views[0].Deny || !views[0].Actionable ||
		views[0].TurnGrantEligible || views[0].TurnDenyEligible {
		t.Fatalf("allow_once must not require turn_grant_eligible: %+v", views)
	}

	noStatus := approvalRecord("ap_4")
	delete(noStatus, "status")
	records, err = parseChatApprovals(approvalsBody(noStatus))
	if err != nil {
		t.Fatalf("parse no status: %v", err)
	}
	views = buildApprovalViews(records, testApprovalJob(), testApprovalNow())
	if len(views) != 1 || views[0].State != "unknown" || views[0].Actionable {
		t.Fatalf("missing status must be read-only: %+v", views)
	}
}

func TestChatApprovalAllowAlwaysRequiresVerifiedDestinationDomainScope(t *testing.T) {
	// This is the observed production split: the full pending list carries
	// bare strings, while the compact pending_approvals projection carries
	// the label metadata that says which scope the grant would use.
	body := func(option any) []byte {
		full := map[string]any{
			"approval_id": "ap_scope", "status": "pending",
			"decision_options":    []any{"allow_once", "allow_always", "deny"},
			"turn_deny_eligible":  true,
			"turn_grant_eligible": false,
			"scope":               map[string]any{"session_scope_id": "sid_main", "message_id": "user-11", "tool_call_id": "tool-1"},
		}
		compact := map[string]any{
			"approval_id": "ap_scope", "status": "pending",
			"decision_options": []any{
				map[string]any{"kind": "allow_once"},
				option,
				map[string]any{"kind": "deny"},
			},
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "result": map[string]any{
			"pending": []any{full}, "pending_approvals": []any{compact}, "schema_version": 1,
		}})
		return b
	}
	scoped := map[string]any{"kind": "allow_always", "label": map[string]any{
		"kind": "allow_always_scoped", "scope": "destination_domain",
	}}
	cases := []struct {
		name      string
		option    any
		want      bool
		wantPerm  bool
		wantKinds string
	}{
		{"observed destination-domain label", scoped, true, true, "deny,allow_once,allow_always"},
		{"missing label", map[string]any{"kind": "allow_always"}, false, false, "deny,allow_once"},
		{"different scope", map[string]any{"kind": "allow_always", "label": map[string]any{
			"kind": "allow_always_scoped", "scope": "session",
		}}, false, false, "deny,allow_once"},
		{"bare allow_always string", "allow_always", false, false, "deny,allow_once"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			records, err := parseChatApprovals(body(tc.option))
			if err != nil || len(records) != 1 {
				t.Fatalf("parse: %+v %v", records, err)
			}
			views := buildApprovalViews(records, testApprovalJob(), testApprovalNow())
			if len(views) != 1 {
				t.Fatalf("views: %+v", views)
			}
			v := views[0]
			if v.AllowAlways != tc.want {
				t.Fatalf("allow_always=%v, want %v: %+v", v.AllowAlways, tc.want, v)
			}
			if got := strings.Join(v.DecisionOptions, ","); got != tc.wantKinds {
				t.Fatalf("decision options = %q, want %q", got, tc.wantKinds)
			}
			if !v.AllowOnce || !v.Deny || !v.Actionable {
				t.Fatalf("other options must stay available: %+v", v)
			}
			err = approvalDecisionAllowed(&records[0], ChatProbeDecisionAllowAlways)
			if tc.wantPerm && err != nil {
				t.Fatalf("verified scope rejected: %v", err)
			}
			if !tc.wantPerm && (err == nil || approvalAdmission(t, err).Code != "decision_not_allowed") {
				t.Fatalf("unverified scope admitted: %v", err)
			}
		})
	}
}

func TestChatApprovalAssociationRules(t *testing.T) {
	job := testApprovalJob()
	cases := []struct {
		name  string
		scope map[string]any
		want  string
		why   string
	}{
		// Exact tool-call-level match: both ids are in the snapshot.
		{"exact round", map[string]any{"session_scope_id": "sid_main", "message_id": "user-11", "tool_call_id": "tool-1"}, "round", ""},
		// The real pending shape: message_id is the assistant message carrying
		// the blocked tool call and tool_call_id is that call; neither is in
		// relay-visible history while pending. submission_message_id is the
		// assistant/execution message id too (probe 2026-11-29), so there is no
		// submission fallback: this stays a read-only session association.
		{"real pending shape", map[string]any{"session_scope_id": "sid_main", "message_id": "assistant-11", "tool_call_id": "tool-11", "submission_message_id": "user-11"}, "session", "message_mismatch"},
		{"submission alone cannot bind", map[string]any{"session_scope_id": "sid_main", "message_id": "assistant-11", "submission_message_id": "user-11"}, "session", "message_mismatch"},
		// No tool relaxation on an exact message match either.
		{"no tool relaxation on exact message", map[string]any{"session_scope_id": "sid_main", "message_id": "user-11", "tool_call_id": "tool-99"}, "session", "tool_call_mismatch"},
		{"tool only", map[string]any{"session_scope_id": "sid_main", "tool_call_id": "tool-1"}, "round", ""},
		{"tool mismatch", map[string]any{"session_scope_id": "sid_main", "tool_call_id": "tool-99"}, "session", "tool_call_mismatch"},
		{"message mismatch", map[string]any{"session_scope_id": "sid_main", "message_id": "user-99"}, "session", "message_mismatch"},
		{"session only", map[string]any{"session_scope_id": "sid_main"}, "session", "session_only"},
		{"scope mismatch", map[string]any{"session_scope_id": "sid_other", "thread_id": "sid_other"}, "unassociated", "scope_mismatch"},
		{"scope missing", map[string]any{}, "unassociated", "scope_missing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := approvalRecord("ap_1")
			rec["scope"] = tc.scope
			records, err := parseChatApprovals(approvalsBody(rec))
			if err != nil || len(records) != 1 {
				t.Fatalf("parse: %+v %v", records, err)
			}
			assoc, why := associateChatApproval(&records[0], job)
			if assoc != tc.want || why != tc.why {
				t.Fatalf("assoc=%q why=%q, want %q/%q", assoc, why, tc.want, tc.why)
			}
		})
	}

	unresolved := testApprovalJob()
	unresolved.resolvedSID = ""
	if assoc, why := associateChatApproval(&chatApprovalRecord{scope: chatApprovalScope{sessionScopeID: "sid_main"}}, unresolved); assoc != "unassociated" || why != "session_unresolved" {
		t.Fatalf("unresolved session: %q/%q", assoc, why)
	}

	ambiguous := testApprovalJob()
	ambiguous.roundAmbiguous = true
	rec := approvalRecord("ap_1")
	records, _ := parseChatApprovals(approvalsBody(rec))
	if assoc, why := associateChatApproval(&records[0], ambiguous); assoc != "unassociated" || why != "round_ambiguous" {
		t.Fatalf("ambiguous round: %q/%q", assoc, why)
	}
}

// TestChatApprovalMergeRequestedAtMS pins the compact/full merge: the compact
// summary may omit requested_at_ms and the full record supplies it. Without
// the merge the session-level gate would fail closed on a real record.
func TestChatApprovalMergeRequestedAtMS(t *testing.T) {
	compact := approvalRecord("ap_merge")
	delete(compact, "requested_at_ms")
	full := map[string]any{
		"approval_id":     "ap_merge",
		"status":          "pending",
		"requested_at_ms": float64(1_899_999_990_000),
	}
	body, _ := json.Marshal(map[string]any{"ok": true, "result": map[string]any{
		"pending": []any{full}, "pending_approvals": []any{compact},
	}})
	records, err := parseChatApprovals(body)
	if err != nil || len(records) != 1 {
		t.Fatalf("parse: %+v %v", records, err)
	}
	if records[0].requestedAtMS != 1_899_999_990_000 {
		t.Fatalf("requested_at_ms not merged from the full record: %d", records[0].requestedAtMS)
	}
	views := buildApprovalViews(records, testApprovalJob(), testApprovalNow())
	v := approvalViewByID(views, "ap_merge")
	if v == nil || v.AssociationReason != chatApprovalReasonSessionSinglePending || !v.Actionable {
		t.Fatalf("merged requested_at_ms must enable the gated session path: %+v", v)
	}
}

// TestChatApprovalSessionLevelBinding is the production regression for the
// 2026-11-29 probe: the session check passes via thread_id, while message_id
// (the assistant/execution message), submission_message_id and tool_call_id are
// not in relay-visible history while the approval is pending. With exactly one
// pending approval in the session and requested_at_ms inside the round window,
// Option C makes the card decidable at SESSION level. The association stays
// "session", so the UI tells the operator this is not tool-call-level.
func TestChatApprovalSessionLevelBinding(t *testing.T) {
	const (
		sid          = "697f7c3b-e31b-4fbb-9ba9-c133ab23b9a6"
		executionMsg = "44f10c65-dccc-4453-b53a-e2f9ac717dc6"
		blockedTool  = "call_01a222ef36b9778281871bc0567b753d"
	)
	job := &ChatJob{
		ID: "mc_live_regression", resolvedSID: sid,
		UserSeq: 16294, Baseline: 16293, SentAt: 1_899_999_980, sentAtMS: 1_899_999_980_000,
		Status: ChatStatusWaiting,
	}
	job.noteRoundEvents([]chatEvent{chatUserEvent(16294, "curl -X POST https://httpbin.org/post")})
	messageIDs, toolIDs, ambiguous := job.approvalRoundSnapshot()
	if ambiguous {
		t.Fatal("fixture unexpectedly ambiguous")
	}
	if messageIDs[executionMsg] || toolIDs[blockedTool] {
		t.Fatalf("fixture leaked the unpublished pending ids: messages=%v tools=%v", messageIDs, toolIDs)
	}

	rec := approvalRecord("e9bdf61a-d175-4766-a005-9a436fa9cc61")
	rec["scope"] = map[string]any{
		"session_scope_id":      executionMsg, // assistant/execution message, not the session
		"thread_id":             sid,
		"message_id":            executionMsg,
		"tool_call_id":          blockedTool,
		"submission_message_id": executionMsg,
	}
	rec["requested_at_ms"] = float64(1_899_999_990_000)
	records, err := parseChatApprovals(approvalsBody(rec))
	if err != nil || len(records) != 1 {
		t.Fatalf("parse: %+v %v", records, err)
	}
	// The round-level core must NOT match: there is no submission fallback and
	// no tool relaxation left.
	if assoc, why := associateChatApproval(&records[0], job); assoc != "session" || why != "message_mismatch" {
		t.Fatalf("round-level association = %q/%q, want session/message_mismatch", assoc, why)
	}

	views := buildApprovalViews(records, job, testApprovalNow())
	if len(views) != 1 {
		t.Fatalf("views: %+v", views)
	}
	v := views[0]
	if v.Association != "session" || v.AssociationReason != chatApprovalReasonSessionSinglePending || !v.Actionable {
		t.Fatalf("session-level binding must be actionable: %+v", v)
	}
	if v.Association == "round" {
		t.Fatal("session-level binding must not be reported as round/tool-level")
	}
	if got := strings.Join(v.DecisionOptions, ","); got != "deny,allow_once,allow_always" {
		t.Fatalf("deny must lead and allow_always must be offered when upstream lists it: %q", got)
	}
}

// TestChatApprovalSessionLevelFailClosed pins every gate around Option C. Any
// missing or stale input keeps the card read-only; the exact-round path is
// tested separately and is unaffected by these gates.
func TestChatApprovalSessionLevelFailClosed(t *testing.T) {
	const sid = "sid_main"
	liveRec := func(id string) map[string]any {
		r := approvalRecord(id)
		r["scope"] = map[string]any{
			"session_scope_id":      "assistant-execution",
			"thread_id":             sid,
			"message_id":            "assistant-execution",
			"tool_call_id":          "tool-blocked",
			"submission_message_id": "assistant-execution",
		}
		return r
	}
	sessionOnlyRec := func(id string) map[string]any {
		r := approvalRecord(id)
		r["scope"] = map[string]any{"session_scope_id": sid}
		return r
	}
	otherSessionRec := func(id string) map[string]any {
		r := approvalRecord(id)
		r["scope"] = map[string]any{
			"session_scope_id": "sid_other", "thread_id": "sid_other",
			"message_id": "assistant-other", "tool_call_id": "tool-other",
		}
		return r
	}
	partialScopeRec := func(id string) map[string]any {
		r := approvalRecord(id)
		// Production-shaped second pending: session_scope_id holds the
		// assistant execution message id and thread_id is absent, so neither
		// field says "other session". Ownership is unresolved and must block.
		r["scope"] = map[string]any{
			"session_scope_id": "assistant-execution-other",
			"message_id":       "assistant-other",
			"tool_call_id":     "tool-other",
		}
		return r
	}
	noScopeRec := func(id string) map[string]any {
		r := approvalRecord(id)
		r["scope"] = map[string]any{}
		return r
	}

	tests := []struct {
		name           string
		records        []map[string]any
		mutate         func(*ChatJob)
		wantAssoc      string
		wantReason     string
		wantActionable bool
	}{
		{"in window", []map[string]any{liveRec("ap_live")}, nil,
			"session", chatApprovalReasonSessionSinglePending, true},
		{"exactly at round start", []map[string]any{func() map[string]any {
			r := liveRec("ap_live")
			r["requested_at_ms"] = float64(1_899_999_980_000)
			return r
		}()}, nil, "session", chatApprovalReasonSessionSinglePending, true},
		{"requested_at_ms missing", []map[string]any{func() map[string]any {
			r := liveRec("ap_live")
			delete(r, "requested_at_ms")
			return r
		}()}, nil, "session", "message_mismatch", false},
		{"requested before round start", []map[string]any{func() map[string]any {
			r := liveRec("ap_live")
			r["requested_at_ms"] = float64(1_899_999_979_999)
			return r
		}()}, nil, "session", "message_mismatch", false},
		{"round start unknown", []map[string]any{liveRec("ap_live")}, func(j *ChatJob) {
			j.SentAt = 0
			j.sentAtMS = 0
		}, "session", "message_mismatch", false},
		{"two pending in session", []map[string]any{liveRec("ap_live"), liveRec("ap_second")}, nil,
			"session", "message_mismatch", false},
		{"unattributable pending blocks", []map[string]any{liveRec("ap_live"), noScopeRec("ap_no_scope")}, nil,
			"session", "message_mismatch", false},
		{"partial scope cannot be excluded", []map[string]any{liveRec("ap_live"), partialScopeRec("ap_partial")}, nil,
			"session", "message_mismatch", false},
		{"other session does not block", []map[string]any{liveRec("ap_live"), otherSessionRec("ap_other")}, nil,
			"session", chatApprovalReasonSessionSinglePending, true},
		{"round ambiguous", []map[string]any{liveRec("ap_live")}, func(j *ChatJob) {
			j.roundAmbiguous = true
		}, "unassociated", "round_ambiguous", false},
		{"round ambiguous session-only", []map[string]any{sessionOnlyRec("ap_live")}, func(j *ChatJob) {
			j.roundAmbiguous = true
		}, "session", "session_only", false},
		{"wrong session", []map[string]any{otherSessionRec("ap_live")}, nil,
			"unassociated", "scope_mismatch", false},
		{"scope missing", []map[string]any{noScopeRec("ap_live")}, nil,
			"unassociated", "scope_missing", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			job := &ChatJob{
				ID: "mc_failclosed", resolvedSID: sid,
				UserSeq: 11, Baseline: 10, SentAt: 1_899_999_980, sentAtMS: 1_899_999_980_000,
				Status: ChatStatusWaiting,
			}
			if tc.mutate != nil {
				tc.mutate(job)
			}
			records, err := parseChatApprovals(approvalsBody(tc.records...))
			if err != nil || len(records) != len(tc.records) {
				t.Fatalf("parse: %+v %v", records, err)
			}
			views := buildApprovalViews(records, job, testApprovalNow())
			v := approvalViewByID(views, "ap_live")
			if v == nil {
				t.Fatalf("ap_live missing from views: %+v", views)
			}
			if v.Association != tc.wantAssoc || v.AssociationReason != tc.wantReason || v.Actionable != tc.wantActionable {
				t.Fatalf("got %q/%q actionable=%v, want %q/%q actionable=%v: %+v",
					v.Association, v.AssociationReason, v.Actionable, tc.wantAssoc, tc.wantReason, tc.wantActionable, v)
			}
		})
	}
}

// TestChatApprovalRoundStartMillisecondPrecision pins the Option C round-window
// boundary: SentAt is second-resolution, so two events in the same second can
// only be ordered when the send instant itself is captured in milliseconds.
// Without it, the whole send second is treated as unknown and fails closed.
func TestChatApprovalRoundStartMillisecondPrecision(t *testing.T) {
	const sid = "sid_main"
	liveRec := func(requestedAtMS int64) map[string]any {
		r := approvalRecord("ap_live")
		r["scope"] = map[string]any{
			"session_scope_id": "assistant-execution",
			"thread_id":        sid,
			"message_id":       "assistant-execution",
			"tool_call_id":     "tool-blocked",
		}
		r["requested_at_ms"] = float64(requestedAtMS)
		return r
	}
	tests := []struct {
		name           string
		sentAtSec      int64
		sentAtMS       int64
		requestedAtMS  int64
		wantActionable bool
	}{
		{"after send instant in same second", 1_899_999_980, 1_899_999_980_900, 1_899_999_980_901, true},
		{"before send instant in same second", 1_899_999_980, 1_899_999_980_900, 1_899_999_980_100, false},
		{"exactly at send instant", 1_899_999_980, 1_899_999_980_900, 1_899_999_980_900, true},
		{"seconds-only same second is unknown", 1_899_999_980, 0, 1_899_999_980_500, false},
		{"seconds-only next second is in round", 1_899_999_980, 0, 1_899_999_981_000, true},
		{"before send second", 1_899_999_980, 0, 1_899_999_979_999, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			job := &ChatJob{
				ID: "mc_round_ms", resolvedSID: sid,
				UserSeq: 11, Baseline: 10, SentAt: tc.sentAtSec, sentAtMS: tc.sentAtMS,
				Status: ChatStatusWaiting,
			}
			records, err := parseChatApprovals(approvalsBody(liveRec(tc.requestedAtMS)))
			if err != nil || len(records) != 1 {
				t.Fatalf("parse: %+v %v", records, err)
			}
			views := buildApprovalViews(records, job, testApprovalNow())
			if len(views) != 1 {
				t.Fatalf("views: %+v", views)
			}
			v := views[0]
			if v.Actionable != tc.wantActionable {
				t.Fatalf("actionable=%v, want %v: %+v", v.Actionable, tc.wantActionable, v)
			}
			wantReason := "message_mismatch"
			if tc.wantActionable {
				wantReason = chatApprovalReasonSessionSinglePending
			}
			if v.Association != "session" || v.AssociationReason != wantReason {
				t.Fatalf("association=%q/%q, want session/%q", v.Association, v.AssociationReason, wantReason)
			}
		})
	}

	// Production records the send instant at millisecond precision, not just
	// the whole second used by the console-facing SentAt field.
	job := &ChatJob{}
	job.setSentAt(time.Unix(1_899_999_980, 900_000_000))
	job.mu.Lock()
	got := job.roundStartMSLocked()
	job.mu.Unlock()
	if got != 1_899_999_980_900 {
		t.Fatalf("round start = %d, want 1899999980900", got)
	}
}

// TestChatApprovalRequestedAtOverflowFailsClosed is the Codex M2 regression:
// approvalInt64 must not accept the MaxInt64 value that strconv.ParseInt
// returns alongside an overflow error. Invalid text is unknown, so the session
// gate stays read-only; ordinary epoch-ms strings still parse.
func TestChatApprovalRequestedAtOverflowFailsClosed(t *testing.T) {
	const sid = "sid_main"
	base := func() map[string]any {
		r := approvalRecord("ap_overflow")
		r["scope"] = map[string]any{
			"session_scope_id": "assistant-execution",
			"thread_id":        sid,
			"message_id":       "assistant-execution",
			"tool_call_id":     "tool-blocked",
		}
		return r
	}

	overflow := base()
	overflow["requested_at_ms"] = "9223372036854775808" // MaxInt64 + 1
	records, err := parseChatApprovals(approvalsBody(overflow))
	if err != nil || len(records) != 1 {
		t.Fatalf("parse overflow: %+v %v", records, err)
	}
	if records[0].requestedAtMS != 0 {
		t.Fatalf("overflowing timestamp became %d, want unknown (0)", records[0].requestedAtMS)
	}
	views := buildApprovalViews(records, testApprovalJob(), testApprovalNow())
	if len(views) != 1 || views[0].Actionable || views[0].AssociationReason != "message_mismatch" {
		t.Fatalf("overflowing timestamp must stay read-only: %+v", views)
	}

	ordinary := base()
	ordinary["requested_at_ms"] = "1899999990000"
	records, err = parseChatApprovals(approvalsBody(ordinary))
	if err != nil || len(records) != 1 {
		t.Fatalf("parse ordinary: %+v %v", records, err)
	}
	if records[0].requestedAtMS != 1_899_999_990_000 {
		t.Fatalf("ordinary epoch-ms string parsed as %d", records[0].requestedAtMS)
	}
	views = buildApprovalViews(records, testApprovalJob(), testApprovalNow())
	if len(views) != 1 || !views[0].Actionable || views[0].AssociationReason != chatApprovalReasonSessionSinglePending {
		t.Fatalf("ordinary epoch-ms string must still pass the gate: %+v", views)
	}
}

// TestChatApprovalSkippedEntryBlocksSessionBinding is the Codex H1 regression:
// an entry without a usable approval_id may still be a second pending approval
// in this session. It must never render, but it must make the surviving card
// read-only, and a decision must stop before any upstream POST.
func TestChatApprovalSkippedEntryBlocksSessionBinding(t *testing.T) {
	live := func() map[string]any { return approvalRecord("ap_live") }
	noID := func() map[string]any {
		r := approvalRecord("ap_dropped")
		delete(r, "approval_id")
		return r
	}
	badID := func() map[string]any {
		r := approvalRecord("ap_dropped")
		r["approval_id"] = "bad/id"
		return r
	}
	rawBody := func() []byte {
		valid, _ := json.Marshal(approvalRecord("ap_live"))
		return []byte(fmt.Sprintf(
			`{"ok":true,"result":{"pending":[%s,"not-an-object"],"pending_approvals":[],"recent":[]}}`,
			valid))
	}
	cases := []struct {
		name string
		body []byte
	}{
		{"missing approval id", approvalsBody(live(), noID())},
		{"rejected approval id", approvalsBody(live(), badID())},
		{"undecodable entry", rawBody()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			records, err := parseChatApprovals(tc.body)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			views := buildApprovalViews(records, testApprovalJob(), testApprovalNow())
			if len(views) != 1 || views[0].ApprovalID != "ap_live" {
				t.Fatalf("skipped entry must stay out of the UI: %+v", views)
			}
			if views[0].Actionable || views[0].Association != "session" || views[0].AssociationReason != "message_mismatch" {
				t.Fatalf("surviving card must be read-only: %+v", views[0])
			}

			env := newChatTestEnv(t)
			env.enableApprovalAccess(t)
			sess := &fakeChatSession{resolvedSID: "sid_main"}
			sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
				if verb == http.MethodGet && path == "/approvals" {
					return &appResponse{Status: 200, Body: tc.body, EndBody: true}, nil
				}
				return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
			}
			job := testApprovalJobFor(env, "mc_skipped_block", ChatStatusWaiting, sess)
			installApprovalJob(env, job)

			_, derr := env.svc.DecideApproval(context.Background(), job.ID, "ap_live", "deny")
			ce := approvalAdmission(t, derr)
			if ce.Status != 403 || ce.Code != "approval_unassociated" {
				t.Fatalf("decision got %+v, want 403 approval_unassociated", ce)
			}
			if n := fakePostCalls(sess); n != 0 {
				t.Fatalf("upstream decide was called %d time(s) for a blocked card", n)
			}
		})
	}
}

// TestChatApprovalExactRoundUnaffectedBySessionGate proves Option C is an
// overlay only: an exact message/tool match stays round/actionable even when a
// second approval is pending, and even when requested_at_ms is absent.
func TestChatApprovalExactRoundUnaffectedBySessionGate(t *testing.T) {
	job := testApprovalJob()
	exact := approvalRecord("ap_exact")
	exact["scope"] = map[string]any{
		"session_scope_id": "sid_main", "thread_id": "sid_main",
		"message_id": "user-11", "tool_call_id": "tool-1",
	}
	delete(exact, "requested_at_ms")
	other := approvalRecord("ap_other")
	records, err := parseChatApprovals(approvalsBody(exact, other))
	if err != nil || len(records) != 2 {
		t.Fatalf("parse: %+v %v", records, err)
	}
	views := buildApprovalViews(records, job, testApprovalNow())
	exactView := approvalViewByID(views, "ap_exact")
	if exactView == nil || exactView.Association != "round" || exactView.AssociationReason != "" || !exactView.Actionable {
		t.Fatalf("exact round path changed by Option C gates: %+v", exactView)
	}
	otherView := approvalViewByID(views, "ap_other")
	if otherView == nil || otherView.Association != "session" || otherView.AssociationReason != "message_mismatch" || otherView.Actionable {
		t.Fatalf("non-round card must stay read-only with two pending: %+v", otherView)
	}
}

func TestChatApprovalPollingOnlyWhileWaitingAndSingleFlight(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldTimeout := chatApprovalPollInterval, chatApprovalPollTimeout
	chatApprovalPollInterval, chatApprovalPollTimeout = 20*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() {
		waitApprovalWorkers(t, env.svc)
		chatApprovalPollInterval, chatApprovalPollTimeout = oldEvery, oldTimeout
	})

	var mu sync.Mutex
	calls := 0
	started := make(chan struct{})
	release := make(chan struct{})
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.historyFn = func(call, _ int, _ int64) (*chatHistoryResponse, error) {
		if call == 1 {
			return &chatHistoryResponse{ChatEvents: []chatEvent{chatAssistantEvent(10, "old", "completed")}}, nil
		}
		return &chatHistoryResponse{ChatEvents: []chatEvent{
			chatAssistantEvent(10, "old", "completed"), chatUserEvent(11, "hello muse"),
		}}, nil
	}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb != http.MethodGet || path != "/approvals" {
			return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
		}
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			close(started)
		}
		<-release
		return &appResponse{Status: 200, Body: approvalsBody(approvalRecord("ap_1")), EndBody: true}, nil
	}
	view := env.start(t, &fakeChatGateway{sessions: []*fakeChatSession{sess}}, ChatStartRequest{})
	waitChatStatus(t, env.svc, view.ChatID, ChatStatusWaiting)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("approval poll never started")
	}
	time.Sleep(3 * chatApprovalPollInterval)
	mu.Lock()
	if calls != 1 {
		t.Fatalf("single-flight violated: calls=%d", calls)
	}
	mu.Unlock()
	close(release)
	v := waitApprovalView(t, env.svc, view.ChatID, "ap_1")
	if v.State != chatApprovalStatePending {
		t.Fatalf("pending state: %+v", v)
	}
	if _, err := env.svc.CancelChat(context.Background(), view.ChatID, "admin"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	waitChatDone(t, env.svc, view.ChatID)
	mu.Lock()
	stoppedAt := calls
	mu.Unlock()
	time.Sleep(5 * chatApprovalPollInterval)
	mu.Lock()
	after := calls
	mu.Unlock()
	if after != stoppedAt {
		t.Fatalf("approval polling continued after terminal: before=%d after=%d", stoppedAt, after)
	}
}

type failingAuditStore struct {
	store.Store
	action string
}

func (s *failingAuditStore) AppendAudit(actor, action, detail string, ts int64) error {
	if action == s.action {
		return errors.New("audit unavailable")
	}
	return s.Store.AppendAudit(actor, action, detail, ts)
}

func startApprovalRig(t *testing.T, env *chatTestEnv, decideStatus int, blockDecide bool) (*ChatJobView, *fakeChatSession, func(), *atomic.Int32) {
	t.Helper()
	oldEvery, oldTimeout, oldConfirm, oldConfirmEvery := chatApprovalPollInterval, chatApprovalPollTimeout, chatApprovalConfirmWindow, chatApprovalConfirmEvery
	chatApprovalPollInterval, chatApprovalPollTimeout = 20*time.Millisecond, 500*time.Millisecond
	chatApprovalConfirmWindow, chatApprovalConfirmEvery = time.Second, 100*time.Millisecond
	t.Cleanup(func() {
		waitApprovalWorkers(t, env.svc)
		chatApprovalPollInterval, chatApprovalPollTimeout = oldEvery, oldTimeout
		chatApprovalConfirmWindow, chatApprovalConfirmEvery = oldConfirm, oldConfirmEvery
	})
	var decideCalls atomic.Int32
	decideRelease := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(decideRelease) }) }
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.historyFn = func(call, _ int, _ int64) (*chatHistoryResponse, error) {
		if call == 1 {
			return &chatHistoryResponse{ChatEvents: []chatEvent{chatAssistantEvent(10, "old", "completed")}}, nil
		}
		return &chatHistoryResponse{ChatEvents: []chatEvent{
			chatAssistantEvent(10, "old", "completed"), chatUserEvent(11, "hello muse"),
			{EventName: "tool.progress", Seq: 12, Payload: chatPayload{ToolCallID: "tool-1", Status: "running"}},
		}}, nil
	}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			// This rig sends through StartChat at the fixed test clock, so the
			// request instant must be at/after that send instant, not before it.
			rec := approvalRecord("ap_1")
			rec["requested_at_ms"] = float64(testApprovalNow().UnixMilli())
			return &appResponse{Status: 200, Body: approvalsBody(rec), EndBody: true}, nil
		}
		if verb == http.MethodPost && strings.HasSuffix(path, "/decide") {
			decideCalls.Add(1)
			if blockDecide {
				<-decideRelease
			}
			return &appResponse{Status: decideStatus, Body: []byte(`{}`), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	view := env.start(t, &fakeChatGateway{sessions: []*fakeChatSession{sess}}, ChatStartRequest{})
	waitChatStatus(t, env.svc, view.ChatID, ChatStatusWaiting)
	waitApprovalView(t, env.svc, view.ChatID, "ap_1")
	t.Cleanup(release)
	// Stop the chat worker before the timing-variable cleanup waits for
	// poll/confirmation goroutines: otherwise a late poll could Add to the
	// WaitGroup while it is being waited on.
	t.Cleanup(func() {
		_, _ = env.svc.CancelChat(context.Background(), view.ChatID, "admin")
		waitChatDone(t, env.svc, view.ChatID)
	})
	return view, sess, release, &decideCalls
}

func approvalAdmission(t *testing.T, err error) *ChatAdmissionError {
	t.Helper()
	var ce *ChatAdmissionError
	if !errors.As(err, &ce) {
		t.Fatalf("expected ChatAdmissionError, got %v", err)
	}
	return ce
}

func waitApprovalWorkers(t *testing.T, svc *Service) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		svc.approvalPolls.Wait()
		svc.approvalConfirms.Wait()
		svc.approvalOrphanAudits.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("approval poll/confirmation goroutines did not stop")
	}
}

func TestChatApprovalDecisionValidationAndAuditFailClosed(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	view, sess, _, decideCalls := startApprovalRig(t, env, 200, false)

	// allow_always is now an admitted decision (see
	// TestChatApprovalDecisionBroadenedOptionsReachWire). The kinds the
	// product still does not offer must stay rejected before any upstream
	// call.
	for _, decision := range []string{"allow_session", "allow_today", "deny_always"} {
		if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", decision); err == nil || approvalAdmission(t, err).Code != "invalid_decision" {
			t.Fatalf("%s must stay unsupported: %v", decision, err)
		}
	}
	if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "bad/id", "deny"); err == nil || approvalAdmission(t, err).Code != "invalid_approval_id" {
		t.Fatalf("bad id: %v", err)
	}
	if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "maybe"); err == nil || approvalAdmission(t, err).Code != "invalid_decision" {
		t.Fatalf("bad decision: %v", err)
	}

	// audit fail-closed: no POST decide may leave the process.
	env.svc.st = &failingAuditStore{Store: env.svc.st, action: "muse.chat.approval_deciding"}
	if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "deny"); err == nil || approvalAdmission(t, err).Code != "muse_audit_unavailable" {
		t.Fatalf("audit fail-closed: %v", err)
	}
	sess.mu.Lock()
	posts := 0
	for _, c := range sess.serviceCalls {
		if c.verb == http.MethodPost {
			posts++
		}
	}
	sess.mu.Unlock()
	if posts != 0 {
		t.Fatalf("upstream decide was called despite audit failure: %d", posts)
	}
	_ = decideCalls
}

// TestChatApprovalDecisionBroadenedOptionsReachWire pins the two new
// admission rules from the 2026-11-29 task:
//   - allow_once is offered/admitted with turn_grant_eligible=false as long as
//     upstream decision_options lists it;
//   - allow_always is offered/admitted when upstream lists it, and reaches the
//     wire as the same with_id body (the approval carries its scope; the
//     console has no scope field to send).
//
// A 409 from the fake upstream proves the decision passed every local gate and
// started the POST without starting the asynchronous confirmer.
func TestChatApprovalDecisionBroadenedOptionsReachWire(t *testing.T) {
	tests := []struct {
		name     string
		decision string
		wantBody string
	}{
		{"allow_once ignores turn_grant_eligible", ChatProbeDecisionAllowOnce, `{"approval_id":"ap_1","decision":"allow_once"}`},
		{"allow_always reaches wire", ChatProbeDecisionAllowAlways, `{"approval_id":"ap_1","decision":"allow_always"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newChatTestEnv(t)
			env.enableApprovalAccess(t)
			rec := approvalRecord("ap_1")
			rec["turn_grant_eligible"] = false
			sess := &fakeChatSession{resolvedSID: "sid_main"}
			sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
				switch {
				case verb == http.MethodGet && path == "/approvals":
					return &appResponse{Status: 200, Body: approvalsBody(rec), EndBody: true}, nil
				case verb == http.MethodPost && strings.HasSuffix(path, "/decide"):
					return &appResponse{Status: http.StatusConflict, Body: []byte(`{}`), EndBody: true}, nil
				}
				return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
			}
			job := testApprovalJobFor(env, "mc_allow_"+tc.decision, ChatStatusWaiting, sess)
			installApprovalJob(env, job)

			records, err := parseChatApprovals(approvalsBody(rec))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			views := buildApprovalViews(records, job, testApprovalNow())
			if len(views) != 1 {
				t.Fatalf("views: %+v", views)
			}
			v := views[0]
			if v.TurnGrantEligible || !v.AllowOnce || !v.AllowAlways || !v.Actionable {
				t.Fatalf("card must offer allow_once and allow_always without turn_grant_eligible: %+v", v)
			}
			if got := strings.Join(v.DecisionOptions, ","); got != "deny,allow_once,allow_always" {
				t.Fatalf("button order: %q", got)
			}

			_, err = env.svc.DecideApproval(context.Background(), job.ID, "ap_1", tc.decision)
			if ce := approvalAdmission(t, err); ce.Code != "approval_conflict" {
				t.Fatalf("decision got %+v, want approval_conflict", ce)
			}
			post := ""
			sess.mu.Lock()
			for _, c := range sess.serviceCalls {
				if c.verb == http.MethodPost {
					post = c.body
				}
			}
			sess.mu.Unlock()
			if post != tc.wantBody {
				t.Fatalf("decide body = %q, want %q", post, tc.wantBody)
			}
			// Both audit rows keep the existing shape: decision, binding and
			// result only; no payload/command text.
			for _, action := range []string{"muse.chat.approval_deciding", "muse.chat.approval_decided"} {
				rows, aerr := env.st.ListAudit("", action, 0, 100)
				if aerr != nil {
					t.Fatalf("list audit %s: %v", action, aerr)
				}
				found := false
				for _, row := range rows {
					if strings.Contains(row.Detail, "decision="+tc.decision) &&
						strings.Contains(row.Detail, "binding=session") {
						found = true
					}
					for _, forbidden := range []string{"never-show", "curl secret", "/post"} {
						if strings.Contains(row.Detail, forbidden) {
							t.Fatalf("%s audit leaked %q: %q", action, forbidden, row.Detail)
						}
					}
				}
				if !found {
					t.Fatalf("%s missing decision=%s binding=session: %+v", action, tc.decision, rows)
				}
			}
		})
	}
}

func TestChatApprovalDecisionRejectsAllowAlwaysWithoutVerifiedScope(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing label", func(rec map[string]any) {
			delete(rec["decision_options"].([]any)[2].(map[string]any), "label")
		}},
		{"different scope", func(rec map[string]any) {
			rec["decision_options"].([]any)[2].(map[string]any)["label"] = map[string]any{
				"kind": "allow_always_scoped", "scope": "session",
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newChatTestEnv(t)
			env.enableApprovalAccess(t)
			rec := approvalRecord("ap_1")
			tc.mutate(rec)
			sess := &fakeChatSession{resolvedSID: "sid_main"}
			sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
				if verb == http.MethodGet && path == "/approvals" {
					return &appResponse{Status: 200, Body: approvalsBody(rec), EndBody: true}, nil
				}
				if verb == http.MethodPost && strings.HasSuffix(path, "/decide") {
					return &appResponse{Status: http.StatusConflict, Body: []byte(`{}`), EndBody: true}, nil
				}
				return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
			}
			job := testApprovalJobFor(env, "mc_scope_"+strings.ReplaceAll(tc.name, " ", "_"), ChatStatusWaiting, sess)
			installApprovalJob(env, job)

			// The decide path re-fetches the list. An unverified allow_always
			// label must be rejected there too, before the deciding audit and
			// before any POST reaches upstream.
			_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_1", ChatProbeDecisionAllowAlways)
			ce := approvalAdmission(t, err)
			if ce.Status != 403 || ce.Code != "decision_not_allowed" {
				t.Fatalf("decision got %+v, want decision_not_allowed", ce)
			}
			if n := fakePostCalls(sess); n != 0 {
				t.Fatalf("unverified allow_always reached upstream %d time(s)", n)
			}
		})
	}
}

func TestChatApprovalDecisionAllowedPerOption(t *testing.T) {
	rec := &chatApprovalRecord{
		hasOptions:   true,
		offered:      map[string]bool{"deny": true, "allow_once": true},
		grantPresent: true, grantOK: false,
		denyPresent: true, denyOK: true,
	}
	rec.recompute()
	// turn_grant_eligible=false must not block allow_once.
	if err := approvalDecisionAllowed(rec, ChatProbeDecisionAllowOnce); err != nil {
		t.Fatalf("allow_once rejected with turn_grant_eligible=false: %v", err)
	}
	// An option absent from decision_options stays rejected.
	if err := approvalDecisionAllowed(rec, ChatProbeDecisionAllowAlways); err == nil || approvalAdmission(t, err).Code != "decision_not_allowed" {
		t.Fatalf("allow_always absent from options: %v", err)
	}
	rec.offered[ChatProbeDecisionAllowAlways] = true
	rec.recompute()
	// The outer kind alone is not enough: the card promises a site-scoped
	// grant, so admission requires the verified destination-domain label.
	if err := approvalDecisionAllowed(rec, ChatProbeDecisionAllowAlways); err == nil || approvalAdmission(t, err).Code != "decision_not_allowed" {
		t.Fatalf("allow_always without verified scope: %v", err)
	}
	rec.allowAlwaysScoped = true
	rec.recompute()
	if err := approvalDecisionAllowed(rec, ChatProbeDecisionAllowAlways); err != nil {
		t.Fatalf("allow_always offered with verified scope but rejected: %v", err)
	}
}

func TestChatApprovalDecisionAuditRecordsBinding(t *testing.T) {
	roundRecord := func() map[string]any {
		rec := approvalRecord("ap_1")
		rec["scope"] = map[string]any{
			"session_scope_id": "sid_main", "thread_id": "sid_main",
			"message_id": "user-11", "tool_call_id": "tool-1",
		}
		return rec
	}
	tests := []struct {
		name        string
		record      map[string]any
		wantBinding string
		wantAssoc   string
	}{
		{"session binding", approvalRecord("ap_1"), "session", "session"},
		{"round binding", roundRecord(), "round", "round"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newChatTestEnv(t)
			env.enableApprovalAccess(t)
			sess := &fakeChatSession{resolvedSID: "sid_main"}
			sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
				if verb == http.MethodGet && path == "/approvals" {
					return &appResponse{Status: 200, Body: approvalsBody(tc.record), EndBody: true}, nil
				}
				if verb == http.MethodPost && strings.HasSuffix(path, "/decide") {
					return &appResponse{Status: http.StatusConflict, Body: []byte(`{}`), EndBody: true}, nil
				}
				return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
			}
			job := testApprovalJobFor(env, "mc_binding_"+tc.wantBinding, ChatStatusWaiting, sess)
			installApprovalJob(env, job)

			// 409 after the POST proves the binding was accepted and the
			// upstream decision was attempted; it also avoids starting the
			// asynchronous confirmer in this audit-focused test.
			_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_1", "deny")
			ce := approvalAdmission(t, err)
			if ce.Code != "approval_conflict" {
				t.Fatalf("decision got %+v, want approval_conflict", ce)
			}
			if n := fakePostCalls(sess); n != 1 {
				t.Fatalf("upstream decide posts = %d, want 1", n)
			}
			for _, action := range []string{"muse.chat.approval_deciding", "muse.chat.approval_decided"} {
				rows, aerr := env.st.ListAudit("", action, 0, 100)
				if aerr != nil {
					t.Fatalf("list audit %s: %v", action, aerr)
				}
				if len(rows) != 1 {
					t.Fatalf("%s rows = %d, want 1: %+v", action, len(rows), rows)
				}
				detail := rows[0].Detail
				if !strings.Contains(detail, "binding="+tc.wantBinding) {
					t.Fatalf("%s detail missing binding=%s: %q", action, tc.wantBinding, detail)
				}
				if strings.Contains(detail, "scope_match") {
					t.Fatalf("%s detail still claims scope_match: %q", action, detail)
				}
			}
		})
	}
}

func TestChatApprovalDecisionRejectsNonSingleSessionPending(t *testing.T) {
	tests := []struct {
		name    string
		records []map[string]any
	}{
		{"two pending in session", []map[string]any{approvalRecord("ap_1"), approvalRecord("ap_2")}},
		{"requested_at_ms missing", []map[string]any{func() map[string]any {
			rec := approvalRecord("ap_1")
			delete(rec, "requested_at_ms")
			return rec
		}()}},
		{"requested before round", []map[string]any{func() map[string]any {
			rec := approvalRecord("ap_1")
			rec["requested_at_ms"] = float64(1_899_999_979_999) // SentAt*1000 - 1
			return rec
		}()}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newChatTestEnv(t)
			env.enableApprovalAccess(t)
			sess := &fakeChatSession{resolvedSID: "sid_main"}
			sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
				if verb == http.MethodGet && path == "/approvals" {
					return &appResponse{Status: 200, Body: approvalsBody(tc.records...), EndBody: true}, nil
				}
				return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
			}
			job := testApprovalJobFor(env, "mc_binding_reject", ChatStatusWaiting, sess)
			installApprovalJob(env, job)

			_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_1", "deny")
			ce := approvalAdmission(t, err)
			if ce.Status != 403 || ce.Code != "approval_unassociated" {
				t.Fatalf("decision got %+v, want 403 approval_unassociated", ce)
			}
			if n := fakePostCalls(sess); n != 0 {
				t.Fatalf("upstream decide was called %d time(s) despite a failed gate", n)
			}
		})
	}
}

func TestChatApprovalDecisionSubmitAndAlreadyDeciding(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	view, sess, release, _ := startApprovalRig(t, env, 200, true)

	done := make(chan error, 1)
	go func() {
		_, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "deny")
		done <- err
	}()
	// Wait until the first request has entered the upstream POST.
	deadline := time.Now().Add(3 * time.Second)
	for {
		sess.mu.Lock()
		entered := false
		for _, c := range sess.serviceCalls {
			if c.verb == http.MethodPost {
				entered = true
			}
		}
		sess.mu.Unlock()
		if entered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first decision never reached upstream")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "allow_once"); err == nil || approvalAdmission(t, err).Code != "already_deciding" {
		t.Fatalf("second decision: %v", err)
	}
	// Release the first request and drain its result.
	release()
	if err := <-done; err != nil {
		t.Fatalf("first decision: %v", err)
	}
	v, err := env.svc.GetChat(view.ChatID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	found := false
	for _, a := range v.Approvals {
		if a.ApprovalID == "ap_1" && a.State == chatApprovalStateSubmitted {
			found = true
		}
	}
	if !found {
		t.Fatalf("submitted state missing: %+v", v.Approvals)
	}
	if _, err := env.svc.CancelChat(context.Background(), view.ChatID, "admin"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	waitChatDone(t, env.svc, view.ChatID)
}

func TestChatApprovalDecisionRejectsSecondSubmitUntilConfirmationEnds(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	view, _, _, decideCalls := startApprovalRig(t, env, 200, false)

	if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "deny"); err != nil {
		t.Fatalf("first decision: %v", err)
	}
	if got := decideCalls.Load(); got != 1 {
		t.Fatalf("upstream posts after first decision = %d, want 1", got)
	}
	// The first 2xx made the card read-only, but the mock still lists it as
	// pending. A stale tab must be refused locally: no second POST and no
	// second confirmer.
	if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "allow_once"); err == nil || approvalAdmission(t, err).Code != "approval_conflict" {
		t.Fatalf("second decision: %v", err)
	}
	if got := decideCalls.Load(); got != 1 {
		t.Fatalf("second decision reached upstream: posts = %d, want 1", got)
	}
	key := env.account.ID + "\x00" + "ap_1"
	env.svc.approvalMu.Lock()
	guarded := env.svc.approvalDeciding[key]
	env.svc.approvalMu.Unlock()
	if !guarded {
		t.Fatal("submission guard missing after the 2xx returned")
	}

	// The guard is released when the confirmation window ends, not when the
	// deciding request returns.
	done := make(chan struct{})
	go func() {
		env.svc.approvalConfirms.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("confirmer did not finish")
	}
	env.svc.approvalMu.Lock()
	retained := env.svc.approvalDeciding[key]
	env.svc.approvalMu.Unlock()
	if retained {
		t.Fatal("submission guard retained after confirmation finished")
	}
}

func TestChatApprovalDecisionConflictsAndTerminal(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	view, _, _, _ := startApprovalRig(t, env, http.StatusConflict, false)
	if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "deny"); err == nil || approvalAdmission(t, err).Code != "approval_conflict" {
		t.Fatalf("conflict: %v", err)
	}

	if _, err := env.svc.CancelChat(context.Background(), view.ChatID, "admin"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	waitChatDone(t, env.svc, view.ChatID)
	if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "deny"); !errors.Is(err, ErrChatNotActive) {
		t.Fatalf("terminal decision: %v", err)
	}
}

func TestChatApprovalAccessRequired(t *testing.T) {
	env := newChatTestEnv(t)
	// Do not enable the per-member switch.
	sess := &fakeChatSession{resolvedSID: "sid_main", historyFn: func(call, _ int, _ int64) (*chatHistoryResponse, error) {
		if call == 1 {
			return &chatHistoryResponse{ChatEvents: []chatEvent{chatAssistantEvent(10, "old", "completed")}}, nil
		}
		return &chatHistoryResponse{ChatEvents: []chatEvent{
			chatAssistantEvent(10, "old", "completed"), chatUserEvent(11, "hello muse"),
		}}, nil
	}}
	view := env.start(t, &fakeChatGateway{sessions: []*fakeChatSession{sess}}, ChatStartRequest{})
	waitChatStatus(t, env.svc, view.ChatID, ChatStatusWaiting)
	if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "deny"); err == nil || approvalAdmission(t, err).Code != "muse_approval_access_required" {
		t.Fatalf("access required: %v", err)
	}
	sess.mu.Lock()
	calls := len(sess.serviceCalls)
	sess.mu.Unlock()
	if calls != 0 {
		t.Fatalf("upstream approvals were called with the switch off: %d", calls)
	}
}

func TestChatApprovalConfirmer(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldTimeout, oldConfirm, oldConfirmEvery := chatApprovalPollInterval, chatApprovalPollTimeout, chatApprovalConfirmWindow, chatApprovalConfirmEvery
	chatApprovalPollInterval, chatApprovalPollTimeout = 20*time.Millisecond, 500*time.Millisecond
	chatApprovalConfirmWindow, chatApprovalConfirmEvery = 2*time.Second, 50*time.Millisecond
	t.Cleanup(func() {
		waitApprovalWorkers(t, env.svc)
		chatApprovalPollInterval, chatApprovalPollTimeout = oldEvery, oldTimeout
		chatApprovalConfirmWindow, chatApprovalConfirmEvery = oldConfirm, oldConfirmEvery
	})
	var resolved atomic.Bool
	var continued atomic.Bool
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.historyFn = func(call, _ int, _ int64) (*chatHistoryResponse, error) {
		if call == 1 {
			return &chatHistoryResponse{ChatEvents: []chatEvent{chatAssistantEvent(10, "old", "completed")}}, nil
		}
		events := []chatEvent{chatAssistantEvent(10, "old", "completed"), chatUserEvent(11, "hello muse"),
			{EventName: "tool.progress", Seq: 12, Payload: chatPayload{ToolCallID: "tool-1", Status: "running"}}}
		if continued.Load() {
			events = append(events, chatEvent{EventName: "tool.progress", Seq: 13,
				Payload: chatPayload{ToolCallID: "tool-2", Status: "completed"}})
		}
		return &chatHistoryResponse{ChatEvents: events}, nil
	}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			rec := approvalRecord("ap_1")
			rec["requested_at_ms"] = float64(testApprovalNow().UnixMilli())
			if resolved.Load() {
				rec["status"] = "approved"
				return &appResponse{Status: 200, Body: approvalsBody(rec), EndBody: true}, nil
			}
			return &appResponse{Status: 200, Body: approvalsBody(rec), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	view := env.start(t, &fakeChatGateway{sessions: []*fakeChatSession{sess}}, ChatStartRequest{})
	waitChatStatus(t, env.svc, view.ChatID, ChatStatusWaiting)
	waitApprovalView(t, env.svc, view.ChatID, "ap_1")
	if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "deny"); err != nil {
		t.Fatalf("decide: %v", err)
	}
	resolved.Store(true)
	continued.Store(true)
	t.Cleanup(func() {
		_, _ = env.svc.CancelChat(context.Background(), view.ChatID, "admin")
		waitChatDone(t, env.svc, view.ChatID)
	})
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		v, err := env.svc.GetChat(view.ChatID)
		if err == nil {
			for _, a := range v.Approvals {
				if a.ApprovalID == "ap_1" && a.State == chatApprovalStateConfirmed {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	v, _ := env.svc.GetChat(view.ChatID)
	t.Fatalf("approval was not confirmed: %+v", v)
}

func TestChatApprovalViewFreezesOnTerminal(t *testing.T) {
	env := newChatTestEnv(t)
	now := env.svc.now().Unix()
	job := &ChatJob{
		ID: "mc_frozen", AccountID: env.account.ID, PeerID: "alice",
		SessionID: "", resolvedSID: "sid_main", Status: ChatStatusTimeout,
		CreatedAt: now, Updated: now,
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_1", Status: "pending", State: "pending",
			Association: "round", Actionable: true, AllowOnce: true, Deny: true,
		}},
	}
	env.svc.chatMu.Lock()
	env.svc.chatJobs[job.ID] = job
	env.svc.chatMu.Unlock()

	v, err := env.svc.GetChat(job.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(v.Approvals) != 1 || !v.Approvals[0].Frozen || v.Approvals[0].Actionable {
		t.Fatalf("terminal snapshot did not freeze: %+v", v.Approvals)
	}
	thread, err := env.svc.ChatThread("alice", "")
	if err != nil {
		t.Fatalf("thread: %v", err)
	}
	found := false
	for _, j := range thread.Jobs {
		if j.ChatID != job.ID {
			continue
		}
		found = true
		if len(j.Approvals) != 1 || !j.Approvals[0].Frozen || j.Approvals[0].Actionable {
			t.Fatalf("terminal thread did not freeze: %+v", j.Approvals)
		}
	}
	if !found {
		t.Fatalf("terminal job missing from thread: %+v", thread.Jobs)
	}
}

// --- Codex review fixes (2026-11-28) ---------------------------------------

func installApprovalJob(env *chatTestEnv, job *ChatJob) {
	env.svc.chatMu.Lock()
	env.svc.chatJobs[job.ID] = job
	env.svc.chatMu.Unlock()
}

func testApprovalJobFor(env *chatTestEnv, id, status string, sess chatSession) *ChatJob {
	job := testApprovalJob()
	job.ID = id
	job.AccountID = env.account.ID
	job.PeerID = "alice"
	job.Status = status
	job.session = sess
	return job
}

func fakePostCalls(sess *fakeChatSession) int {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	n := 0
	for _, c := range sess.serviceCalls {
		if c.verb == http.MethodPost {
			n++
		}
	}
	return n
}

func fakeServiceCallCount(sess *fakeChatSession) int {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return len(sess.serviceCalls)
}

func waitFakeApprovalPost(t *testing.T, sess *fakeChatSession) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fakePostCalls(sess) > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("decision never reached the upstream POST")
}

func TestChatApprovalDecisionRequiresWaitingStatus(t *testing.T) {
	for _, status := range []string{ChatStatusPreparing, ChatStatusSending, ChatStatusConfirming} {
		t.Run(status, func(t *testing.T) {
			env := newChatTestEnv(t)
			env.enableApprovalAccess(t)
			sess := &fakeChatSession{resolvedSID: "sid_main"}
			job := testApprovalJobFor(env, "mc_not_waiting", status, sess)
			installApprovalJob(env, job)

			_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_1", "deny")
			ce := approvalAdmission(t, err)
			if ce.Status != 409 || ce.Code != "chat_not_waiting" {
				t.Fatalf("status=%s admission: %+v", status, ce)
			}
			if n := fakeServiceCallCount(sess); n != 0 {
				t.Fatalf("non-waiting job reached upstream %d time(s)", n)
			}
		})
	}
}

func TestChatApprovalDecisionPinsSessionAcrossFetch(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	original := &fakeChatSession{resolvedSID: "sid_main"}
	original.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			once.Do(func() { close(started) })
			<-release
			return &appResponse{Status: 200, Body: approvalsBody(approvalRecord("ap_1")), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	// A reconnect keeps the resolved sid but replaces the transport session.
	replacement := &fakeChatSession{resolvedSID: "sid_main"}
	job := testApprovalJobFor(env, "mc_pinned", ChatStatusWaiting, original)
	installApprovalJob(env, job)

	done := make(chan error, 1)
	go func() {
		_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_1", "deny")
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("decision list fetch never started")
	}
	// Simulate a reconnect: the job now points at a different transport
	// session while the list fetch is still in flight.
	job.mu.Lock()
	job.session = replacement
	job.mu.Unlock()
	close(release)

	if err := <-done; !errors.Is(err, ErrChatNotActive) {
		t.Fatalf("session swap was not rejected: %v", err)
	}
	if n := fakePostCalls(original); n != 0 {
		t.Fatalf("pinned old session received %d POST(s)", n)
	}
	if n := fakeServiceCallCount(replacement); n != 0 {
		t.Fatalf("replacement session was used %d time(s)", n)
	}
}

func TestChatApprovalDecisionRejectsLeavingWaitingDuringFetch(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			once.Do(func() { close(started) })
			<-release
			return &appResponse{Status: 200, Body: approvalsBody(approvalRecord("ap_1")), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	job := testApprovalJobFor(env, "mc_leaving", ChatStatusWaiting, sess)
	installApprovalJob(env, job)

	done := make(chan error, 1)
	go func() {
		_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_1", "deny")
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("decision list fetch never started")
	}
	job.mu.Lock()
	job.Status = ChatStatusConfirming
	job.mu.Unlock()
	close(release)

	err := <-done
	ce := approvalAdmission(t, err)
	if ce.Status != 409 || ce.Code != "chat_not_waiting" {
		t.Fatalf("leaving waiting was not rejected: %+v", ce)
	}
	if n := fakePostCalls(sess); n != 0 {
		t.Fatalf("upstream decide was called %d time(s)", n)
	}
}

func TestChatApprovalDecisionRejectsRevocationDuringFetch(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			once.Do(func() { close(started) })
			<-release
			return &appResponse{Status: 200, Body: approvalsBody(approvalRecord("ap_1")), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	job := testApprovalJobFor(env, "mc_revoked_fetch", ChatStatusWaiting, sess)
	installApprovalJob(env, job)

	done := make(chan error, 1)
	go func() {
		_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_1", "deny")
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("decision list fetch never started")
	}
	// The decision is still fetching, so revocation must not wait on it.
	if _, err := env.svc.SetApprovalAccess(env.account.ID, false, "test", "admin"); err != nil {
		t.Fatalf("revoke while fetching: %v", err)
	}
	close(release)

	err := <-done
	ce := approvalAdmission(t, err)
	if ce.Status != 403 || ce.Code != "muse_approval_access_required" {
		t.Fatalf("revocation during fetch was not rechecked: %+v", ce)
	}
	if n := fakePostCalls(sess); n != 0 {
		t.Fatalf("upstream decide was called after revocation: %d", n)
	}
}

func TestChatApprovalRevocationWaitsForInFlightDecision(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	view, sess, release, _ := startApprovalRig(t, env, 200, true)

	decided := make(chan error, 1)
	go func() {
		_, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "deny")
		decided <- err
	}()
	waitFakeApprovalPost(t, sess)

	revoked := make(chan error, 1)
	go func() {
		_, err := env.svc.SetApprovalAccess(env.account.ID, false, "test", "admin")
		revoked <- err
	}()
	select {
	case err := <-revoked:
		t.Fatalf("revocation completed while the decision dispatch was in flight: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	release()
	if err := <-decided; err != nil {
		t.Fatalf("decision: %v", err)
	}
	if err := <-revoked; err != nil {
		t.Fatalf("revocation after dispatch: %v", err)
	}
	acct, err := env.svc.Get(env.account.ID)
	if err != nil {
		t.Fatalf("get account: %v", err)
	}
	if acct.ApprovalEnabled {
		t.Fatal("approval switch is still on after revocation")
	}
	v, err := env.svc.GetChat(view.ChatID)
	if err != nil {
		t.Fatalf("get chat: %v", err)
	}
	if len(v.Approvals) != 0 {
		t.Fatalf("revocation did not clear the card snapshot: %+v", v.Approvals)
	}
	if _, err := env.svc.CancelChat(context.Background(), view.ChatID, "admin"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	waitChatDone(t, env.svc, view.ChatID)
}

func TestChatApprovalPeerRebindWaitsForInFlightDecision(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	view, sess, release, _ := startApprovalRig(t, env, 200, true)

	decided := make(chan error, 1)
	go func() {
		_, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "deny")
		decided <- err
	}()
	waitFakeApprovalPost(t, sess)

	peer := "bob"
	rebound := make(chan error, 1)
	go func() {
		_, err := env.svc.Update(env.account.ID, nil, &peer, nil, nil)
		rebound <- err
	}()
	select {
	case err := <-rebound:
		t.Fatalf("peer rebind completed while the decision dispatch was in flight: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	release()
	if err := <-decided; err != nil {
		t.Fatalf("decision: %v", err)
	}
	if err := <-rebound; err != nil {
		t.Fatalf("peer rebind after dispatch: %v", err)
	}
	acct, err := env.svc.Get(env.account.ID)
	if err != nil {
		t.Fatalf("get account: %v", err)
	}
	if acct.PeerID != "bob" || acct.ApprovalEnabled {
		t.Fatalf("peer rebind did not reset approval access: %+v", acct)
	}
	// The rebind also cancels the old account's in-flight chat.
	waitChatDone(t, env.svc, view.ChatID)
}

type blockingSaveStore struct {
	store.Store
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingSaveStore) SaveMuseAccount(a *store.MuseAccount) error {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.Store.SaveMuseAccount(a)
}

func TestChatApprovalAccessUpdateSerializesWithWholeRowSave(t *testing.T) {
	env := newChatTestEnv(t)
	blocked := &blockingSaveStore{
		Store: env.svc.st, entered: make(chan struct{}), release: make(chan struct{}),
	}
	env.svc.st = blocked

	label := "blocked update"
	updated := make(chan error, 1)
	go func() {
		_, err := env.svc.Update(env.account.ID, &label, nil, nil, nil)
		updated <- err
	}()
	select {
	case <-blocked.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("whole-row save never started")
	}

	granted := make(chan error, 1)
	go func() {
		_, err := env.svc.SetApprovalAccess(env.account.ID, true, "test", "admin")
		granted <- err
	}()
	select {
	case err := <-granted:
		t.Fatalf("SetApprovalAccess completed during a whole-row save: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(blocked.release)
	if err := <-updated; err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := <-granted; err != nil {
		t.Fatalf("SetApprovalAccess: %v", err)
	}
	acct, err := env.svc.Get(env.account.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !acct.ApprovalEnabled {
		t.Fatal("stale whole-row save overwrote approval_enabled")
	}
}

func TestChatApprovalExpiredIsReadOnlyAndRejected(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	now := testApprovalNow()
	rec := approvalRecord("ap_expired")
	rec["request_expires_at_ms"] = float64(now.Add(-time.Second).UnixMilli())
	records, err := parseChatApprovals(approvalsBody(rec))
	if err != nil || len(records) != 1 {
		t.Fatalf("parse: %+v %v", records, err)
	}
	views := buildApprovalViews(records, testApprovalJob(), now)
	if len(views) != 1 {
		t.Fatalf("views: %+v", views)
	}
	if views[0].State != chatApprovalStateExpired || views[0].Actionable {
		t.Fatalf("expired card must be read-only: %+v", views[0])
	}

	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			return &appResponse{Status: 200, Body: approvalsBody(rec), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	job := testApprovalJobFor(env, "mc_expired", ChatStatusWaiting, sess)
	installApprovalJob(env, job)

	_, derr := env.svc.DecideApproval(context.Background(), job.ID, "ap_expired", "deny")
	ce := approvalAdmission(t, derr)
	if ce.Status != 409 || ce.Code != "approval_expired" {
		t.Fatalf("expired decision: %+v", ce)
	}
	if n := fakePostCalls(sess); n != 0 {
		t.Fatalf("expired approval reached upstream %d time(s)", n)
	}
	v, err := env.svc.GetChat(job.ID)
	if err != nil {
		t.Fatalf("get chat: %v", err)
	}
	foundExpired := false
	for _, a := range v.Approvals {
		if a.ApprovalID == "ap_expired" && a.State == chatApprovalStateExpired && !a.Actionable {
			foundExpired = true
		}
	}
	if !foundExpired {
		t.Fatalf("expired card state missing: %+v", v.Approvals)
	}
}

func TestChatApprovalDecisionWriteDeadlineDistinguishesExpiryFromUnknown(t *testing.T) {
	makeEnv := func(t *testing.T, notify func(ctx context.Context, onWrite func()) error) (*chatTestEnv, *ChatJob) {
		t.Helper()
		env := newChatTestEnv(t)
		env.enableApprovalAccess(t)
		// The default test clock is frozen in 2030, but the write deadline is
		// an absolute wall-clock instant. Use the real clock here so both the
		// pre-dispatch checks and the transport deadline agree.
		env.svc.now = time.Now
		rec := approvalRecord("ap_write_deadline")
		// Leave enough time for the list fetch and deciding audit, then let
		// the fake transport wait on the approval deadline instead of a lock.
		rec["request_expires_at_ms"] = float64(time.Now().Add(500 * time.Millisecond).UnixMilli())
		sess := &fakeChatSession{resolvedSID: "sid_main"}
		sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
			if verb == http.MethodGet && path == "/approvals" {
				return &appResponse{Status: 200, Body: approvalsBody(rec), EndBody: true}, nil
			}
			return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
		}
		sess.notifyFn = func(ctx context.Context, _ int, _ string, _ string, _ []byte, onWrite func()) (*appResponse, error) {
			if err := notify(ctx, onWrite); err != nil {
				return nil, err
			}
			return nil, ctx.Err()
		}
		job := testApprovalJobFor(env, "mc_write_deadline", ChatStatusWaiting, sess)
		installApprovalJob(env, job)
		records, err := parseChatApprovals(approvalsBody(rec))
		if err != nil || len(records) != 1 {
			t.Fatalf("parse card: %+v %v", records, err)
		}
		views := buildApprovalViews(records, job, time.Now())
		if len(views) != 1 {
			t.Fatalf("build card: %+v", views)
		}
		job.upsertApprovalView(views[0])
		return env, job
	}

	t.Run("expired while waiting for the write lock", func(t *testing.T) {
		env, job := makeEnv(t, func(ctx context.Context, _ func()) error {
			<-ctx.Done()
			return ctx.Err()
		})
		_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_write_deadline", "deny")
		ce := approvalAdmission(t, err)
		if ce.Status != 409 || ce.Code != "approval_expired" {
			t.Fatalf("decision got %+v, want approval_expired", ce)
		}
		view, err := env.svc.GetChat(job.ID)
		if err != nil {
			t.Fatalf("get chat: %v", err)
		}
		foundExpired := false
		for _, a := range view.Approvals {
			if a.ApprovalID == "ap_write_deadline" && a.State == chatApprovalStateExpired && !a.Actionable {
				foundExpired = true
			}
		}
		if !foundExpired {
			t.Fatalf("expired card state missing: %+v", view.Approvals)
		}
	})

	t.Run("expired after the write started stays unknown", func(t *testing.T) {
		var wrote atomic.Bool
		env, job := makeEnv(t, func(ctx context.Context, onWrite func()) error {
			if onWrite != nil {
				onWrite()
			}
			wrote.Store(true)
			<-ctx.Done()
			return ctx.Err()
		})
		_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_write_deadline", "deny")
		ce := approvalAdmission(t, err)
		if ce.Status != 502 || ce.Code != "muse_approval_unknown" {
			t.Fatalf("decision got %+v, want muse_approval_unknown", ce)
		}
		if !wrote.Load() {
			t.Fatal("write-start callback did not run")
		}
	})
}

// A decision commonly unblocks the job, which replies and ends within
// seconds. The confirmer's first poll is 10s away, so the terminal job must
// not make it return: it still has to publish confirmed when upstream shows
// the approval resolved.
func TestChatApprovalConfirmerConfirmsAfterTerminalJob(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldWindow := chatApprovalConfirmEvery, chatApprovalConfirmWindow
	chatApprovalConfirmEvery, chatApprovalConfirmWindow = 20*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() {
		waitApprovalWorkers(t, env.svc)
		chatApprovalConfirmEvery, chatApprovalConfirmWindow = oldEvery, oldWindow
	})
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			// The decision left the pending list.
			return &appResponse{Status: 200, Body: approvalsBody(), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	job := &ChatJob{
		ID: "mc_conf_terminal_yes", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusReplied, CreatedAt: env.svc.now().Unix(), session: sess,
		Reply: &ChatReply{Seq: 12, Text: "done"},
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_1", Status: "pending", State: chatApprovalStateSubmitted,
			Association: "round",
		}},
	}
	env.svc.startApprovalConfirmer(job, "ap_1", "deny", env.svc.approvalGeneration(env.account.ID), 11)
	waitApprovalWorkers(t, env.svc)

	v := job.approvalByID("ap_1")
	if v == nil || v.State != chatApprovalStateConfirmed {
		t.Fatalf("terminal job did not reach confirmed: %+v", v)
	}
	if !v.StatusChanged || v.AgentContinued != "yes" {
		t.Fatalf("confirmed card lost its evidence: %+v", v)
	}
	if !sess.closed {
		t.Fatal("confirmer did not close the retained session")
	}
}

// The same fast job end must also reach unconfirmed, not stay at submitted,
// when the approval is still pending at the end of the window.
func TestChatApprovalConfirmerUnconfirmsAfterTerminalJob(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldWindow := chatApprovalConfirmEvery, chatApprovalConfirmWindow
	chatApprovalConfirmEvery, chatApprovalConfirmWindow = 20*time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() {
		waitApprovalWorkers(t, env.svc)
		chatApprovalConfirmEvery, chatApprovalConfirmWindow = oldEvery, oldWindow
	})
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			rec := approvalRecord("ap_1")
			return &appResponse{Status: 200, Body: approvalsBody(rec), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	job := &ChatJob{
		ID: "mc_conf_terminal_no", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusReplied, CreatedAt: env.svc.now().Unix(), session: sess,
		Reply: &ChatReply{Seq: 12, Text: "done"},
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_1", Status: "pending", State: chatApprovalStateSubmitted,
			Association: "round",
		}},
	}
	env.svc.startApprovalConfirmer(job, "ap_1", "deny", env.svc.approvalGeneration(env.account.ID), 11)
	waitApprovalWorkers(t, env.svc)

	v := job.approvalByID("ap_1")
	if v == nil || v.State != chatApprovalStateUnconfirmed {
		t.Fatalf("terminal job did not reach unconfirmed: %+v", v)
	}
	if v.StatusChanged {
		t.Fatalf("unconfirmed card claims the status changed: %+v", v)
	}
}

// The terminal-write fix must not weaken the original guard: a card already
// confirmed is never replaced, including by an unconfirmed result.
func TestChatApprovalConfirmerNeverOverwritesConfirmed(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldWindow := chatApprovalConfirmEvery, chatApprovalConfirmWindow
	chatApprovalConfirmEvery, chatApprovalConfirmWindow = 20*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() {
		waitApprovalWorkers(t, env.svc)
		chatApprovalConfirmEvery, chatApprovalConfirmWindow = oldEvery, oldWindow
	})
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			rec := approvalRecord("ap_1")
			return &appResponse{Status: 200, Body: approvalsBody(rec), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	job := &ChatJob{
		ID: "mc_conf_guard", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusTimeout, CreatedAt: env.svc.now().Unix(), session: sess,
		Reply: &ChatReply{Seq: 12, Text: "done"},
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_1", Status: "pending", State: chatApprovalStateConfirmed,
			Association: "round", Decision: "deny", StatusChanged: true,
			AgentContinued: "yes",
		}},
	}
	env.svc.startApprovalConfirmer(job, "ap_1", "deny", env.svc.approvalGeneration(env.account.ID), 11)
	waitApprovalWorkers(t, env.svc)

	v := job.approvalByID("ap_1")
	if v == nil || v.State != chatApprovalStateConfirmed {
		t.Fatalf("confirmer downgraded a confirmed card: %+v", v)
	}
	if !v.StatusChanged || v.AgentContinued != "yes" || v.Decision != "deny" {
		t.Fatalf("confirmed card fields were rewritten: %+v", v)
	}
}

// Worker teardown hands the live session to an outstanding confirmer instead
// of closing it. This is what lets the post-terminal poll above reach
// upstream; the last release closes the connection.
func TestChatApprovalConfirmerRetainsSessionAfterWorkerDetach(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldWindow := chatApprovalConfirmEvery, chatApprovalConfirmWindow
	chatApprovalConfirmEvery, chatApprovalConfirmWindow = 20*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() {
		waitApprovalWorkers(t, env.svc)
		chatApprovalConfirmEvery, chatApprovalConfirmWindow = oldEvery, oldWindow
	})
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return &appResponse{Status: 200, Body: approvalsBody(), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	job := &ChatJob{
		ID: "mc_conf_hold", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusWaiting, CreatedAt: env.svc.now().Unix(), session: sess,
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_1", Status: "pending", State: chatApprovalStateSubmitted,
			Association: "round",
		}},
	}
	env.svc.startApprovalConfirmer(job, "ap_1", "deny", env.svc.approvalGeneration(env.account.ID), 11)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("confirmer never used the retained session")
	}
	// Model the worker's teardown after a quick reply. The hold acquired by
	// startApprovalConfirmer must keep the session alive.
	job.mu.Lock()
	job.Status = ChatStatusReplied
	job.Reply = &ChatReply{Seq: 12, Text: "done"}
	job.mu.Unlock()
	if got, cancel := job.detachSession(); got != nil || cancel != nil {
		t.Fatalf("worker closed session while a confirmer held it: %v", got)
	}
	if job.currentSession() != sess || sess.closed {
		t.Fatal("session was not retained for the confirmation window")
	}
	once.Do(func() { close(release) })
	waitApprovalWorkers(t, env.svc)

	v := job.approvalByID("ap_1")
	if v == nil || v.State != chatApprovalStateConfirmed {
		t.Fatalf("confirmer did not confirm through the retained session: %+v", v)
	}
	if !sess.closed {
		t.Fatal("last confirmer release did not close the retained session")
	}
}

func TestChatApprovalConfirmerBoundsRequestsByDeadline(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldWindow, oldTimeout := chatApprovalConfirmEvery, chatApprovalConfirmWindow, chatApprovalPollTimeout
	chatApprovalConfirmEvery, chatApprovalConfirmWindow, chatApprovalPollTimeout = 20*time.Millisecond, 200*time.Millisecond, 2*time.Second
	t.Cleanup(func() {
		chatApprovalConfirmEvery, chatApprovalConfirmWindow, chatApprovalPollTimeout = oldEvery, oldWindow, oldTimeout
	})
	entered := make(chan time.Duration, 1)
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceCtxFn = func(ctx context.Context, _ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			if dl, ok := ctx.Deadline(); ok {
				select {
				case entered <- time.Until(dl):
				default:
				}
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	job := &ChatJob{
		ID: "mc_conf_deadline", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusWaiting, CreatedAt: env.svc.now().Unix(), session: sess,
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_1", Status: "pending", State: chatApprovalStateSubmitted,
			Association: "round",
		}},
	}
	start := time.Now()
	done := make(chan struct{})
	go func() {
		env.svc.confirmApprovalDecision(job, "ap_1", "deny", 0, env.svc.approvalGeneration(env.account.ID))
		close(done)
	}()
	select {
	case left := <-entered:
		if left > chatApprovalConfirmWindow {
			t.Fatalf("list request deadline %v exceeds the confirmation window %v", left, chatApprovalConfirmWindow)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("confirmer never issued the bounded list request")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("confirmer did not stop at its deadline")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("confirmer exceeded its deadline: %v", elapsed)
	}
	sess.mu.Lock()
	histCalls := sess.historyCalls
	sess.mu.Unlock()
	if histCalls != 0 {
		t.Fatalf("history was read after the deadline: %d", histCalls)
	}
}

func TestChatApprovalRefreshDoesNotPublishAfterRevocation(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			once.Do(func() { close(started) })
			<-release
			return &appResponse{Status: 200, Body: approvalsBody(approvalRecord("ap_1")), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	job := testApprovalJobFor(env, "mc_refresh_revoked", ChatStatusWaiting, sess)
	installApprovalJob(env, job)

	done := make(chan struct{})
	go func() {
		env.svc.refreshApprovalsForJob(context.Background(), job, "", "")
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("refresh list fetch never started")
	}
	if _, err := env.svc.SetApprovalAccess(env.account.ID, false, "test", "admin"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh did not return")
	}
	job.mu.Lock()
	n := len(job.approvals)
	job.mu.Unlock()
	if n != 0 {
		t.Fatalf("refresh republished cards after revocation: %d", n)
	}
}

func TestChatApprovalConfirmerStopsFetchingAfterRevocation(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldWindow := chatApprovalConfirmEvery, chatApprovalConfirmWindow
	chatApprovalConfirmEvery, chatApprovalConfirmWindow = 200*time.Millisecond, time.Second
	t.Cleanup(func() {
		chatApprovalConfirmEvery, chatApprovalConfirmWindow = oldEvery, oldWindow
	})
	var gets atomic.Int32
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			gets.Add(1)
			return &appResponse{Status: 200, Body: approvalsBody(approvalRecord("ap_1")), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	job := &ChatJob{
		ID: "mc_conf_revoked", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusWaiting, CreatedAt: env.svc.now().Unix(), session: sess,
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_1", Status: "pending", State: chatApprovalStateSubmitted,
			Association: "round",
		}},
	}
	installApprovalJob(env, job)
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.svc.confirmApprovalDecision(job, "ap_1", "deny", 0, env.svc.approvalGeneration(env.account.ID))
	}()
	if _, err := env.svc.SetApprovalAccess(env.account.ID, false, "test", "admin"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("confirmer did not stop after revocation")
	}
	if n := gets.Load(); n != 0 {
		t.Fatalf("confirmer fetched approvals after revocation: %d", n)
	}
}

// --- Round-2 Codex review fixes (2026-11-28) --------------------------------

// blockedApprovalFetch returns a fake session whose first approvals GET blocks
// until release is closed, then answers with body. It reports when the fetch
// has started so a test can mutate state while the decision is between its
// admission read and its final dispatch.
func blockedApprovalFetch(body []byte) (*fakeChatSession, chan struct{}, chan struct{}) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			once.Do(func() { close(started) })
			<-release
			return &appResponse{Status: 200, Body: body, EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	return sess, started, release
}

func waitDecisionStarted(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("decision list fetch never started")
	}
}

// NEW HIGH 1: another user message during the list fetch marks the round
// ambiguous; the final dispatch check must recompute association from the live
// job and refuse to POST.
func TestChatApprovalDecisionRejectsRoundAmbiguityDuringFetch(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	sess, started, release := blockedApprovalFetch(approvalsBody(approvalRecord("ap_1")))
	job := testApprovalJobFor(env, "mc_round_amb", ChatStatusWaiting, sess)
	installApprovalJob(env, job)

	done := make(chan error, 1)
	go func() {
		_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_1", "deny")
		done <- err
	}()
	waitDecisionStarted(t, started)
	// A history poll records a second user message in this turn while the
	// decision is still fetching its list.
	job.noteRoundEvents([]chatEvent{{EventName: "message.user", Seq: job.UserSeqValue() + 1, MessageID: "user-12"}})
	close(release)

	err := <-done
	ce := approvalAdmission(t, err)
	if ce.Status != 403 || ce.Code != "approval_unassociated" {
		t.Fatalf("ambiguous round was not rejected: %+v", ce)
	}
	if n := fakePostCalls(sess); n != 0 {
		t.Fatalf("ambiguous round reached upstream %d time(s)", n)
	}
}

// NEW HIGH 3: revoke-and-regrant during the fetch must not validate the stale
// admission even though the final switch value is true again.
func TestChatApprovalDecisionRejectsRegrantDuringFetch(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	sess, started, release := blockedApprovalFetch(approvalsBody(approvalRecord("ap_1")))
	job := testApprovalJobFor(env, "mc_regrant", ChatStatusWaiting, sess)
	installApprovalJob(env, job)

	done := make(chan error, 1)
	go func() {
		_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_1", "deny")
		done <- err
	}()
	waitDecisionStarted(t, started)
	if _, err := env.svc.SetApprovalAccess(env.account.ID, false, "test", "admin"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := env.svc.SetApprovalAccess(env.account.ID, true, "test", "admin"); err != nil {
		t.Fatalf("regrant: %v", err)
	}
	close(release)

	err := <-done
	ce := approvalAdmission(t, err)
	if ce.Status != 409 || ce.Code != "approval_access_changed" {
		t.Fatalf("regranted account validated stale admission: %+v", ce)
	}
	if n := fakePostCalls(sess); n != 0 {
		t.Fatalf("stale admission reached upstream %d time(s)", n)
	}
}

// NEW HIGH 2 / PARTIAL HIGH 2: deleting the peer while a decision is between
// its admission read and dispatch invalidates the account before the delete
// returns; the decision must not POST afterwards.
func TestChatApprovalDecisionRejectsPeerDeletionDuringFetch(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	sess, started, release := blockedApprovalFetch(approvalsBody(approvalRecord("ap_1")))
	job := testApprovalJobFor(env, "mc_peer_deleted", ChatStatusWaiting, sess)
	installApprovalJob(env, job)

	done := make(chan error, 1)
	go func() {
		_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_1", "deny")
		done <- err
	}()
	waitDecisionStarted(t, started)
	_, derr := env.svc.CoordinatePeerDeletion("alice", func() (int64, error) {
		return env.st.DeletePeerWithResourcePolicy("alice", env.svc.now().Unix(), false)
	})
	if derr != nil {
		t.Fatalf("coordinated delete: %v", derr)
	}
	if got, _ := env.st.GetMuseAccountByPeer("alice"); got != nil {
		t.Fatalf("muse account survived peer deletion: %+v", got)
	}
	if !job.cancelRequested() {
		t.Fatal("deleted peer's in-flight job was not invalidated synchronously")
	}
	close(release)

	err := <-done
	ce := approvalAdmission(t, err)
	if ce.Status != 403 || ce.Code != "muse_approval_access_required" {
		t.Fatalf("deleted peer decision was not rejected: %+v", ce)
	}
	if n := fakePostCalls(sess); n != 0 {
		t.Fatalf("deleted peer decision reached upstream %d time(s)", n)
	}
	job.mu.Lock()
	approvals := len(job.approvals)
	job.mu.Unlock()
	if approvals != 0 {
		t.Fatalf("deleted peer's snapshot was not cleared: %d", approvals)
	}
}

// NEW HIGH 2: retention pruning must still prune, but only after invalidating
// an admitted decision for the affected account.
func TestChatApprovalPrunePeersInvalidatesAdmittedDecision(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	if err := env.st.TouchPeer("alice", 100); err != nil {
		t.Fatal(err)
	}
	if err := env.st.TouchPeer("bob", 900); err != nil {
		t.Fatal(err)
	}
	sess, started, release := blockedApprovalFetch(approvalsBody(approvalRecord("ap_1")))
	job := testApprovalJobFor(env, "mc_pruned", ChatStatusWaiting, sess)
	installApprovalJob(env, job)

	done := make(chan error, 1)
	go func() {
		_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_1", "deny")
		done <- err
	}()
	waitDecisionStarted(t, started)
	n, err := env.svc.PrunePeers(500)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if n != 1 {
		t.Fatalf("retention prune was skipped or over-broad: deleted=%d", n)
	}
	if got, _ := env.st.GetMuseAccountByPeer("alice"); got != nil {
		t.Fatalf("stale account survived pruning: %+v", got)
	}
	close(release)

	derr := <-done
	ce := approvalAdmission(t, derr)
	if ce.Status != 403 || ce.Code != "muse_approval_access_required" {
		t.Fatalf("pruned peer decision was not rejected: %+v", ce)
	}
	if n := fakePostCalls(sess); n != 0 {
		t.Fatalf("pruned peer decision reached upstream %d time(s)", n)
	}
}

// NEW MEDIUM 1: the expired-card projection must not restore a card after a
// revocation and must not add one after the job ended.
func TestChatApprovalExpiredDoesNotRepublishAfterRevokeOrTerminal(t *testing.T) {
	now := testApprovalNow()
	expiredRec := approvalRecord("ap_expired")
	expiredRec["request_expires_at_ms"] = float64(now.Add(-time.Second).UnixMilli())

	t.Run("revoked during fetch", func(t *testing.T) {
		env := newChatTestEnv(t)
		env.enableApprovalAccess(t)
		sess, started, release := blockedApprovalFetch(approvalsBody(expiredRec))
		job := testApprovalJobFor(env, "mc_exp_revoked", ChatStatusWaiting, sess)
		installApprovalJob(env, job)
		done := make(chan error, 1)
		go func() {
			_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_expired", "deny")
			done <- err
		}()
		waitDecisionStarted(t, started)
		if _, err := env.svc.SetApprovalAccess(env.account.ID, false, "test", "admin"); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		close(release)
		ce := approvalAdmission(t, <-done)
		if ce.Status != 403 || ce.Code != "muse_approval_access_required" {
			t.Fatalf("expired decision after revoke: %+v", ce)
		}
		job.mu.Lock()
		n := len(job.approvals)
		job.mu.Unlock()
		if n != 0 {
			t.Fatalf("expired path republished %d card(s) after revocation", n)
		}
	})

	t.Run("job ended during fetch", func(t *testing.T) {
		env := newChatTestEnv(t)
		env.enableApprovalAccess(t)
		sess, started, release := blockedApprovalFetch(approvalsBody(expiredRec))
		job := testApprovalJobFor(env, "mc_exp_terminal", ChatStatusWaiting, sess)
		installApprovalJob(env, job)
		done := make(chan error, 1)
		go func() {
			_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_expired", "deny")
			done <- err
		}()
		waitDecisionStarted(t, started)
		job.mu.Lock()
		job.Status = ChatStatusTimeout
		job.mu.Unlock()
		close(release)
		if err := <-done; !errors.Is(err, ErrChatNotActive) {
			t.Fatalf("expired decision after terminal job: %v", err)
		}
		job.mu.Lock()
		n := len(job.approvals)
		job.mu.Unlock()
		if n != 0 {
			t.Fatalf("expired path added %d card(s) after the job ended", n)
		}
	})
}

// NEW MEDIUM 2: the continuation baseline is captured synchronously at
// dispatch. A history poll that records the first post-decision event before
// the confirmer goroutine starts must not move that baseline.
func TestChatApprovalConfirmerCapturesBaselineSynchronously(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldWindow := chatApprovalConfirmEvery, chatApprovalConfirmWindow
	chatApprovalConfirmEvery, chatApprovalConfirmWindow = 20*time.Millisecond, time.Second
	t.Cleanup(func() {
		chatApprovalConfirmEvery, chatApprovalConfirmWindow = oldEvery, oldWindow
		approvalConfirmerStartHook = nil
	})
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			// The decision has left the pending list.
			return &appResponse{Status: 200, Body: approvalsBody(), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	sess.historyFn = func(_, _ int, _ int64) (*chatHistoryResponse, error) {
		return &chatHistoryResponse{ChatEvents: []chatEvent{
			{EventName: "tool.progress", Seq: 15, ToolCallID: "tool-15"},
		}}, nil
	}
	job := &ChatJob{
		ID: "mc_baseline", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusWaiting, session: sess, CreatedAt: env.svc.now().Unix(),
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_1", Status: "pending", State: chatApprovalStateSubmitted,
			Association: "round",
		}},
	}
	// Simulate a history poll winning the race between the synchronous capture
	// and the goroutine: LastSeq moves to 20 after the capture.
	approvalConfirmerStartHook = func(j *ChatJob, base int64) {
		if base != 0 {
			t.Errorf("unexpected captured baseline %d", base)
		}
		j.bumpLastSeq(20)
	}
	env.svc.startApprovalConfirmer(job, "ap_1", "deny", env.svc.approvalGeneration(env.account.ID), 0)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if v := job.approvalByID("ap_1"); v != nil && v.State == chatApprovalStateConfirmed {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	v := job.approvalByID("ap_1")
	t.Fatalf("confirmer lost the first continuation event: %+v", v)
}

// NEW MEDIUM 3: only local decision history survives a vanished pending card,
// and the merged snapshot never exceeds the 100-card cap.
func TestChatApprovalMergedSnapshotDropsExpiredAndRespectsLimit(t *testing.T) {
	job := &ChatJob{Status: ChatStatusWaiting}
	previous := make([]ChatApprovalView, 0, 60)
	for i := 0; i < 30; i++ {
		previous = append(previous, ChatApprovalView{ApprovalID: "exp_" + string(rune('a'+i)), State: chatApprovalStateExpired})
	}
	for i := 0; i < 30; i++ {
		previous = append(previous, ChatApprovalView{ApprovalID: "sub_" + string(rune('a'+i)), State: chatApprovalStateSubmitted})
	}
	job.approvals = previous
	if !job.setApprovalsIfWaiting([]ChatApprovalView{{ApprovalID: "ap_new", State: chatApprovalStatePending}}) {
		t.Fatal("waiting job rejected publication")
	}
	job.mu.Lock()
	if len(job.approvals) != 31 {
		t.Fatalf("merge should keep the pending card plus 30 local states: %d", len(job.approvals))
	}
	for _, v := range job.approvals {
		if v.State == chatApprovalStateExpired {
			t.Fatalf("vanished expired card survived the merge: %+v", v)
		}
	}
	job.mu.Unlock()

	incoming := make([]ChatApprovalView, 0, 100)
	for i := 0; i < 100; i++ {
		incoming = append(incoming, ChatApprovalView{ApprovalID: fmt.Sprintf("new_%03d", i), State: chatApprovalStatePending})
	}
	if !job.setApprovalsIfWaiting(incoming) {
		t.Fatal("waiting job rejected full publication")
	}
	job.mu.Lock()
	n := len(job.approvals)
	job.mu.Unlock()
	if n != chatApprovalMaxItems {
		t.Fatalf("merged snapshot exceeded the cap: %d", n)
	}

	// A terminal/canceled job never absorbs a publication.
	job.mu.Lock()
	job.Status = ChatStatusTimeout
	job.mu.Unlock()
	if job.setApprovalsIfWaiting([]ChatApprovalView{{ApprovalID: "late", State: chatApprovalStatePending}}) {
		t.Fatal("terminal job accepted a late publication")
	}
}

// PARTIAL MEDIUM 2: a cached pending snapshot is projected as expired when
// served, without waiting for the next poll.
func TestChatApprovalCachedViewAppliesExpiry(t *testing.T) {
	now := testApprovalNow()
	job := &ChatJob{
		Status: ChatStatusWaiting,
		nowFn:  func() time.Time { return now },
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_1", Status: "pending", State: chatApprovalStatePending,
			Actionable: true, AllowOnce: true, Deny: true,
			RequestExpiresAtMS: now.Add(-time.Second).UnixMilli(),
		}},
	}
	v := job.view(false)
	if len(v.Approvals) != 1 {
		t.Fatalf("cached views: %+v", v.Approvals)
	}
	if v.Approvals[0].State != chatApprovalStateExpired || v.Approvals[0].Actionable {
		t.Fatalf("cached expired card stayed actionable: %+v", v.Approvals[0])
	}
}

// PARTIAL HIGH 3: cancellation cannot commit between the final job check and
// the start of the wire write. The fake holds job.mu until it has written the
// frame, so CancelChat must block until then.
func TestChatApprovalDecisionSerializesFinalCheckWithWriteStart(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	entered := make(chan struct{})
	allowWrite := make(chan struct{})
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			return &appResponse{Status: 200, Body: approvalsBody(approvalRecord("ap_1")), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	sess.notifyFn = func(_ context.Context, _ int, verb, path string, _ []byte, onWrite func()) (*appResponse, error) {
		if verb != http.MethodPost {
			return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
		}
		close(entered)
		<-allowWrite
		if onWrite != nil {
			onWrite()
		}
		sess.mu.Lock()
		sess.serviceCalls = append(sess.serviceCalls, probeCall{verb: verb, path: path})
		sess.mu.Unlock()
		return &appResponse{Status: 200, Body: []byte(`{"ok":true}`), EndBody: true}, nil
	}
	job := testApprovalJobFor(env, "mc_dispatch_lock", ChatStatusWaiting, sess)
	installApprovalJob(env, job)

	decided := make(chan error, 1)
	go func() {
		_, err := env.svc.DecideApproval(context.Background(), job.ID, "ap_1", "deny")
		decided <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("decision never reached the wire-write hook")
	}
	canceled := make(chan error, 1)
	go func() {
		_, err := env.svc.CancelChat(context.Background(), job.ID, "admin")
		canceled <- err
	}()
	select {
	case err := <-canceled:
		t.Fatalf("cancellation committed before the POST started: %v", err)
	case <-time.After(120 * time.Millisecond):
	}
	close(allowWrite)
	if err := <-decided; err != nil {
		t.Fatalf("decision: %v", err)
	}
	if err := <-canceled; err != nil {
		t.Fatalf("cancel after wire start: %v", err)
	}
	if n := fakePostCalls(sess); n != 1 {
		t.Fatalf("expected exactly one upstream POST, got %d", n)
	}
}

// PARTIAL MEDIUM 4: the confirmation history read is bounded by the same
// absolute deadline as the list read, even if the poll timeout is longer.
func TestChatApprovalConfirmerHistoryUsesAbsoluteDeadline(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldWindow, oldTimeout := chatApprovalConfirmEvery, chatApprovalConfirmWindow, chatApprovalPollTimeout
	chatApprovalConfirmEvery, chatApprovalConfirmWindow, chatApprovalPollTimeout = 20*time.Millisecond, 300*time.Millisecond, 10*time.Second
	t.Cleanup(func() {
		chatApprovalConfirmEvery, chatApprovalConfirmWindow, chatApprovalPollTimeout = oldEvery, oldWindow, oldTimeout
	})
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			return &appResponse{Status: 200, Body: approvalsBody(approvalRecord("ap_1")), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	historyDeadline := make(chan time.Time, 1)
	sess.historyCtxFn = func(ctx context.Context, _ int, _ int, _ int64) (*chatHistoryResponse, error) {
		if dl, ok := ctx.Deadline(); ok {
			select {
			case historyDeadline <- dl:
			default:
			}
		}
		return &chatHistoryResponse{}, nil
	}
	job := &ChatJob{
		ID: "mc_hist_deadline", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusWaiting, session: sess, CreatedAt: env.svc.now().Unix(),
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_1", Status: "pending", State: chatApprovalStateSubmitted,
			Association: "round",
		}},
	}
	start := time.Now()
	done := make(chan struct{})
	go func() {
		env.svc.confirmApprovalDecision(job, "ap_1", "deny", 0, env.svc.approvalGeneration(env.account.ID))
		close(done)
	}()
	var dl time.Time
	select {
	case dl = <-historyDeadline:
	case <-time.After(2 * time.Second):
		t.Fatal("confirmer never issued the history read")
	}
	if max := start.Add(chatApprovalConfirmWindow); dl.After(max.Add(50 * time.Millisecond)) {
		t.Fatalf("history deadline %v is later than the confirmation window end %v", dl, max)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("confirmer did not stop")
	}
}

// NEW HIGH 3 (publication): a list read admitted under the old grant must not
// publish after a revoke+regrant, even though the switch is enabled again.
func TestChatApprovalReadDoesNotPublishStaleGrantAfterRegrant(t *testing.T) {
	startRead := func(t *testing.T, env *chatTestEnv, run func(job *ChatJob) error) (*ChatJob, chan struct{}, chan struct{}) {
		t.Helper()
		sess, started, release := blockedApprovalFetch(approvalsBody(approvalRecord("ap_1")))
		job := testApprovalJobFor(env, "mc_stale_pub", ChatStatusWaiting, sess)
		installApprovalJob(env, job)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = run(job)
		}()
		waitDecisionStarted(t, started)
		return job, release, done
	}
	runRefresh := func(env *chatTestEnv) func(job *ChatJob) error {
		return func(job *ChatJob) error {
			env.svc.refreshApprovalsForJob(context.Background(), job, "", "")
			return nil
		}
	}
	runPoll := func(env *chatTestEnv) func(job *ChatJob) error {
		return func(job *ChatJob) error {
			sess := job.currentSession()
			env.svc.pollApprovals(context.Background(), sess, job, &chatApprovalPoller{})
			return nil
		}
	}
	for _, tc := range []struct {
		name string
		run  func(*chatTestEnv) func(job *ChatJob) error
	}{
		{"refresh", runRefresh},
		{"poll", runPoll},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newChatTestEnv(t)
			env.enableApprovalAccess(t)
			job, release, done := startRead(t, env, tc.run(env))
			if _, err := env.svc.SetApprovalAccess(env.account.ID, false, "test", "admin"); err != nil {
				t.Fatalf("revoke: %v", err)
			}
			if _, err := env.svc.SetApprovalAccess(env.account.ID, true, "test", "admin"); err != nil {
				t.Fatalf("regrant: %v", err)
			}
			close(release)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("stale read did not return")
			}
			job.mu.Lock()
			n := len(job.approvals)
			job.mu.Unlock()
			if n != 0 {
				t.Fatalf("stale read republished %d card(s) after revoke+regrant", n)
			}
		})
	}
}

// P0: a timeout with a last-observed pending, actionable, unexpired card writes
// exactly one approval_orphaned row, and the row is explicit that the current
// upstream state is unknown.
func TestTimeoutEmitsOrphanWarningOnce(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	// The worker reads the service clock from another goroutine. Use an atomic
	// clock here instead of writing the plain testEnv.clock while it runs; the
	// Codex review correctly flagged the previous version as a data race even
	// though -race did not always schedule it.
	var testClock atomic.Int64
	testClock.Store(env.clock)
	env.svc.now = func() time.Time { return time.Unix(testClock.Load(), 0) }
	view, _, _, _ := startApprovalRig(t, env, 200, false)
	waitApprovalView(t, env.svc, view.ChatID, "ap_1")

	testClock.Add(40) // past the 30s test budget
	got := waitChatStatus(t, env.svc, view.ChatID, ChatStatusTimeout)
	if got.ApprovalsObservedAtMS == 0 {
		t.Fatalf("timeout snapshot lost the successful observation time: %+v", got)
	}
	if len(got.Approvals) != 1 || got.Approvals[0].FirstActionableAtMS == 0 {
		t.Fatalf("timeout snapshot lost first-actionable metadata: %+v", got.Approvals)
	}

	rows := waitChatAudit(t, env.st, "muse.chat.approval_orphaned", 1)
	if len(rows) != 1 {
		t.Fatalf("approval_orphaned rows=%d, want exactly 1", len(rows))
	}
	detail := rows[0].Detail
	for _, want := range []string{
		"terminal=timeout", "observed=present", "candidates=1", "ids=ap_1",
		"warning=last_observed_pending_upstream_unknown", "no_resend=1",
	} {
		if !strings.Contains(detail, want) {
			t.Fatalf("orphan audit missing %q: %q", want, detail)
		}
	}
	if strings.Contains(detail, "still_pending") {
		t.Fatalf("orphan audit claims the upstream is still pending: %q", detail)
	}
	deadline := time.Now().Add(2 * time.Second)
	for env.svc.approvalOrphanWarnings.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if env.svc.approvalOrphanWarnings.Load() != 1 {
		t.Fatalf("orphan warning metric=%d, want 1", env.svc.approvalOrphanWarnings.Load())
	}

	// A late terminal writer (or a test re-entry) must not duplicate the row.
	time.Sleep(4 * chatApprovalPollInterval)
	rows, err := env.st.ListAudit("", "muse.chat.approval_orphaned", 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("duplicate orphan warning: rows=%d err=%v", len(rows), err)
	}
}

// P0: the warning is an intervention signal only. Unbound, expired and
// locally-submitted cards are counted for diagnosis but never warned about.
func TestOrphanWarningSkipsUnboundExpiredAndSubmitted(t *testing.T) {
	env := newChatTestEnv(t)
	now := env.svc.now()
	future := now.Add(time.Hour).UnixMilli()
	past := now.Add(-time.Minute).UnixMilli()
	job := &ChatJob{
		ID: "mc_orphan_skip", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusTimeout, approvalsObservedAtMS: now.UnixMilli(),
		approvals: []ChatApprovalView{
			{ApprovalID: "ap_ok", Status: "pending", State: chatApprovalStatePending,
				Association: "round", Actionable: true, RequestExpiresAtMS: future,
				LastObservedAtMS: now.UnixMilli(), FirstActionableAtMS: now.UnixMilli()},
			{ApprovalID: "ap_unbound", Status: "pending", State: chatApprovalStatePending,
				Association: "unassociated", Actionable: false, RequestExpiresAtMS: future},
			{ApprovalID: "ap_expired", Status: "pending", State: chatApprovalStatePending,
				Association: "round", Actionable: true, RequestExpiresAtMS: past},
			{ApprovalID: "ap_submitted", Status: "pending", State: chatApprovalStateSubmitted,
				Association: "round", Actionable: false, RequestExpiresAtMS: future},
		},
	}
	env.svc.maybeAuditApprovalOrphan(job, ChatStatusTimeout)
	rows, err := env.st.ListAudit("", "muse.chat.approval_orphaned", 0, 10)
	if err != nil {
		t.Fatalf("list orphan audit: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("orphan warning rows=%d, want 1", len(rows))
	}
	detail := rows[0].Detail
	if !strings.Contains(detail, "candidates=1") || !strings.Contains(detail, "ids=ap_ok") {
		t.Fatalf("only the associated unexpired card should be a candidate: %q", detail)
	}
	for _, skipped := range []string{"ap_unbound", "ap_expired", "ap_submitted"} {
		if strings.Contains(detail, skipped) {
			t.Fatalf("skipped approval %s entered the warning: %q", skipped, detail)
		}
	}
	if !strings.Contains(detail, "expired=1") || !strings.Contains(detail, "unbound=1") || !strings.Contains(detail, "submitted=1") {
		t.Fatalf("classification counts missing: %q", detail)
	}

	// Calling the terminal warning path again stays a no-op.
	env.svc.maybeAuditApprovalOrphan(job, ChatStatusTimeout)
	rows, _ = env.st.ListAudit("", "muse.chat.approval_orphaned", 0, 10)
	if len(rows) != 1 {
		t.Fatalf("orphan warning duplicated: %d", len(rows))
	}

	// The extra warning has its own switch; the timeout outcome audit is
	// written by the existing path and is not part of this option.
	env.svc.opts.DisableApprovalOrphanNotify = true
	disabled := &ChatJob{
		ID: "mc_orphan_disabled", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusTimeout, approvalsObservedAtMS: now.UnixMilli(),
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_disabled", Status: "pending", State: chatApprovalStatePending,
			Association: "round", Actionable: true, RequestExpiresAtMS: future,
		}},
	}
	env.svc.maybeAuditApprovalOrphan(disabled, ChatStatusTimeout)
	rows, _ = env.st.ListAudit("", "muse.chat.approval_orphaned", 0, 10)
	if len(rows) != 1 {
		t.Fatalf("disabled orphan warning wrote a row: %d", len(rows))
	}
	// The timeout outcome audit is independent of the notification switch.
	env.svc.auditOutcome(disabled, chatOutcome{Status: ChatStatusTimeout}, now.Unix())
	timeoutRows := waitChatAudit(t, env.st, "muse.chat.timeout", 1)
	if len(timeoutRows) != 1 || !strings.Contains(timeoutRows[0].Detail, "approvals_observed_at_ms=") {
		t.Fatalf("timeout audit not preserved with notifications disabled: %+v", timeoutRows)
	}
	rows, _ = env.st.ListAudit("", "muse.chat.approval_orphaned", 0, 10)
	if len(rows) != 1 {
		t.Fatalf("disabled orphan warning wrote a row after timeout audit: %d", len(rows))
	}
}

func waitApprovalServiceCalls(t *testing.T, sess *fakeChatSession, min int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sess.mu.Lock()
		n := len(sess.serviceCalls)
		sess.mu.Unlock()
		if n >= min {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("approval service calls did not reach %d", min)
}

// P0: a failed list read is not an empty list. It must not wipe a previously
// published card or advance the last-successful-observation timestamp, and
// "never read" must remain distinguishable from "read an empty list".
func TestApprovalPollFailureIsNotEmptyList(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldTimeout := chatApprovalPollInterval, chatApprovalPollTimeout
	chatApprovalPollInterval, chatApprovalPollTimeout = 20*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() {
		waitApprovalWorkers(t, env.svc)
		chatApprovalPollInterval, chatApprovalPollTimeout = oldEvery, oldTimeout
	})

	var phase atomic.Int32 // 0 = success with card, 1 = upstream failure
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.historyFn = func(call, _ int, _ int64) (*chatHistoryResponse, error) {
		if call == 1 {
			return &chatHistoryResponse{ChatEvents: []chatEvent{chatAssistantEvent(10, "old", "completed")}}, nil
		}
		return &chatHistoryResponse{ChatEvents: []chatEvent{
			chatAssistantEvent(10, "old", "completed"), chatUserEvent(11, "hello muse"),
		}}, nil
	}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			if phase.Load() == 1 {
				return &appResponse{Status: 503, Body: []byte(`{"ok":false}`), EndBody: true}, nil
			}
			rec := approvalRecord("ap_1")
			rec["requested_at_ms"] = float64(testApprovalNow().UnixMilli())
			return &appResponse{Status: 200, Body: approvalsBody(rec), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	view := env.start(t, &fakeChatGateway{sessions: []*fakeChatSession{sess}}, ChatStartRequest{})
	waitChatStatus(t, env.svc, view.ChatID, ChatStatusWaiting)
	waitApprovalView(t, env.svc, view.ChatID, "ap_1")
	t.Cleanup(func() {
		_, _ = env.svc.CancelChat(context.Background(), view.ChatID, "admin")
		waitChatDone(t, env.svc, view.ChatID)
	})
	before, err := env.svc.GetChat(view.ChatID)
	if err != nil || before.ApprovalsObservedAtMS == 0 {
		t.Fatalf("initial observation: %+v (%v)", before, err)
	}
	observedAt := before.ApprovalsObservedAtMS

	sess.mu.Lock()
	baseCalls := len(sess.serviceCalls)
	sess.mu.Unlock()
	phase.Store(1)
	waitApprovalServiceCalls(t, sess, baseCalls+3)

	got, err := env.svc.GetChat(view.ChatID)
	if err != nil {
		t.Fatalf("get after failed polls: %v", err)
	}
	if len(got.Approvals) != 1 || got.Approvals[0].ApprovalID != "ap_1" {
		t.Fatalf("failed poll wiped the published card: %+v", got.Approvals)
	}
	if got.ApprovalsObservedAtMS != observedAt {
		t.Fatalf("failed poll advanced the observation time: got=%d want=%d",
			got.ApprovalsObservedAtMS, observedAt)
	}

	// The terminal warning classifier must not treat these two states alike.
	nowMS := env.svc.now().UnixMilli()
	if rep := classifyApprovalOrphans(nil, 0, nowMS); rep.Observed != "never" {
		t.Fatalf("zero observation classified as %q, want never", rep.Observed)
	}
	if rep := classifyApprovalOrphans(nil, nowMS, nowMS); rep.Observed != "empty" {
		t.Fatalf("successful empty read classified as %q, want empty", rep.Observed)
	}
}

// P0: a failed warning audit is logged/counted but never blocks the terminal
// path. The job has already finished before this helper runs, so it must return
// promptly even when the audit store rejects the row.
func TestOrphanWarningFailureCountsWithoutBlocking(t *testing.T) {
	env := newChatTestEnv(t)
	env.svc.st = &failingAuditStore{Store: env.st, action: "muse.chat.approval_orphaned"}
	now := env.svc.now()
	job := &ChatJob{
		ID: "mc_orphan_audit_fail", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusTimeout, approvalsObservedAtMS: now.UnixMilli(),
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_fail", Status: "pending", State: chatApprovalStatePending,
			Association: "round", Actionable: true,
			RequestExpiresAtMS: now.Add(time.Hour).UnixMilli(),
		}},
	}
	done := make(chan struct{})
	go func() {
		env.svc.maybeAuditApprovalOrphan(job, ChatStatusTimeout)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("orphan warning failure blocked the terminal path")
	}
	if env.svc.approvalOrphanFailures.Load() != 1 {
		t.Fatalf("failure metric=%d, want 1", env.svc.approvalOrphanFailures.Load())
	}
	if env.svc.approvalOrphanWarnings.Load() != 0 {
		t.Fatalf("success metric=%d, want 0", env.svc.approvalOrphanWarnings.Load())
	}
}

// --- Codex PR #41 review fixes (2026-11-30) -------------------------------

type blockingAuditStore struct {
	store.Store
	action  string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingAuditStore) AppendAudit(actor, action, detail string, ts int64) error {
	if action == s.action {
		s.once.Do(func() { close(s.entered) })
		<-s.release
	}
	return s.Store.AppendAudit(actor, action, detail, ts)
}

func waitApprovalOrphanAudits(t *testing.T, svc *Service) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		svc.approvalOrphanAudits.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("orphan audit goroutines did not stop")
	}
}

// High 2: an HTTP 200 only counts as a successful empty list when the body
// actually carries a recognizable list array. Failure envelopes, empty
// objects and pending:null must be parse errors, not "nothing is pending".
func TestParseApprovalsRequiresListEvidence(t *testing.T) {
	for _, body := range []string{
		`{"ok":false}`,
		`{"ok":false,"result":{"pending":[]}}`,
		`{}`,
		`{"ok":true,"result":{}}`,
		`{"pending":null}`,
		`{"pending":{}}`,
	} {
		if _, err := parseChatApprovals([]byte(body)); err == nil {
			t.Fatalf("body %s parsed as a successful empty list", body)
		}
	}
	for _, body := range []string{
		`{"pending":[]}`,
		`{"ok":true,"result":{"pending":[]}}`,
		`{"ok":true,"result":{"pending_approvals":[]}}`,
	} {
		records, err := parseChatApprovals([]byte(body))
		if err != nil {
			t.Fatalf("valid empty list %s rejected: %v", body, err)
		}
		if len(records) != 0 {
			t.Fatalf("valid empty list %s returned %d records", body, len(records))
		}
	}
}

// High 2: a malformed 200 must not delete the previously published card or
// advance the observation timestamp. If it did, the next timeout would have
// zero candidates and print no orphan warning.
func TestInvalidApproval200KeepsSnapshotAndObservation(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldTimeout := chatApprovalPollInterval, chatApprovalPollTimeout
	chatApprovalPollInterval, chatApprovalPollTimeout = 20*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() {
		waitApprovalWorkers(t, env.svc)
		chatApprovalPollInterval, chatApprovalPollTimeout = oldEvery, oldTimeout
	})

	var failed atomic.Int32
	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.historyFn = func(call, _ int, _ int64) (*chatHistoryResponse, error) {
		if call == 1 {
			return &chatHistoryResponse{ChatEvents: []chatEvent{chatAssistantEvent(10, "old", "completed")}}, nil
		}
		return &chatHistoryResponse{ChatEvents: []chatEvent{
			chatAssistantEvent(10, "old", "completed"), chatUserEvent(11, "hello muse"),
		}}, nil
	}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			n := failed.Load()
			if n > 0 {
				switch n {
				case 1:
					return &appResponse{Status: 200, Body: []byte(`{"ok":false}`), EndBody: true}, nil
				case 2:
					return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
				default:
					return &appResponse{Status: 200, Body: []byte(`{"pending":null}`), EndBody: true}, nil
				}
			}
			rec := approvalRecord("ap_1")
			rec["requested_at_ms"] = float64(testApprovalNow().UnixMilli())
			return &appResponse{Status: 200, Body: approvalsBody(rec), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	view := env.start(t, &fakeChatGateway{sessions: []*fakeChatSession{sess}}, ChatStartRequest{})
	waitChatStatus(t, env.svc, view.ChatID, ChatStatusWaiting)
	waitApprovalView(t, env.svc, view.ChatID, "ap_1")
	t.Cleanup(func() {
		_, _ = env.svc.CancelChat(context.Background(), view.ChatID, "admin")
		waitChatDone(t, env.svc, view.ChatID)
	})
	before, err := env.svc.GetChat(view.ChatID)
	if err != nil || before.ApprovalsObservedAtMS == 0 {
		t.Fatalf("initial observation: %+v (%v)", before, err)
	}
	observedAt := before.ApprovalsObservedAtMS

	sess.mu.Lock()
	baseCalls := len(sess.serviceCalls)
	sess.mu.Unlock()
	failed.Store(1)
	waitApprovalServiceCalls(t, sess, baseCalls+3)

	got, err := env.svc.GetChat(view.ChatID)
	if err != nil {
		t.Fatalf("get after malformed 200s: %v", err)
	}
	if len(got.Approvals) != 1 || got.Approvals[0].ApprovalID != "ap_1" {
		t.Fatalf("malformed 200 wiped the published card: %+v", got.Approvals)
	}
	if got.ApprovalsObservedAtMS != observedAt {
		t.Fatalf("malformed 200 advanced the observation time: got=%d want=%d",
			got.ApprovalsObservedAtMS, observedAt)
	}
}

// High 1: the decide frame is already on the wire. A terminal transition that
// wins before the response must not classify the card as "never submitted".
func TestDispatchedDecisionNotReportedAsOrphan(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	view, sess, _, _ := startApprovalRig(t, env, 200, false)
	waitApprovalView(t, env.svc, view.ChatID, "ap_1")

	frameWritten := make(chan struct{})
	releaseResponse := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseResponse) }) }
	t.Cleanup(release)
	sess.mu.Lock()
	sess.notifyFn = func(_ context.Context, _ int, _, _ string, _ []byte, onWrite func()) (*appResponse, error) {
		if onWrite != nil {
			onWrite()
		}
		close(frameWritten)
		<-releaseResponse
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	sess.mu.Unlock()

	decideDone := make(chan error, 1)
	go func() {
		_, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "deny")
		decideDone <- err
	}()
	select {
	case <-frameWritten:
	case <-time.After(3 * time.Second):
		t.Fatal("decide frame was never written")
	}

	// The marker is recorded under job.mu before the write lock is released.
	got, err := env.svc.GetChat(view.ChatID)
	if err != nil {
		t.Fatalf("get after frame write: %v", err)
	}
	var card *ChatApprovalView
	for i := range got.Approvals {
		if got.Approvals[i].ApprovalID == "ap_1" {
			card = &got.Approvals[i]
		}
	}
	if card == nil || !card.SubmissionDispatched {
		t.Fatalf("in-flight card not marked before job.mu release: %+v", got.Approvals)
	}
	if card.Actionable {
		t.Fatalf("in-flight card must be read-only: %+v", card)
	}

	// Cancel wins the terminal transition while the response is still pending.
	if _, err := env.svc.CancelChat(context.Background(), view.ChatID, "admin"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	waitChatDone(t, env.svc, view.ChatID)
	release()
	select {
	case err := <-decideDone:
		if err != nil {
			t.Fatalf("decide after terminal: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("decide did not return after the blocked response was released")
	}
	waitApprovalOrphanAudits(t, env.svc)
	rows, err := env.st.ListAudit("", "muse.chat.approval_orphaned", 0, 10)
	if err != nil {
		t.Fatalf("list orphan audit: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("dispatched decision was reported as an orphan: %+v", rows)
	}
}

// High 4: a blocked orphan audit must not hold the lease or job.done, and the
// classification must stay at the terminal transition even if the clock moves
// while SQLite is busy.
func TestOrphanAuditDoesNotBlockLeaseRelease(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)

	sess := &fakeChatSession{resolvedSID: "sid_main"}
	sess.historyFn = func(call, _ int, _ int64) (*chatHistoryResponse, error) {
		if call == 1 {
			return &chatHistoryResponse{ChatEvents: []chatEvent{chatAssistantEvent(10, "old", "completed")}}, nil
		}
		return &chatHistoryResponse{ChatEvents: []chatEvent{
			chatAssistantEvent(10, "old", "completed"), chatUserEvent(11, "hello muse"),
		}}, nil
	}
	sess.serviceFn = func(_ int, verb, path string, _ []byte) (*appResponse, error) {
		if verb == http.MethodGet && path == "/approvals" {
			rec := approvalRecord("ap_1")
			rec["requested_at_ms"] = float64(env.svc.now().UnixMilli())
			return &appResponse{Status: 200, Body: approvalsBody(rec), EndBody: true}, nil
		}
		return &appResponse{Status: 200, Body: []byte(`{}`), EndBody: true}, nil
	}
	gw := &fakeChatGateway{factory: func(int) *fakeChatSession { return sess }}
	env.svc.chatOpen = gw
	// The worker reads the service clock from another goroutine. Use an atomic
	// clock for this test instead of mutating testEnv.clock after the worker
	// started, so the new regression case cannot add a race.
	var testClock atomic.Int64
	testClock.Store(env.clock)
	env.svc.now = func() time.Time { return time.Unix(testClock.Load(), 0) }
	view, err := env.svc.StartChat(context.Background(), ChatStartRequest{PeerID: "alice", Text: "hello muse"})
	if err != nil {
		t.Fatalf("StartChat: %v", err)
	}
	t.Cleanup(func() {
		_, _ = env.svc.CancelChat(context.Background(), view.ChatID, "admin")
		waitChatDone(t, env.svc, view.ChatID)
	})
	waitChatStatus(t, env.svc, view.ChatID, ChatStatusWaiting)
	waitApprovalView(t, env.svc, view.ChatID, "ap_1")

	slow := &blockingAuditStore{
		Store: env.st, action: "muse.chat.approval_orphaned",
		entered: make(chan struct{}), release: make(chan struct{}),
	}
	env.svc.st = slow

	// Advance the worker's clock past the 30s budget (the waiting loop reads
	// the service clock each iteration and compares it with its deadline).
	testClock.Add(40)
	waitChatStatus(t, env.svc, view.ChatID, ChatStatusTimeout)
	waitChatDone(t, env.svc, view.ChatID)

	select {
	case <-slow.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("orphan audit never started")
	}
	if env.svc.chatLeaseActive(env.account.ID) {
		t.Fatal("lease retained while the orphan audit is blocked")
	}

	// The member can start the next chat while the orphan write is still stuck.
	next, err := env.svc.StartChat(context.Background(), ChatStartRequest{PeerID: "alice", Text: "next"})
	if err != nil {
		t.Fatalf("new chat blocked by orphan audit: %v", err)
	}
	if _, err := env.svc.CancelChat(context.Background(), next.ChatID, "admin"); err != nil {
		t.Fatalf("cancel next chat: %v", err)
	}
	waitChatDone(t, env.svc, next.ChatID)

	// Move the clock well past the card's expiry while the write is blocked.
	// The captured classification must still report the candidate that existed
	// at the terminal transition.
	testClock.Add(3600)
	close(slow.release)
	rows := waitChatAudit(t, env.st, "muse.chat.approval_orphaned", 1)
	if len(rows) != 1 {
		t.Fatalf("orphan rows=%d, want 1", len(rows))
	}
	if !strings.Contains(rows[0].Detail, "candidates=1") || !strings.Contains(rows[0].Detail, "expired=0") {
		t.Fatalf("classification was not frozen at the terminal transition: %q", rows[0].Detail)
	}
	waitApprovalOrphanAudits(t, env.svc)
}

// Medium 5: finish must report the outcome it actually committed. A timeout
// that loses to an already-set Canceled flag is written as cancelled, and the
// audit must not claim terminal=timeout.
func TestFinishReportsActualOutcome(t *testing.T) {
	job := &ChatJob{ID: "mc_finish", Status: ChatStatusWaiting, Canceled: true, Cancel: "sent"}
	applied, ok := job.finish(chatOutcome{Status: ChatStatusTimeout}, 123)
	if !ok {
		t.Fatal("finish refused the first terminal transition")
	}
	if applied.Status != ChatStatusCancelled || job.Status != ChatStatusCancelled {
		t.Fatalf("committed status got=%q job=%q, want cancelled", applied.Status, job.Status)
	}
	if applied.Cancel != "sent" {
		t.Fatalf("committed cancel=%q, want sent", applied.Cancel)
	}
	if applied.Error == nil || applied.Error.Code != "muse_cancelled" {
		t.Fatalf("committed error=%+v, want muse_cancelled", applied.Error)
	}
	if second, ok := job.finish(chatOutcome{Status: ChatStatusTimeout}, 124); ok || second.Status != "" {
		t.Fatalf("second finish won: %+v", second)
	}
}

// Medium 6: the single-card 2xx update must preserve the observation history
// recorded by the list poll.
func TestApprovalDecisionKeepsObservationTimes(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	view, _, _, _ := startApprovalRig(t, env, 200, false)
	before := waitApprovalView(t, env.svc, view.ChatID, "ap_1")
	if before.FirstActionableAtMS == 0 || before.LastObservedAtMS == 0 {
		t.Fatalf("initial observation times missing: %+v", before)
	}
	if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "deny"); err != nil {
		t.Fatalf("decide: %v", err)
	}
	after := waitApprovalView(t, env.svc, view.ChatID, "ap_1")
	if after.State != chatApprovalStateSubmitted {
		t.Fatalf("state=%q, want submitted", after.State)
	}
	if after.FirstActionableAtMS != before.FirstActionableAtMS {
		t.Fatalf("2xx update lost first_actionable_at_ms: got=%d want=%d",
			after.FirstActionableAtMS, before.FirstActionableAtMS)
	}
	if after.LastObservedAtMS != before.LastObservedAtMS {
		t.Fatalf("2xx update lost last_observed_at_ms: got=%d want=%d",
			after.LastObservedAtMS, before.LastObservedAtMS)
	}
}

// Medium 6: first_actionable_at_ms must be computed from the final published
// state, after a stale local read-only state has been merged back in.
func TestSetApprovalsFirstActionableUsesFinalState(t *testing.T) {
	now := int64(1_900_000_000_000)
	job := &ChatJob{approvals: []ChatApprovalView{{
		ApprovalID: "ap_1", Status: "pending", State: "unknown", Actionable: false,
	}}}
	job.setApprovalsLocked([]ChatApprovalView{{
		ApprovalID: "ap_1", Status: "pending", State: "pending", Actionable: true, AllowOnce: true,
	}}, now)
	if len(job.approvals) != 1 {
		t.Fatalf("got %d approvals", len(job.approvals))
	}
	got := job.approvals[0]
	if got.State != "unknown" || got.Actionable {
		t.Fatalf("local state was not merged before publication: %+v", got)
	}
	if got.FirstActionableAtMS != 0 {
		t.Fatalf("recorded first_actionable for a card that was never decidable: %+v", got)
	}
	if got.LastObservedAtMS != now {
		t.Fatalf("last_observed_at_ms=%d, want %d", got.LastObservedAtMS, now)
	}

	// A genuinely decidable first observation records the time.
	job = &ChatJob{}
	job.setApprovalsLocked([]ChatApprovalView{{
		ApprovalID: "ap_2", Status: "pending", State: "pending", Actionable: true, AllowOnce: true,
	}}, now+5)
	if job.approvals[0].FirstActionableAtMS != now+5 {
		t.Fatalf("first_actionable_at_ms=%d, want %d", job.approvals[0].FirstActionableAtMS, now+5)
	}

	// upsertApprovalViewLocked (2xx / dispatch-time expiry) keeps both times.
	job.upsertApprovalView(ChatApprovalView{ApprovalID: "ap_2", Status: "pending", State: "pending"})
	if job.approvals[0].FirstActionableAtMS != now+5 || job.approvals[0].LastObservedAtMS != now+5 {
		t.Fatalf("single-card update lost observation history: %+v", job.approvals[0])
	}
}

// Medium 7: the classifier needs explicit pending evidence and prior
// observation; weak same-session cards go to their own review list instead of
// this round's candidate list.
func TestOrphanClassifierRequiresExplicitPendingEvidence(t *testing.T) {
	now := int64(1_900_000_000_000)
	future := now + int64(time.Hour/time.Millisecond)
	views := []ChatApprovalView{
		{ApprovalID: "ap_empty_status", Status: "", State: "pending", Association: "round", Actionable: true, RequestExpiresAtMS: future},
		{ApprovalID: "ap_empty_state", Status: "pending", State: "", Association: "round", Actionable: true, RequestExpiresAtMS: future},
		{ApprovalID: "ap_unknown", Status: "pending", State: "unknown", Association: "round", Actionable: true, RequestExpiresAtMS: future},
		{ApprovalID: "ap_round", Status: "pending", State: "pending", Association: "round", Actionable: true, RequestExpiresAtMS: future},
		{ApprovalID: "ap_msg", Status: "pending", State: "pending", Association: "session", AssociationReason: "message_mismatch", RequestExpiresAtMS: future},
		{ApprovalID: "ap_tool", Status: "pending", State: "pending", Association: "session", AssociationReason: "tool_call_mismatch", RequestExpiresAtMS: future},
		{ApprovalID: "ap_session", Status: "pending", State: "pending", Association: "session", AssociationReason: "session_only", RequestExpiresAtMS: future},
	}
	rep := classifyApprovalOrphans(views, now, now)
	if len(rep.Candidates) != 1 || rep.Candidates[0].ApprovalID != "ap_round" {
		t.Fatalf("candidates=%+v, want only ap_round", rep.Candidates)
	}
	if len(rep.SessionReview) != 3 {
		t.Fatalf("session review=%+v, want 3 weak session cards", rep.SessionReview)
	}
	if rep.Unknown != 3 {
		t.Fatalf("unknown=%d, want 3", rep.Unknown)
	}
	if rep.Pending != 4 {
		t.Fatalf("pending=%d, want 4 explicit pending cards", rep.Pending)
	}

	// A card from a gated session_single_pending binding is this round's
	// candidate; the audit must still distinguish it from a weak session card.
	rep = classifyApprovalOrphans([]ChatApprovalView{{
		ApprovalID: "ap_gated", Status: "pending", State: "pending",
		Association: "session", AssociationReason: chatApprovalReasonSessionSinglePending,
		Actionable: true, RequestExpiresAtMS: future,
	}}, now, now)
	if len(rep.Candidates) != 1 || len(rep.SessionReview) != 0 {
		t.Fatalf("gated session candidate misclassified: %+v", rep)
	}

	// Never observed successfully: no candidates even if a card is pending.
	rep = classifyApprovalOrphans(views, 0, now)
	if len(rep.Candidates) != 0 || len(rep.SessionReview) != 0 {
		t.Fatalf("never-observed job still produced candidates: %+v", rep)
	}
	if rep.Observed != "never" {
		t.Fatalf("observed=%q, want never", rep.Observed)
	}

	// The audit detail must keep the two groups apart.
	env := newChatTestEnv(t)
	job := &ChatJob{
		ID: "mc_classify", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusTimeout, approvalsObservedAtMS: now, approvals: views,
	}
	env.svc.maybeAuditApprovalOrphan(job, ChatStatusTimeout)
	rows := waitChatAudit(t, env.st, "muse.chat.approval_orphaned", 1)
	detail := rows[0].Detail
	for _, want := range []string{
		"candidates=1", "same_session_review=3", "ids=ap_round",
		"review_ids=ap_msg,ap_tool,ap_session", "unknown=3",
	} {
		if !strings.Contains(detail, want) {
			t.Fatalf("audit detail missing %q: %q", want, detail)
		}
	}
}

// Medium 7: the warning must state how much of the capped UI projection it
// examined, so an operator can tell complete coverage from a capped scan.
func TestOrphanAuditReportsProjectionCoverage(t *testing.T) {
	env := newChatTestEnv(t)
	now := env.svc.now()
	future := now.Add(time.Hour).UnixMilli()
	one := []ChatApprovalView{{
		ApprovalID: "ap_1", Status: "pending", State: "pending",
		Association: "round", Actionable: true, RequestExpiresAtMS: future,
	}}
	job := &ChatJob{
		ID: "mc_coverage_complete", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusTimeout, approvalsObservedAtMS: now.UnixMilli(), approvals: one,
	}
	env.svc.maybeAuditApprovalOrphan(job, ChatStatusTimeout)
	rows := waitChatAudit(t, env.st, "muse.chat.approval_orphaned", 1)
	if !strings.Contains(rows[0].Detail, "coverage=complete") {
		t.Fatalf("complete coverage not stated: %q", rows[0].Detail)
	}

	many := make([]ChatApprovalView, 0, chatApprovalMaxItems)
	for i := 0; i < chatApprovalMaxItems; i++ {
		many = append(many, ChatApprovalView{
			ApprovalID: fmt.Sprintf("ap_%03d", i), Status: "pending", State: "pending",
			Association: "round", Actionable: true, RequestExpiresAtMS: future,
		})
	}
	capped := &ChatJob{
		ID: "mc_coverage_capped", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusTimeout, approvalsObservedAtMS: now.UnixMilli(), approvals: many,
	}
	env.svc.maybeAuditApprovalOrphan(capped, ChatStatusTimeout)
	rows = waitChatAudit(t, env.st, "muse.chat.approval_orphaned", 2)
	detail := rows[1].Detail
	for _, want := range []string{
		"scanned=100", "cap=100", "coverage=capped", "candidates=100",
	} {
		if !strings.Contains(detail, want) {
			t.Fatalf("capped coverage detail missing %q: %q", want, detail)
		}
	}
}
