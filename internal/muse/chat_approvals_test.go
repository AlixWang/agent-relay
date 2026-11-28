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
		"approval_id":           id,
		"status":                "pending",
		"method":                "POST",
		"display":               map[string]any{"label_text": "POST httpbin.org"},
		"decision_options":      []any{map[string]any{"kind": "deny"}, map[string]any{"kind": "allow_once"}, map[string]any{"kind": "allow_always"}},
		"turn_grant_eligible":   true,
		"turn_deny_eligible":    true,
		"request_expires_at_ms": float64(1_900_000_100_000),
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

func TestChatApprovalParseSafeProjectionAndOptionShapes(t *testing.T) {
	compact := map[string]any{
		"approval_id": "ap_1", "status": "pending",
		"display": map[string]any{"label_text": "POST httpbin.org"},
		"decision_options": []any{
			"deny", map[string]any{"kind": "allow_once"}, map[string]any{"kind": "allow_always"},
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
	if strings.Join(v.DecisionOptions, ",") != "deny,allow_once" {
		t.Fatalf("safe options: %+v", v.DecisionOptions)
	}
	if !v.AllowOnce || !v.Deny || !v.Actionable || v.Association != "round" {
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

	allowAlwaysOnly := approvalRecord("ap_2")
	allowAlwaysOnly["decision_options"] = []any{"allow_always"}
	allowAlwaysOnly["scope"] = map[string]any{"session_scope_id": "sid_main", "message_id": "user-11", "tool_call_id": "tool-1"}
	records, err = parseChatApprovals(approvalsBody(allowAlwaysOnly))
	if err != nil {
		t.Fatalf("parse allow_always: %v", err)
	}
	views = buildApprovalViews(records, testApprovalJob(), testApprovalNow())
	if len(views) != 1 || len(views[0].DecisionOptions) != 0 || views[0].Actionable {
		t.Fatalf("allow_always-only must be read-only: %+v", views)
	}

	missing := map[string]any{"approval_id": "ap_3", "status": "pending",
		"decision_options": []any{"deny", "allow_once"}}
	records, err = parseChatApprovals(approvalsBody(missing))
	if err != nil {
		t.Fatalf("parse missing: %v", err)
	}
	views = buildApprovalViews(records, testApprovalJob(), testApprovalNow())
	if len(views) != 1 || views[0].AllowOnce || views[0].Deny || views[0].Actionable {
		t.Fatalf("missing eligibility must be read-only: %+v", views)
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
		// Real pending shape: message_id is the assistant message carrying the
		// blocked tool call and tool_call_id is that call; neither is in
		// relay-visible history while pending. submission_message_id is the
		// confirmed user message, so the fallback binds at round level.
		{"submission fallback", map[string]any{"session_scope_id": "sid_main", "message_id": "assistant-11", "tool_call_id": "tool-11", "submission_message_id": "user-11"}, "round", "submission_message_fallback"},
		{"fallback still needs session", map[string]any{"session_scope_id": "sid_other", "thread_id": "sid_other", "message_id": "assistant-11", "tool_call_id": "tool-11", "submission_message_id": "user-11"}, "unassociated", "scope_mismatch"},
		{"fallback only matches user message", map[string]any{"session_scope_id": "sid_main", "message_id": "assistant-11", "tool_call_id": "tool-11", "submission_message_id": "user-99"}, "unassociated", "message_mismatch"},
		// Tool relaxation is scoped to the fallback: an exact message match
		// with an unknown tool call must remain read-only.
		{"no tool relaxation on exact message", map[string]any{"session_scope_id": "sid_main", "message_id": "user-11", "tool_call_id": "tool-99"}, "unassociated", "tool_call_mismatch"},
		{"tool only", map[string]any{"session_scope_id": "sid_main", "tool_call_id": "tool-1"}, "round", ""},
		{"tool mismatch", map[string]any{"session_scope_id": "sid_main", "tool_call_id": "tool-99"}, "unassociated", "tool_call_mismatch"},
		{"message mismatch", map[string]any{"session_scope_id": "sid_main", "message_id": "user-99"}, "unassociated", "message_mismatch"},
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

// TestChatApprovalAssociationSubmissionFallback pins the production regression:
// upstream's message_id is the assistant message that carries the tool call,
// and that message (and the blocked tool_call_id) is not published to
// relay-visible history while the approval is pending. Only
// submission_message_id, the user message that submitted the round, is in the
// snapshot. Association must become an actionable "round" through the fallback,
// with the round-level binding visible in association_reason.
func TestChatApprovalAssociationSubmissionFallback(t *testing.T) {
	job := &ChatJob{
		ID: "mc_assoc_fallback", resolvedSID: "sid_main",
		UserSeq: 11, Baseline: 10, Status: ChatStatusWaiting,
	}
	// Simulate the history the relay can actually read while pending: the
	// user message at UserSeq plus an unrelated earlier tool call. The
	// assistant message carrying the pending tool call is not there, and
	// neither is the blocked tool_call_id.
	job.noteRoundEvents([]chatEvent{
		chatUserEvent(11, "curl -X POST https://httpbin.org/post"),
		{EventName: "tool.progress", Seq: 12, Payload: chatPayload{ToolCallID: "tool-earlier", Status: "completed"}},
	})
	messageIDs, toolIDs, userMessageID, ambiguous := job.approvalRoundSnapshot()
	if userMessageID != "user-11" || !messageIDs["user-11"] {
		t.Fatalf("confirmed user message missing from snapshot: userMessageID=%q ids=%v", userMessageID, messageIDs)
	}
	if messageIDs["assistant-11"] || toolIDs["tool-11"] {
		t.Fatalf("fixture leaked pending ids into the snapshot: messages=%v tools=%v", messageIDs, toolIDs)
	}
	if ambiguous {
		t.Fatal("fixture unexpectedly ambiguous")
	}

	rec := approvalRecord("ap_fallback")
	rec["scope"] = map[string]any{
		"session_scope_id":      "sid_main",
		"thread_id":             "sid_main",
		"message_id":            "assistant-11", // assistant tool-call message; absent from history
		"tool_call_id":          "tool-11",      // blocked call; absent from history
		"submission_message_id": "user-11",      // user message that submitted the round
	}
	records, err := parseChatApprovals(approvalsBody(rec))
	if err != nil || len(records) != 1 {
		t.Fatalf("parse: %+v %v", records, err)
	}
	assoc, why := associateChatApproval(&records[0], job)
	if assoc != "round" || why != "submission_message_fallback" {
		t.Fatalf("association = %q/%q, want round/submission_message_fallback", assoc, why)
	}
	views := buildApprovalViews(records, job, testApprovalNow())
	if len(views) != 1 {
		t.Fatalf("views: %+v", views)
	}
	v := views[0]
	if !v.Actionable || v.Association != "round" || v.AssociationReason != "submission_message_fallback" {
		t.Fatalf("fallback association must be an actionable round-level card: %+v", v)
	}
	if got := strings.Join(v.DecisionOptions, ","); got != "deny,allow_once" {
		t.Fatalf("allow_always must never be offered and deny must lead: %q", got)
	}

	// The fallback must not weaken the hard gates.
	guards := []struct {
		name   string
		mutate func(map[string]any)
		want   string
		why    string
	}{
		{"session gate", func(scope map[string]any) {
			scope["session_scope_id"] = "sid_other"
			scope["thread_id"] = "sid_other"
		}, "unassociated", "scope_mismatch"},
		{"submission must equal user message", func(scope map[string]any) {
			scope["submission_message_id"] = "user-99"
		}, "unassociated", "message_mismatch"},
	}
	for _, g := range guards {
		t.Run(g.name, func(t *testing.T) {
			scoped := map[string]any{
				"session_scope_id": "sid_main", "thread_id": "sid_main",
				"message_id": "assistant-11", "tool_call_id": "tool-11",
				"submission_message_id": "user-11",
			}
			g.mutate(scoped)
			scopedRec := approvalRecord("ap_fallback_guard")
			scopedRec["scope"] = scoped
			scopedRecords, err := parseChatApprovals(approvalsBody(scopedRec))
			if err != nil || len(scopedRecords) != 1 {
				t.Fatalf("parse: %+v %v", scopedRecords, err)
			}
			if assoc, why := associateChatApproval(&scopedRecords[0], job); assoc != g.want || why != g.why {
				t.Fatalf("assoc=%q why=%q, want %q/%q", assoc, why, g.want, g.why)
			}
		})
	}

	// A round marked ambiguous must still be refused before the fallback.
	job.roundAmbiguous = true
	if assoc, why := associateChatApproval(&records[0], job); assoc != "unassociated" || why != "round_ambiguous" {
		t.Fatalf("fallback bypassed ambiguity: %q/%q", assoc, why)
	}
	job.roundAmbiguous = false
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

func startApprovalRig(t *testing.T, env *chatTestEnv, decideStatus int, blockDecide bool) (*ChatJobView, *fakeChatSession, func(), *int) {
	t.Helper()
	oldEvery, oldTimeout, oldConfirm, oldConfirmEvery := chatApprovalPollInterval, chatApprovalPollTimeout, chatApprovalConfirmWindow, chatApprovalConfirmEvery
	chatApprovalPollInterval, chatApprovalPollTimeout = 20*time.Millisecond, 500*time.Millisecond
	chatApprovalConfirmWindow, chatApprovalConfirmEvery = time.Second, 100*time.Millisecond
	t.Cleanup(func() {
		waitApprovalWorkers(t, env.svc)
		chatApprovalPollInterval, chatApprovalPollTimeout = oldEvery, oldTimeout
		chatApprovalConfirmWindow, chatApprovalConfirmEvery = oldConfirm, oldConfirmEvery
	})
	var mu sync.Mutex
	decideCalls := 0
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
			return &appResponse{Status: 200, Body: approvalsBody(approvalRecord("ap_1")), EndBody: true}, nil
		}
		if verb == http.MethodPost && strings.HasSuffix(path, "/decide") {
			mu.Lock()
			decideCalls++
			mu.Unlock()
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

	if _, err := env.svc.DecideApproval(context.Background(), view.ChatID, "ap_1", "allow_always"); err == nil || approvalAdmission(t, err).Code != "allow_always_forbidden" {
		t.Fatalf("allow_always: %v", err)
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

func TestChatApprovalConfirmerDoesNotOverwriteTerminalState(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldWindow := chatApprovalConfirmEvery, chatApprovalConfirmWindow
	chatApprovalConfirmEvery, chatApprovalConfirmWindow = 20*time.Millisecond, time.Second
	t.Cleanup(func() {
		chatApprovalConfirmEvery, chatApprovalConfirmWindow = oldEvery, oldWindow
	})
	job := &ChatJob{
		ID: "mc_conf_terminal", AccountID: env.account.ID, PeerID: "alice",
		Status: ChatStatusWaiting, CreatedAt: env.svc.now().Unix(),
		approvals: []ChatApprovalView{{
			ApprovalID: "ap_1", Status: "pending", State: chatApprovalStateSubmitted,
			Association: "round",
		}},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.svc.confirmApprovalDecision(job, "ap_1", "deny", 0, env.svc.approvalGeneration(env.account.ID))
	}()
	time.Sleep(10 * time.Millisecond)
	job.mu.Lock()
	job.Status = ChatStatusTimeout
	job.mu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("terminal confirmer did not stop")
	}

	job.mu.Lock()
	defer job.mu.Unlock()
	if len(job.approvals) != 1 || job.approvals[0].State != chatApprovalStateSubmitted {
		t.Fatalf("terminal confirmer overwrote the frozen card: %+v", job.approvals)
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
