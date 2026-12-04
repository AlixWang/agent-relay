// Package queue owns message acceptance, routing and delivery state (DESIGN §4.4).
package queue

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/AlixWang/agent-relay/internal/auth"
	"github.com/AlixWang/agent-relay/internal/guard"
	"github.com/AlixWang/agent-relay/internal/stages"
	"github.com/AlixWang/agent-relay/internal/store"
)

// SendRequest is the wire envelope (DESIGN §5.2, Appendix A).
type SendRequest struct {
	ID               string `json:"id"`
	To               string `json:"to"`
	From             string `json:"from"`
	Kind             string `json:"kind"`
	InReplyTo        string `json:"in_reply_to"`
	RequiresApproval bool   `json:"requires_approval"`
	Payload          string `json:"payload"`
	ProtocolVersion  int    `json:"protocol_version"`
	// Execution handshake (§6.5):
	Status        string `json:"status"`          // kind=status: started|progress|blocked|resumed|cancelled|waiting|ready|failed|dropped
	Op            string `json:"op"`              // kind=permission_request
	Target        string `json:"target"`          // kind=permission_request
	Detail        string `json:"detail"`          // kind=permission_request
	Decision      string `json:"decision"`        // kind=permission_decision: allow|deny
	ExpiresInSecs int64  `json:"expires_in_secs"` // kind=permission_request
	// Orchestration metadata (ADR-0009). depends_on accepts ticket ids;
	// assignment_id/fence_epoch fence a handshake to one generation.
	RunID         string  `json:"run_id"`
	ParentTaskID  string  `json:"parent_task_id"`
	DependsOn     []int64 `json:"depends_on"`
	DepCondition  string  `json:"dep_condition"`
	AssignmentID  int64   `json:"assignment_id"`
	FenceEpoch    int64   `json:"fence_epoch"`
	WorkspaceHint string  `json:"workspace_hint"`
}

// SendResult is the orchestration-aware result of one accepted send. The
// legacy Send signature is kept for callers that only need seq/held/root.
type SendResult struct {
	Seq          int64
	Held         bool
	RootID       string
	DeliveryGate string
}

// Service ties guard + store together.
type Service struct {
	st    store.Store
	guard *guard.Guard
	// redact masks stored secret values in payload/detail before storage
	// (DESIGN §4.12, P4). Nil keeps text untouched.
	redact func(string) (string, []string)
	// onRedacted is called with the sender and the secret names that were
	// masked, so the gateway can write an audit row.
	onRedacted func(sender string, names []string, now int64)
}

// New creates a queue Service.
func New(st store.Store, g *guard.Guard) *Service {
	return &Service{st: st, guard: g}
}

// SetRedactor wires secret redaction for message text. fn returns the masked
// text and the secret names it replaced; onHit (optional) records the audit.
func (s *Service) SetRedactor(fn func(string) (string, []string), onHit func(sender string, names []string, now int64)) {
	s.redact, s.onRedacted = fn, onHit
}

// redactPayload masks secrets in the message body and handshake detail. It
// runs before the guard, so the guard and the fuse see the same text that is
// stored.
func (s *Service) redactPayload(req *SendRequest, now int64) {
	if s.redact == nil {
		return
	}
	for _, f := range []*string{&req.Payload, &req.Detail} {
		if *f == "" {
			continue
		}
		if masked, hits := s.redact(*f); masked != *f {
			*f = masked
			if s.onRedacted != nil {
				s.onRedacted(req.From, hits, now)
			}
		}
	}
}

// Handshake TTL bounds (DESIGN §6.5). ExpiresInSecs above the max is
// clamped, not rejected — a B that overstates patience still gets a
// decision window instead of a confusing 400.
const (
	DefaultPermissionTTL = 600
	MaxPermissionTTL     = 3600
)

// defaultPermissionTTL is the effective default when a request omits
// expires_in_secs. main overrides it from config (permission_ttl_secs).
var defaultPermissionTTL = int64(DefaultPermissionTTL)

// SetDefaultPermissionTTL overrides the expires_in_secs default.
func SetDefaultPermissionTTL(secs int64) {
	if secs > 0 {
		defaultPermissionTTL = secs
	}
}

// Send validates (guard first), inserts, and returns (seq, held, rootID).
// It is the backward-compatible wrapper around SendWithMeta.
func (s *Service) Send(req *SendRequest, now int64) (int64, bool, string, error) {
	res, err := s.SendWithMeta(req, now)
	if err != nil {
		return 0, false, "", err
	}
	return res.Seq, res.Held, res.RootID, nil
}

// SendWithMeta is Send plus the DAG delivery gate, which the HTTP layer needs
// to avoid waking a peer whose task is still waiting on dependencies.
func (s *Service) SendWithMeta(req *SendRequest, now int64) (*SendResult, error) {
	if !auth.ValidID(req.ID) {
		return nil, &guard.Rejection{Code: "bad_message", Reason: "bad id"}
	}
	if !auth.ValidTarget(req.To) {
		return nil, &guard.Rejection{Code: "bad_message", Reason: "bad to"}
	}
	if !auth.ValidID(req.From) {
		return nil, &guard.Rejection{Code: "bad_message", Reason: "bad from"}
	}
	// Deliver to the id the peer actually registered with. A sender typing
	// "Alice" for the peer "alice" used to be stored verbatim and reached
	// nobody, since delivery matches the recipient byte for byte. "*",
	// operator, system and room aliases are not peers and pass through.
	if req.To != "*" && req.To != auth.OperatorID && req.To != auth.SystemID && !strings.HasPrefix(req.To, "grp_") {
		p, n, err := s.st.FindPeerFold(req.To)
		if err != nil {
			return nil, err
		}
		switch n {
		case 0:
			// Nobody by that name yet: keep the addressed id. A message may
			// be sent to an identity that has not registered.
		case 1:
			req.To = p.ID
		default:
			return nil, &guard.Rejection{Code: "ambiguous_recipient",
				Reason: "more than one peer matches " + req.To + " ignoring case"}
		}
	}
	kind := req.Kind
	if kind == "" {
		kind = "task"
	}
	s.redactPayload(req, now)
	env := &guard.Envelope{
		ID:               req.ID,
		To:               req.To,
		From:             req.From,
		Kind:             kind,
		InReplyTo:        req.InReplyTo,
		RequiresApproval: req.RequiresApproval,
		Payload:          req.Payload,
		Status:           req.Status,
		Op:               req.Op,
		Target:           req.Target,
		Detail:           req.Detail,
		Decision:         req.Decision,
		ExpiresInSecs:    req.ExpiresInSecs,
		RunID:            req.RunID,
		ParentTaskID:     req.ParentTaskID,
		DependsOn:        req.DependsOn,
		DepCondition:     req.DepCondition,
		AssignmentID:     req.AssignmentID,
		FenceEpoch:       req.FenceEpoch,
		WorkspaceHint:    req.WorkspaceHint,
	}
	verdict, err := s.guard.Check(env, now)
	if err != nil {
		return nil, err
	}
	// The guard may inherit run/parent/workspace from the parent ticket.
	req.RunID = env.RunID
	req.ParentTaskID = env.ParentTaskID
	req.WorkspaceHint = env.WorkspaceHint
	// Permission decisions take the CAS path (first decision wins).
	if kind == "permission_decision" {
		return s.sendDecision(req, verdict.RootID, now)
	}
	expiresAt := int64(0)
	if kind == "permission_request" {
		ttl := req.ExpiresInSecs
		if ttl <= 0 {
			ttl = defaultPermissionTTL
		}
		if ttl > MaxPermissionTTL {
			ttl = MaxPermissionTTL
		}
		expiresAt = now + ttl
	}
	approvalState := "n/a"
	if verdict.Held {
		approvalState = "pending"
	}
	msg := &store.Message{
		ID:               req.ID,
		Sender:           req.From,
		Recipient:        req.To,
		Kind:             kind,
		InReplyTo:        req.InReplyTo,
		RootID:           verdict.RootID,
		RequiresApproval: req.RequiresApproval || verdict.Held,
		ApprovalState:    approvalState,
		Payload:          req.Payload,
		CreatedAt:        now,
		Status:           req.Status,
		Op:               req.Op,
		Target:           req.Target,
		Detail:           req.Detail,
		Decision:         req.Decision,
		ExpiresAt:        expiresAt,
		RunID:            req.RunID,
		ParentTaskID:     req.ParentTaskID,
		DependsOnJSON:    depsJSON(verdict.NormalizedDeps),
		AssignmentID:     req.AssignmentID,
		FenceEpoch:       req.FenceEpoch,
		DeliveryGate:     verdict.DeliveryGate,
		WorkspaceHint:    req.WorkspaceHint,
	}
	var seq int64
	if kind == "permission_request" {
		// Message + permission row in one transaction: a crash between the
		// two used to leave a request the CAS could never decide.
		seq, err = s.st.InsertMessageWithPermission(msg, &store.PermissionRequest{
			RequestID: req.ID, Thread: verdict.RootID,
			Requester: req.From, Approver: req.To, Status: "pending",
			Op: req.Op, Target: req.Target, Detail: req.Detail,
			CreatedAt: now, ExpiresAt: expiresAt,
		})
	} else {
		seq, err = s.st.InsertMessage(msg)
	}
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, &guard.Rejection{Code: "duplicate_id", Reason: "sender already used id " + req.ID}
		}
		return nil, err
	}
	s.guard.RecordHit(req.From, now)
	auditAction := "message.sent"
	switch kind {
	case "result":
		auditAction = "result.sent"
	case "status":
		auditAction = "task.status"
	case "permission_request":
		auditAction = "permission.requested"
	}
	_ = s.st.AppendAudit(req.From, auditAction,
		fmt.Sprintf("seq=%d thread=%s to=%s held=%v status=%s", seq, verdict.RootID, req.To, verdict.Held, req.Status), now)
	res := &SendResult{Seq: seq, Held: verdict.Held, RootID: verdict.RootID, DeliveryGate: verdict.DeliveryGate}
	// Every direct task gets its ticket synchronously. Besides the DAG case
	// this closes the race where a dependent task is sent before the
	// projector has created its upstream ticket (bad_dependency), and makes
	// parent/depth metadata available immediately.
	if kind == "task" && isDirectTask(req.From, req.To) {
		if err := s.ensureTaskTicket(req, verdict, seq, now); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// isDirectTask mirrors the projector's ticket eligibility: broadcasts,
// rooms and reserved identities are not single-assignee tickets.
func isDirectTask(from, to string) bool {
	if from == auth.SystemID || from == "" {
		return false
	}
	switch to {
	case "", "*", auth.OperatorID, auth.SystemID:
		return false
	}
	return !strings.HasPrefix(to, "grp_")
}

func depsJSON(deps []int64) string {
	if len(deps) == 0 {
		return ""
	}
	b, _ := json.Marshal(deps)
	return string(b)
}

// ensureTaskTicket creates the ticket/DAG/assignment synchronously for a task
// that starts with dependencies. Doing this in the send path closes the race
// where an upstream ticket finishes between message insert and the projector's
// next pass; the projector's ensureTicket is idempotent and fills the rest.
func (s *Service) ensureTaskTicket(req *SendRequest, verdict *guard.Verdict, seq, now int64) error {
	stage := stages.Queued
	depsState := "ready"
	if verdict.DeliveryGate == "deps_waiting" {
		stage = stages.WaitingDeps
		depsState = "waiting_deps"
	}
	if verdict.Held {
		// A held task still needs its DAG edges recorded now; the approval
		// gate owns the stage until an operator resolves it.
		stage = stages.PersonApproval
	}
	t := &store.Ticket{
		ID: seq, ThreadRoot: verdict.RootID, Requester: req.From, Assignee: req.To,
		State: "open", Stage: stage, CreatedAt: now, UpdatedAt: now, LastSeq: seq,
		RunID: req.RunID, ParentTicketID: verdict.ParentTicketID, Depth: verdict.Depth,
		DepsState: depsState, WorkspaceHint: req.WorkspaceHint,
	}
	if err := s.st.CreateTicket(t); err != nil {
		return err
	}
	if err := s.st.SetMessageTicket(seq, seq); err != nil {
		return err
	}
	if len(verdict.NormalizedDeps) > 0 {
		deps := make([]store.TicketDep, 0, len(verdict.NormalizedDeps))
		for _, id := range verdict.NormalizedDeps {
			deps = append(deps, store.TicketDep{
				TicketID: seq, DependsOnTicketID: id,
				Condition: verdict.DepCondition, CreatedAt: now,
			})
		}
		if err := s.st.AddTicketDeps(seq, deps); err != nil {
			return err
		}
	}
	if _, err := s.st.EnsureAssignment(store.AssignmentCommand{TicketID: seq, Assignee: req.To, Now: now}); err != nil {
		return err
	}
	return s.st.SubscribeTicket(seq, verdict.RootID, "own", now)
}

// sendDecision runs the first-decision-wins CAS. A lost race, an expiry, or
// an already-decided row returns won=false; the row is re-read so the
// caller can answer idempotent replay (same value → 200) vs flip (409).
func (s *Service) sendDecision(req *SendRequest, rootID string, now int64) (*SendResult, error) {
	msg := &store.Message{
		ID: req.ID, Sender: req.From, Recipient: req.To,
		Kind: "permission_decision", InReplyTo: req.InReplyTo,
		RootID: rootID, ApprovalState: "n/a",
		Payload: req.Payload, CreatedAt: now, Decision: req.Decision,
		RunID: req.RunID, ParentTaskID: req.ParentTaskID,
		AssignmentID: req.AssignmentID, FenceEpoch: req.FenceEpoch,
		WorkspaceHint: req.WorkspaceHint,
	}
	pr, err := s.st.GetPermissionRequest(req.InReplyTo)
	if err != nil {
		return nil, err
	}
	if pr == nil {
		return nil, &guard.Rejection{Code: "bad_permission_ref", Reason: "unknown permission request"}
	}
	// Same value twice: idempotent replay of a won race returns the
	// original decision seq. Matches on value (not message id) so a
	// retried decision with a fresh id is still idempotent.
	if pr.Status != "pending" {
		if (pr.Status == "allowed") == (req.Decision == "allow") {
			if won, err := s.st.GetBySenderID(pr.Approver, pr.DecisionID); err == nil && won != nil {
				s.guard.RecordHit(req.From, now)
				return &SendResult{Seq: won.Seq, RootID: rootID}, nil
			}
		}
		return nil, &guard.Rejection{Code: "permission_already_decided", Reason: "request already decided"}
	}
	if now >= pr.ExpiresAt {
		return nil, &guard.Rejection{Code: "permission_expired", Reason: "request expired; the recipient must treat it as denied"}
	}
	won, err := s.st.DecidePermission(msg, req.InReplyTo, req.Decision, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, &guard.Rejection{Code: "duplicate_id", Reason: "sender already used id " + req.ID}
		}
		return nil, err
	}
	if !won {
		// Lost the CAS race after passing the check: re-read and answer
		// same as above (idempotent vs conflict).
		if pr2, err := s.st.GetPermissionRequest(req.InReplyTo); err == nil && pr2 != nil && pr2.Status != "pending" {
			if (pr2.Status == "allowed") == (req.Decision == "allow") {
				if orig, err := s.st.GetBySenderID(pr2.Approver, pr2.DecisionID); err == nil && orig != nil {
					s.guard.RecordHit(req.From, now)
					return &SendResult{Seq: orig.Seq, RootID: rootID}, nil
				}
			}
		}
		return nil, &guard.Rejection{Code: "permission_already_decided", Reason: "request already decided"}
	}
	s.guard.RecordHit(req.From, now)
	_ = s.st.AppendAudit(req.From, "permission.decided",
		fmt.Sprintf("thread=%s request=%s decision=%s", rootID, req.InReplyTo, req.Decision), now)
	decided, err := s.st.GetBySenderID(req.From, req.ID)
	if err != nil || decided == nil {
		return nil, fmt.Errorf("decision row missing after CAS win")
	}
	return &SendResult{Seq: decided.Seq, RootID: rootID}, nil
}

// Visible returns messages visible to peerID with seq > since (DESIGN §4.4).
// Callers that want the FIFO delivery model use ScopeHead instead; this stays
// for compatibility with receivers that still carry their own cursor.
func (s *Service) Visible(peerID string, since int64, limit int) ([]*store.Message, error) {
	return s.st.VisibleTo(peerID, since, limit)
}

// ScopeHead returns, per scope, only the oldest deliverable message above
// peerID's read watermark. FIFO is enforced by the query, so a client that
// uses this mode needs no local cursor for ordering (§5.4).
func (s *Service) ScopeHead(peerID string, limit int) ([]*store.Message, error) {
	return s.st.ScopeHead(peerID, limit)
}

// AckByID marks every message with client id visible to `by` as acked.
// Unknown ids are a no-op success (idempotent, mirrors relay v2).
//
// Visibility comes from the store's shared rule (direct, broadcast, room
// membership) rather than a second copy of it here: a peer must never be able
// to ack — and thereby silently swallow — a message it could not see.
func (s *Service) AckByID(messageID, by string, now int64) (bool, error) {
	cands, err := s.st.GetByIDAnySender(messageID)
	if err != nil {
		return false, err
	}
	acked := false
	for _, m := range cands {
		if m.ApprovalState == "pending" {
			continue
		}
		ok, err := s.st.AckIfVisible(m.Seq, by, now)
		if err != nil {
			return false, err
		}
		if ok {
			acked = true
		}
	}
	return acked, nil
}

// Thread returns one thread oldest-first capped at limit.
func (s *Service) Thread(rootID string, limit int) ([]*store.Message, error) {
	return s.st.ThreadMessages(rootID, limit)
}

// Smoke creates the server-issued verification message (§8.4).
// A repeat call while a smoke is still pending (5s window) returns the
// existing smoke instead of UNIQUE-conflicting, so impatient assistants
// can't wedge onboarding with rapid retries.
func (s *Service) Smoke(peerID string) (seq int64, smokeID string, err error) {
	now := time.Now().Unix()
	if prev, prevTs, _ := s.st.GetSmoke(peerID); prev != "" && now-prevTs < 5 {
		msgs, _ := s.st.GetByIDAnySender(prev)
		for _, m := range msgs {
			if m.Sender == "system" && m.Recipient == peerID {
				return m.Seq, prev, nil
			}
		}
	}
	smokeID = fmt.Sprintf("smoke-%s-%d", peerID, now)
	if err := s.st.SetSmoke(peerID, smokeID, now); err != nil {
		return 0, "", err
	}
	seq, err = s.st.InsertMessage(&store.Message{
		ID:            smokeID,
		Sender:        "system",
		Recipient:     peerID,
		Kind:          "task",
		RootID:        "verify/" + peerID,
		ApprovalState: "n/a",
		Payload:       "冒烟测试：收到请回复『收到』并 ack 本条。",
		CreatedAt:     now,
	})
	if err != nil {
		return 0, "", err
	}
	_ = s.st.AppendAudit("system", "verify.smoke_issued", "peer="+peerID+" id="+smokeID, now)
	return seq, smokeID, nil
}
