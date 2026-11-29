package gateway

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlixWang/agent-relay/internal/muse/musetest"
)

// gatewayApprovalMock answers the Noise calls a direct-chat job needs to reach
// waiting, plus the approvals list/decide calls. historyCalls makes the first
// read the pre-send baseline and every later read include our user message.
type gatewayApprovalMock struct {
	historyCalls atomic.Int32
	decideStatus atomic.Int32
	decideCalls  atomic.Int32
}

func (m *gatewayApprovalMock) handler(req musetest.Request) musetest.Response {
	body := func(v any) musetest.Response {
		b, _ := json.Marshal(v)
		return musetest.Response{Status: 200, Body: b, EndBody: true}
	}
	switch {
	case req.Path == "/api/session/list":
		return body(map[string]any{"sessions": []any{
			map[string]any{"session_id": "sid_main", "is_primary": true},
		}})
	case strings.HasPrefix(req.Path, "/chat/history"):
		n := m.historyCalls.Add(1)
		events := []any{
			map[string]any{"event_name": "message.assistant", "seq": 10, "message_id": "assistant-10",
				"payload": map[string]any{"display_text": "old", "status": "completed"}},
		}
		if n > 1 {
			events = append(events,
				map[string]any{"event_name": "message.user", "seq": 11, "message_id": "user-11",
					"payload": map[string]any{"display_text": "hello muse", "session_id": "sid_main"}},
				map[string]any{"event_name": "tool.progress", "seq": 12, "tool_call_id": "tool-1",
					"payload": map[string]any{"tool_call_id": "tool-1", "status": "running"}},
			)
		}
		return body(map[string]any{"chat_events": events, "has_more": false})
	case req.Path == "/chat/stream":
		return musetest.Response{Status: 200, Body: []byte(`{"ok":true}`), EndBody: true}
	case req.Path == "/approvals" && req.Verb == "GET":
		rec := func(id string) map[string]any {
			return map[string]any{
				"approval_id": id, "status": "pending", "method": "POST",
				"display": map[string]any{"label_text": "POST httpbin.org"},
				"decision_options": []any{
					map[string]any{"kind": "deny"},
					map[string]any{"kind": "allow_once"},
					map[string]any{"kind": "allow_always", "label": map[string]any{
						"kind": "allow_always_scoped", "scope": "destination_domain",
					}},
				},
				"turn_grant_eligible": true, "turn_deny_eligible": true,
				"session_scope_id": "sid_main", "thread_id": "sid_main",
				"message_id": "user-11",
				"scheme":     "https", "host": "httpbin.org", "port": 443, "path": "/post?x=1",
			}
		}
		return body(map[string]any{"ok": true, "result": map[string]any{
			"pending": []any{rec("ap_1"), rec("ap_2")}, "pending_approvals": []any{}, "schema_version": 1,
		}})
	case req.Verb == "POST" && len(req.Path) > len("/decide") && req.Path[len(req.Path)-len("/decide"):] == "/decide":
		m.decideCalls.Add(1)
		status := int(m.decideStatus.Load())
		if status == 0 {
			status = 200
		}
		return musetest.Response{Status: status, Body: []byte(`{"ok":true}`), EndBody: true}
	}
	return body(map[string]any{"ok": true})
}

func waitGatewayChatStatus(t *testing.T, f *fixture, admin, chatID, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		code, out := f.doAuth(t, "GET", "/admin/muse/chat/"+chatID, nil, admin)
		if code == 200 && out["status"] == want {
			return out
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, out := f.doAuth(t, "GET", "/admin/muse/chat/"+chatID, nil, admin)
	t.Fatalf("chat %s did not reach %s: %+v", chatID, want, out)
	return nil
}

func startGatewayApprovalChat(t *testing.T, f *fixture, admin, peer string) string {
	t.Helper()
	code, out := f.doAuth(t, "POST", "/admin/muse/chat", map[string]any{
		"peer_id": peer, "text": "hello muse", "mode": "async",
	}, admin)
	if code != 202 {
		t.Fatalf("start chat: %d %+v", code, out)
	}
	chatID, _ := out["chat_id"].(string)
	if chatID == "" {
		t.Fatalf("start chat id missing: %+v", out)
	}
	waitGatewayChatStatus(t, f, admin, chatID, "waiting")
	return chatID
}

func TestMuseApprovalAccessAndDecisionFlow(t *testing.T) {
	f := newFixture(t)
	_, srv := newFakeMuseAPI(t)
	svc, noise := f.enableMuseChatNoise(t, srv.URL)
	_ = svc
	mock := &gatewayApprovalMock{}
	noise.SetHandler(mock.handler)
	f.registerPeer(t, "alice", "muse")
	admin := f.adminLogin(t)
	acct := f.authorizeMuse(t, admin, "alice", "alice@example.com")
	id := acct["id"].(string)
	code, out := f.doAuth(t, "POST", "/admin/muse/accounts/"+id+"/chat-access",
		map[string]any{"enabled": true}, admin)
	if code != 200 {
		t.Fatalf("chat access: %d %+v", code, out)
	}

	// The decide endpoint is admin-only and accepts only decision.
	code, out = f.doAuth(t, "POST", "/admin/muse/chat/mc_missing/approvals/ap_1/decide",
		map[string]any{"decision": "deny", "approval_id": "ap_1"}, admin)
	if code != 400 || out["code"] != "unknown_field" {
		t.Fatalf("body whitelist: %d %+v", code, out)
	}
	// allow_always is accepted by the body whitelist and the service now; the
	// missing chat is therefore reached and maps to 404. The old
	// "allow_always_forbidden" rejection encoded the overturned D8 rule.
	code, out = f.doAuth(t, "POST", "/admin/muse/chat/mc_missing/approvals/ap_1/decide",
		map[string]any{"decision": "allow_always"}, admin)
	if code != 404 || out["code"] != "unknown_chat" {
		t.Fatalf("allow_always pre-admission: %d %+v", code, out)
	}
	// Kinds the product still does not offer stay rejected before lookup.
	code, out = f.doAuth(t, "POST", "/admin/muse/chat/mc_missing/approvals/ap_1/decide",
		map[string]any{"decision": "allow_session"}, admin)
	if code != 400 || out["code"] != "invalid_decision" {
		t.Fatalf("allow_session: %d %+v", code, out)
	}

	// The separate approval switch defaults off: a live job must still 403.
	chatID := startGatewayApprovalChat(t, f, admin, "alice")
	code, out = f.doAuth(t, "POST", "/admin/muse/chat/"+chatID+"/approvals/ap_1/decide",
		map[string]any{"decision": "deny"}, admin)
	if code != 403 || out["code"] != "muse_approval_access_required" {
		t.Fatalf("approval switch off: %d %+v", code, out)
	}

	accessPath := "/admin/muse/accounts/" + id + "/approval-access"
	code, out = f.doAuth(t, "POST", accessPath, map[string]any{"enabled": true}, admin)
	if code != 200 || out["account"].(map[string]any)["approval_enabled"] != true {
		t.Fatalf("approval access enable: %d %+v", code, out)
	}
	code, out = f.doAuth(t, "POST", accessPath, map[string]any{
		"enabled": true, "consent_evidence": "no",
	}, admin)
	if code != 400 || out["code"] != "unknown_field" {
		t.Fatalf("approval access whitelist: %d %+v", code, out)
	}
	code, out = f.doAuth(t, "POST", accessPath, map[string]any{"enabled": false}, admin)
	if code != 200 || out["account"].(map[string]any)["approval_enabled"] != false {
		t.Fatalf("approval access disable: %d %+v", code, out)
	}
	code, out = f.doAuth(t, "POST", accessPath, map[string]any{"enabled": true}, admin)
	if code != 200 || out["account"].(map[string]any)["approval_enabled"] != true {
		t.Fatalf("approval access re-enable: %d %+v", code, out)
	}

	// A 2xx is reported as submitted, never as effective.
	code, out = f.doAuth(t, "POST", "/admin/muse/chat/"+chatID+"/approvals/ap_1/decide",
		map[string]any{"decision": "deny"}, admin)
	if code != 200 || out["ok"] != true || out["state"] != "submitted" {
		t.Fatalf("decide submitted: %d %+v", code, out)
	}
	appr, _ := out["approval"].(map[string]any)
	if appr == nil || appr["approval_id"] != "ap_1" || appr["association"] != "round" {
		t.Fatalf("decide projection: %+v", out)
	}
	// Stale-list regression: the first 2xx made the card read-only, but a
	// second tab still sees the mock's pending list. The per-approval guard
	// must reject it locally, so no second upstream POST happens.
	code, out = f.doAuth(t, "POST", "/admin/muse/chat/"+chatID+"/approvals/ap_1/decide",
		map[string]any{"decision": "allow_always"}, admin)
	if code != 409 || out["code"] != "approval_conflict" {
		t.Fatalf("stale second decision: %d %+v", code, out)
	}
	if got := mock.decideCalls.Load(); got != 1 {
		t.Fatalf("stale second decision reached upstream: calls = %d, want 1", got)
	}
	// allow_always is a first-class decision now: it must pass the same gates
	// and reach the upstream decide call. Use an independent pending approval,
	// because the guard for ap_1 is intentionally held until confirmation ends.
	code, out = f.doAuth(t, "POST", "/admin/muse/chat/"+chatID+"/approvals/ap_2/decide",
		map[string]any{"decision": "allow_always"}, admin)
	if code != 200 || out["ok"] != true || out["state"] != "submitted" {
		t.Fatalf("allow_always submitted: %d %+v", code, out)
	}
	if got := mock.decideCalls.Load(); got != 2 {
		t.Fatalf("upstream decide calls = %d, want 2 (deny + allow_always)", got)
	}
	// The resolved audit must not contain scope/payload/path content.
	rows, err := f.srv.st.ListAudit("", "muse.chat.approval_decided", 0, 10)
	if err != nil || len(rows) == 0 {
		t.Fatalf("approval audit: %+v %v", rows, err)
	}
	auditFound := false
	for _, row := range rows {
		if containsAll(row.Detail, "approval=ap_1", "result=2xx", "upstream_status=200") {
			auditFound = true
		}
	}
	if !auditFound {
		t.Fatalf("approval audit detail: %+v", rows)
	}

	// Terminal job: no further decision may be accepted.
	code, out = f.doAuth(t, "POST", "/admin/muse/chat/"+chatID+"/cancel", map[string]any{}, admin)
	if code != 200 {
		t.Fatalf("cancel: %d %+v", code, out)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		code, out = f.doAuth(t, "POST", "/admin/muse/chat/"+chatID+"/approvals/ap_1/decide",
			map[string]any{"decision": "deny"}, admin)
		if code == 409 && out["code"] == "chat_not_active" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code != 409 || out["code"] != "chat_not_active" {
		t.Fatalf("terminal decide: %d %+v", code, out)
	}
	if _, out = f.doAuth(t, "GET", "/admin/muse/chat/mc_missing", nil, admin); out["code"] != "unknown_chat" {
		t.Fatalf("unknown chat shape: %+v", out)
	}
	code, out = f.doAuth(t, "POST", "/admin/muse/chat/mc_missing/approvals/ap_1/decide",
		map[string]any{"decision": "deny"}, admin)
	if code != 404 || out["code"] != "unknown_chat" {
		t.Fatalf("unknown chat decide: %d %+v", code, out)
	}
}

func TestMuseApprovalUpstreamFailureMapsTo502(t *testing.T) {
	f := newFixture(t)
	_, srv := newFakeMuseAPI(t)
	_, noise := f.enableMuseChatNoise(t, srv.URL)
	mock := &gatewayApprovalMock{}
	mock.decideStatus.Store(500)
	noise.SetHandler(mock.handler)
	f.registerPeer(t, "alice", "muse")
	admin := f.adminLogin(t)
	acct := f.authorizeMuse(t, admin, "alice", "alice@example.com")
	id := acct["id"].(string)
	for path, body := range map[string]map[string]any{
		"/admin/muse/accounts/" + id + "/chat-access":     {"enabled": true},
		"/admin/muse/accounts/" + id + "/approval-access": {"enabled": true},
	} {
		if code, out := f.doAuth(t, "POST", path, body, admin); code != 200 {
			t.Fatalf("enable %s: %d %+v", path, code, out)
		}
	}
	chatID := startGatewayApprovalChat(t, f, admin, "alice")
	code, out := f.doAuth(t, "POST", "/admin/muse/chat/"+chatID+"/approvals/ap_1/decide",
		map[string]any{"decision": "deny"}, admin)
	if code != 502 || out["code"] != "muse_approval_failed" {
		t.Fatalf("upstream 500: %d %+v", code, out)
	}
}

func TestMuseChatMutatingProbeRouteGoneAndReadOnlyProbeWorks(t *testing.T) {
	f := newFixture(t)
	_, srv := newFakeMuseAPI(t)
	_, noise := f.enableMuseChatNoise(t, srv.URL)
	mock := &gatewayApprovalMock{}
	noise.SetHandler(mock.handler)
	f.registerPeer(t, "alice", "muse")
	admin := f.adminLogin(t)
	acct := f.authorizeMuse(t, admin, "alice", "alice@example.com")
	id := acct["id"].(string)
	for path, body := range map[string]map[string]any{
		"/admin/muse/accounts/" + id + "/chat-access":     {"enabled": true},
		"/admin/muse/accounts/" + id + "/approval-access": {"enabled": true},
	} {
		if code, out := f.doAuth(t, "POST", path, body, admin); code != 200 {
			t.Fatalf("enable %s: %d %+v", path, code, out)
		}
	}
	chatID := startGatewayApprovalChat(t, f, admin, "alice")

	// The read-only probe still reuses the live job's sentinel connection.
	code, out := f.doAuth(t, "POST", "/admin/muse/chat/probe/approvals",
		map[string]any{"chat_id": chatID, "probe": true}, admin)
	if code != 200 || out["service"] != float64(1) {
		t.Fatalf("read-only probe: %d %+v", code, out)
	}

	// The mutating probe route is unreachable and made no upstream POST.
	code, out = f.doAuth(t, "POST", "/admin/muse/chat/probe/decide", map[string]any{
		"chat_id": chatID, "probe": true, "approval_id": "ap_1",
		"decision": "deny", "variant": "with_id",
	}, admin)
	if code != 404 {
		t.Fatalf("mutating probe route is still reachable: %d %+v", code, out)
	}
	if got := mock.decideCalls.Load(); got != 0 {
		t.Fatalf("removed probe route reached upstream %d time(s)", got)
	}
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

// blockingApprovalMock blocks approval list GETs so a decision can be held
// between its admission read and dispatch while the admin deletes the peer.
type blockingApprovalMock struct {
	gatewayApprovalMock
	block   atomic.Bool
	seen    chan struct{}
	release chan struct{}
}

func (m *blockingApprovalMock) handler(req musetest.Request) musetest.Response {
	if m.block.Load() && req.Verb == "GET" && req.Path == "/approvals" {
		select {
		case m.seen <- struct{}{}:
		default:
		}
		<-m.release
	}
	return m.gatewayApprovalMock.handler(req)
}

// Round-2 HIGH 2: the admin delete route removes muse_accounts, so it must
// coordinate with approval dispatch. A decision blocked in its list fetch must
// not send POST /decide after the delete returns.
func TestMuseApprovalDecisionRejectedAfterPeerDeletion(t *testing.T) {
	f := newFixture(t)
	_, srv := newFakeMuseAPI(t)
	svc, noise := f.enableMuseChatNoise(t, srv.URL)
	mock := &blockingApprovalMock{
		seen:    make(chan struct{}, 8),
		release: make(chan struct{}),
	}
	noise.SetHandler(mock.handler)
	f.registerPeer(t, "alice", "muse")
	admin := f.adminLogin(t)
	acct := f.authorizeMuse(t, admin, "alice", "alice@example.com")
	id := acct["id"].(string)
	if code, out := f.doAuth(t, "POST", "/admin/muse/accounts/"+id+"/chat-access",
		map[string]any{"enabled": true}, admin); code != 200 {
		t.Fatalf("chat access: %d %+v", code, out)
	}
	if code, out := f.doAuth(t, "POST", "/admin/muse/accounts/"+id+"/approval-access",
		map[string]any{"enabled": true}, admin); code != 200 {
		t.Fatalf("approval access: %d %+v", code, out)
	}
	chatID := startGatewayApprovalChat(t, f, admin, "alice")

	mock.block.Store(true)
	decisionCode := make(chan int, 1)
	go func() {
		code, _ := f.doAuth(t, "POST", "/admin/muse/chat/"+chatID+"/approvals/ap_1/decide",
			map[string]string{"decision": "deny"}, admin)
		decisionCode <- code
	}()
	select {
	case <-mock.seen:
	case <-time.After(3 * time.Second):
		t.Fatal("approval read never blocked")
	}

	code, out := f.doAuth(t, "DELETE", "/admin/peers/alice", nil, admin)
	if code != 200 {
		t.Fatalf("delete peer: %d %+v", code, out)
	}
	close(mock.release)
	select {
	case code := <-decisionCode:
		if code == 200 {
			t.Fatal("decision succeeded after its peer was deleted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("decision did not return after peer deletion")
	}
	if n := mock.decideCalls.Load(); n != 0 {
		t.Fatalf("deleted peer reached upstream decide %d time(s)", n)
	}
	if _, err := svc.Get(id); err == nil {
		t.Fatal("muse account survived the coordinated peer deletion")
	}
}
