package muse

import (
	"context"
	"encoding/json"
	"errors"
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
			"message_id":       "user-11",
			"tool_call_id":     "tool-1",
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
			"message_id": "user-11", "tool_call_id": "tool-1"},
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
	views := buildApprovalViews(records, testApprovalJob())
	if len(views) != 1 {
		t.Fatalf("views: %+v", views)
	}
	v := views[0]
	if v.Method != "POST" || v.Path != "https://httpbin.org" || v.Display != "POST httpbin.org" {
		t.Fatalf("projection: %+v", v)
	}
	if strings.Join(v.DecisionOptions, ",") != "deny,allow_once" {
		t.Fatalf("safe options: %+v", v.DecisionOptions)
	}
	if !v.AllowOnce || !v.Deny || !v.Actionable || v.Association != "round" {
		t.Fatalf("eligible round view: %+v", v)
	}
	raw, _ := json.Marshal(v)
	for _, forbidden := range []string{"never-show", "curl secret", "/post", "payload", "observed_command", "rich_explanation"} {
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
	views = buildApprovalViews(records, testApprovalJob())
	if len(views) != 1 || len(views[0].DecisionOptions) != 0 || views[0].Actionable {
		t.Fatalf("allow_always-only must be read-only: %+v", views)
	}

	missing := map[string]any{"approval_id": "ap_3", "status": "pending",
		"decision_options": []any{"deny", "allow_once"}}
	records, err = parseChatApprovals(approvalsBody(missing))
	if err != nil {
		t.Fatalf("parse missing: %v", err)
	}
	views = buildApprovalViews(records, testApprovalJob())
	if len(views) != 1 || views[0].AllowOnce || views[0].Deny || views[0].Actionable {
		t.Fatalf("missing eligibility must be read-only: %+v", views)
	}

	noStatus := approvalRecord("ap_4")
	delete(noStatus, "status")
	records, err = parseChatApprovals(approvalsBody(noStatus))
	if err != nil {
		t.Fatalf("parse no status: %v", err)
	}
	views = buildApprovalViews(records, testApprovalJob())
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
		{"round", map[string]any{"session_scope_id": "sid_main", "message_id": "user-11", "tool_call_id": "tool-1"}, "round", ""},
		{"session only", map[string]any{"session_scope_id": "sid_main"}, "session", "session_only"},
		{"scope mismatch", map[string]any{"session_scope_id": "sid_other", "thread_id": "sid_other"}, "unassociated", "scope_mismatch"},
		{"message mismatch", map[string]any{"session_scope_id": "sid_main", "message_id": "user-99"}, "unassociated", "message_mismatch"},
		{"tool mismatch", map[string]any{"session_scope_id": "sid_main", "tool_call_id": "tool-99"}, "unassociated", "tool_call_mismatch"},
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

func TestChatApprovalPollingOnlyWhileWaitingAndSingleFlight(t *testing.T) {
	env := newChatTestEnv(t)
	env.enableApprovalAccess(t)
	oldEvery, oldTimeout := chatApprovalPollInterval, chatApprovalPollTimeout
	chatApprovalPollInterval, chatApprovalPollTimeout = 20*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { chatApprovalPollInterval, chatApprovalPollTimeout = oldEvery, oldTimeout })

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
