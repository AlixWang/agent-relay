package muse

import (
	"context"
	"errors"
	"testing"
)

func TestChatProbeApprovalsReusesJobSessionAndService(t *testing.T) {
	env := newChatTestEnv(t)
	sess := &fakeChatSession{historyFn: func(call, _ int, _ int64) (*chatHistoryResponse, error) {
		if call == 1 {
			return &chatHistoryResponse{ChatEvents: []chatEvent{chatAssistantEvent(10, "old", "completed")}}, nil
		}
		return &chatHistoryResponse{ChatEvents: []chatEvent{
			chatAssistantEvent(10, "old", "completed"), chatUserEvent(11, "hello muse"),
		}}, nil
	}}
	view := env.start(t, &fakeChatGateway{sessions: []*fakeChatSession{sess}}, ChatStartRequest{})
	waitChatStatus(t, env.svc, view.ChatID, ChatStatusWaiting)

	res, err := env.svc.ProbeApprovals(context.Background(), view.ChatID)
	if err != nil {
		t.Fatalf("probe approvals: %v", err)
	}
	if res.Status != 200 || res.Service != chatProbeService {
		t.Fatalf("probe result: %+v", res)
	}
	sess.mu.Lock()
	calls := append([]probeCall(nil), sess.serviceCalls...)
	sess.mu.Unlock()
	if len(calls) != 1 || calls[0].service != 1 || calls[0].verb != "GET" || calls[0].path != "/approvals" || calls[0].body != "" {
		t.Fatalf("service calls: %+v", calls)
	}
}

func TestChatProbeDecideVariantsAndGuardrails(t *testing.T) {
	// The wire-level decide helper is private and session-scoped: it is not an
	// externally reachable entry point (the old POST /probe/decide route and
	// the exported ProbeDecide method were removed). allow_always is now a
	// supported decision: the user explicitly overturned the old D8 ban on
	// 2026-11-29 10:54. It uses the same with_id body as allow_once; the
	// approval carries its destination-domain scope, not the request body.
	sess := &fakeChatSession{}
	cases := []struct {
		variant string
		want    string
	}{
		{ChatProbeVariantWithID, `{"approval_id":"ap_1","decision":"deny"}`},
		{ChatProbeVariantDecisionOnly, `{"decision":"allow_once"}`},
		{ChatProbeVariantEmpty, ""},
	}
	for i, tc := range cases {
		decision := ChatProbeDecisionDeny
		if i > 0 {
			decision = ChatProbeDecisionAllowOnce
		}
		res, err := probeDecideOnSession(context.Background(), sess, "ap_1", decision, tc.variant)
		if err != nil {
			t.Fatalf("%s: %v", tc.variant, err)
		}
		if res.Status != 200 || res.RequestVariant != tc.variant {
			t.Fatalf("%s result: %+v", tc.variant, res)
		}
	}
	alwaysRes, err := probeDecideOnSession(context.Background(), sess, "ap_1", ChatProbeDecisionAllowAlways, ChatProbeVariantWithID)
	if err != nil {
		t.Fatalf("allow_always: %v", err)
	}
	if alwaysRes.Status != 200 || alwaysRes.Decision != ChatProbeDecisionAllowAlways {
		t.Fatalf("allow_always result: %+v", alwaysRes)
	}
	sess.mu.Lock()
	calls := append([]probeCall(nil), sess.serviceCalls...)
	sess.mu.Unlock()
	if len(calls) != len(cases)+1 {
		t.Fatalf("service calls=%d", len(calls))
	}
	for i, tc := range cases {
		if calls[i].service != 1 || calls[i].verb != "POST" ||
			calls[i].path != "/approvals/ap_1/decide" || calls[i].body != tc.want {
			t.Fatalf("variant %s call: %+v", tc.variant, calls[i])
		}
	}
	// allow_always must reach the wire with the same two-field body; there is
	// no console-side scope field to invent.
	if got, want := calls[len(cases)].body, `{"approval_id":"ap_1","decision":"allow_always"}`; got != want {
		t.Fatalf("allow_always body = %q, want %q", got, want)
	}
	if _, err := probeDecideOnSession(context.Background(), sess, "ap_1", "allow_session", ChatProbeVariantDecisionOnly); err == nil {
		t.Fatal("allow_session was accepted")
	}
	if _, err := probeDecideOnSession(context.Background(), sess, "ap_1", "deny", "bogus"); err == nil {
		t.Fatal("unknown variant accepted")
	}
	if _, err := probeDecideOnSession(context.Background(), sess, "bad/id", "deny", ChatProbeVariantEmpty); err == nil {
		t.Fatal("bad approval id accepted")
	}
	if _, err := probeDecideOnSession(context.Background(), nil, "ap_1", "deny", ChatProbeVariantEmpty); !errors.Is(err, ErrChatNotActive) {
		t.Fatalf("nil session: %v", err)
	}
}

func TestChatProbeApprovalsMissingAndTerminalJob(t *testing.T) {
	env := newChatTestEnv(t)
	sess := &fakeChatSession{historyFn: func(call, _ int, _ int64) (*chatHistoryResponse, error) {
		if call == 1 {
			return &chatHistoryResponse{ChatEvents: []chatEvent{chatAssistantEvent(10, "old", "completed")}}, nil
		}
		return &chatHistoryResponse{ChatEvents: []chatEvent{
			chatAssistantEvent(10, "old", "completed"), chatUserEvent(11, "hello muse"),
		}}, nil
	}}
	view := env.start(t, &fakeChatGateway{sessions: []*fakeChatSession{sess}}, ChatStartRequest{})
	waitChatStatus(t, env.svc, view.ChatID, ChatStatusWaiting)

	if _, err := env.svc.ProbeApprovals(context.Background(), "mc_missing"); !errors.Is(err, ErrChatNotFound) {
		t.Fatalf("missing job: %v", err)
	}
	if _, err := env.svc.CancelChat(context.Background(), view.ChatID, "admin"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	waitChatDone(t, env.svc, view.ChatID)
	if _, err := env.svc.ProbeApprovals(context.Background(), view.ChatID); !errors.Is(err, ErrChatNotActive) {
		t.Fatalf("terminal job probe: %v", err)
	}
}
