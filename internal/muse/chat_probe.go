package muse

// chat_probe.go is the explicitly labelled, hidden approval probe used to
// answer the P0-P2 questions in the design report §4.5 before any approval
// card UI exists. It reuses the live chat job's connection and lease; it never
// opens a second connection, never audits payloads and never decides anything
// on its own. Every call is one operator-requested step on service 1
// (sentinel).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	chatProbeService    = 1 // sentinel
	chatProbeTimeout    = 20 * time.Second
	chatProbeApprovals  = "/approvals"
	chatProbeDecidePath = "/approvals/%s/decide"

	ChatProbeVariantWithID       = "with_id"
	ChatProbeVariantDecisionOnly = "decision_only"
	ChatProbeVariantEmpty        = "empty"

	ChatProbeDecisionDeny        = "deny"
	ChatProbeDecisionAllowOnce   = "allow_once"
	ChatProbeDecisionAllowAlways = "allow_always"
)

var chatApprovalIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,256}$`)

// ChatProbeResult is the raw upstream answer. Body is shown to the operator in
// the probe environment and is never written to audit or a server log.
type ChatProbeResult struct {
	Service        int
	Status         int
	Body           []byte
	RequestVariant string
	Decision       string
}

type chatProbeSession interface {
	serviceCall(ctx context.Context, service int, verb, path string, body []byte) (*appResponse, error)
}

// ProbeApprovals runs P0/P1: GET /approvals on sentinel over the job's own
// connection. A 2xx proves the service is reachable; the body lists pending
// approvals and their full fields (including decision_options and scope).
func (s *Service) ProbeApprovals(ctx context.Context, chatID string) (*ChatProbeResult, error) {
	sess, err := s.probeSession(chatID)
	if err != nil {
		return nil, err
	}
	resp, err := callApprovalsService(ctx, sess, chatProbeTimeout)
	if err != nil {
		return nil, err
	}
	return &ChatProbeResult{Service: chatProbeService, Status: resp.Status, Body: resp.Body}, nil
}

// callApprovalsService issues the one documented approvals list call on
// sentinel service 1. It is shared by the hidden probe and the waiting-job
// poller, so the wire path can never drift between them.
func callApprovalsService(ctx context.Context, sess chatProbeSession, timeout time.Duration) (*appResponse, error) {
	if sess == nil {
		return nil, ErrChatNotActive
	}
	if timeout <= 0 {
		timeout = chatProbeTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return sess.serviceCall(cctx, chatProbeService, http.MethodGet, chatProbeApprovals, nil)
}

// probeDecideOnSession is the private wire-level decision helper. It has no
// chat-id or job lookup: the caller must pass the session it already validated
// and pinned (DecideApproval does). Keeping it unexported and off the HTTP
// mux is deliberate — there is no second, less-guarded decision entry point.
// decision must be deny, allow_once or allow_always. allow_always was blocked
// here by the old D8 rule ("the console never provides a persistent grant");
// the user explicitly overturned that rule on 2026-11-29 10:54 and asked for
// both "allow once" and "always allow this site" on the card, so the
// prohibition must not survive as a hidden service-layer rejection. variant
// selects exactly one of the three documented request-body candidates:
//
//	with_id       {"approval_id":"...","decision":"..."}
//	decision_only {"decision":"..."}
//	empty         {}
//
// allow_always uses with_id exactly like allow_once. The approval record
// carries the grant scope in its own decision_options entry (the probe saw
// label.kind=allow_always_scoped, label.scope=destination_domain); the
// top-level allow_always_scope / always_allow_registrable_domain fields were
// null, so there is no scope value for the console to send. The decide body
// must stay the same two-field shape; live verification of the upstream
// effect is still pending.
//
// A 2xx only means the request was accepted. The caller must re-run the list
// (and watch history) to see whether the decision took effect.
func probeDecideOnSession(ctx context.Context, sess chatProbeSession, approvalID, decision, variant string) (*ChatProbeResult, error) {
	return probeDecideOnSessionNotify(ctx, sess, approvalID, decision, variant, nil)
}

// chatWriteNotifySession is implemented by the live chat session. onWrite is
// invoked exactly once after the encrypted request frame has been handed to
// the WebSocket (the POST has started) and before the response is awaited; the
// decision path uses it to release job.mu only at that point.
type chatWriteNotifySession interface {
	serviceCallNotify(ctx context.Context, service int, verb, path string, body []byte, onWrite func()) (*appResponse, error)
}

// chatProbeTransportError keeps the write-phase distinction the decision path
// needs: writeStarted=false means no request frame reached the WebSocket (a
// deadline expiry there is a clean, retryable expiry); writeStarted=true means
// the POST may have reached upstream, so the outcome is unknown and must not
// be reported as a confirmed expiry.
type chatProbeTransportError struct {
	err          error
	writeStarted bool
}

func (e *chatProbeTransportError) Error() string { return e.err.Error() }
func (e *chatProbeTransportError) Unwrap() error { return e.err }

// probeDecideOnSessionNotify is probeDecideOnSession with a release hook. The
// hook receives true only when the transport actually reached the write;
// validation failures and lock acquisitions that never wrote release the job
// lock with false, so callers must not record a submission in that case.
// onWrite is guaranteed to be called exactly once on every return path, so a
// caller holding a lock for the final check can release it safely.
func probeDecideOnSessionNotify(ctx context.Context, sess chatProbeSession, approvalID, decision, variant string, onWrite func(started bool)) (*ChatProbeResult, error) {
	var once sync.Once
	var writeStarted atomic.Bool
	release := func() {
		once.Do(func() {
			if onWrite != nil {
				onWrite(writeStarted.Load())
			}
		})
	}
	// The transport invokes this only once it has reached the WebSocket
	// write (or, for a non-notify session, immediately before the call). The
	// deferred release fires on every path, including validation and lock
	// timeout, so the caller's job lock is always released.
	markWriteStarted := func() {
		writeStarted.Store(true)
		release()
	}
	defer release()

	approvalID = strings.TrimSpace(approvalID)
	if !chatApprovalIDPattern.MatchString(approvalID) {
		return nil, admissionErr(400, "invalid_approval_id", 0)
	}
	decision = strings.ToLower(strings.TrimSpace(decision))
	switch decision {
	case ChatProbeDecisionDeny, ChatProbeDecisionAllowOnce, ChatProbeDecisionAllowAlways:
	default:
		return nil, admissionErr(400, "invalid_decision", 0)
	}
	if sess == nil {
		return nil, ErrChatNotActive
	}

	var body []byte
	switch variant {
	case ChatProbeVariantWithID:
		body, _ = json.Marshal(map[string]string{"approval_id": approvalID, "decision": decision})
	case ChatProbeVariantDecisionOnly:
		body, _ = json.Marshal(map[string]string{"decision": decision})
	case ChatProbeVariantEmpty:
		body = nil
	default:
		return nil, admissionErr(400, "invalid_probe_variant", 0)
	}

	cctx, cancel := context.WithTimeout(ctx, chatProbeTimeout)
	defer cancel()
	path := fmt.Sprintf(chatProbeDecidePath, url.PathEscape(approvalID))
	var resp *appResponse
	var err error
	if notifySess, ok := sess.(chatWriteNotifySession); ok {
		resp, err = notifySess.serviceCallNotify(cctx, chatProbeService, http.MethodPost, path, body, markWriteStarted)
	} else {
		markWriteStarted()
		resp, err = sess.serviceCall(cctx, chatProbeService, http.MethodPost, path, body)
	}
	if err != nil {
		return nil, &chatProbeTransportError{err: err, writeStarted: writeStarted.Load()}
	}
	return &ChatProbeResult{
		Service: chatProbeService, Status: resp.Status, Body: resp.Body,
		RequestVariant: variant, Decision: decision,
	}, nil
}

// probeSession reuses the job's existing live session. A terminal job has
// already released its session (nil), so the probe returns ErrChatNotActive
// rather than dialing a new connection.
func (s *Service) probeSession(chatID string) (chatProbeSession, error) {
	if s == nil {
		return nil, admissionErr(503, "muse_chat_disabled", 0)
	}
	s.chatMu.Lock()
	job := s.chatJobs[strings.TrimSpace(chatID)]
	s.chatMu.Unlock()
	if job == nil {
		return nil, ErrChatNotFound
	}
	job.mu.Lock()
	sess := job.session
	terminal := isChatTerminal(job.Status)
	job.mu.Unlock()
	if terminal || sess == nil {
		return nil, ErrChatNotActive
	}
	probe, ok := sess.(chatProbeSession)
	if !ok {
		return nil, ErrChatNotActive
	}
	return probe, nil
}
