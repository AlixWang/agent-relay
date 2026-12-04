// Package guard enforces all safety rules on every write (DESIGN §4.3, §6).
// Deliberately dumb and deterministic: counting and string comparison only,
// never calls an LLM.
package guard

import (
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/AlixWang/agent-relay/internal/auth"
	"github.com/AlixWang/agent-relay/internal/stages"
	"github.com/AlixWang/agent-relay/internal/store"
)

// Envelope is the validated send request (DESIGN §5.2).
type Envelope struct {
	ID               string
	To               string
	From             string
	Kind             string // task|result|chat|status|permission_request|permission_decision
	InReplyTo        string
	RequiresApproval bool
	Payload          string
	// Handshake fields (§6.5): status → Status; permission_request →
	// Op/Target/Detail/ExpiresInSecs; permission_decision → Decision.
	Status        string
	Op            string
	Target        string
	Detail        string
	Decision      string // allow|deny
	ExpiresInSecs int64
	// Orchestration metadata (ADR-0009). DependsOn is normalized by Check
	// into Verdict.NormalizedDeps; AssignmentID/FenceEpoch are the sender's
	// claimed generation for fencing.
	RunID         string
	ParentTaskID  string
	DependsOn     []int64
	DepCondition  string
	AssignmentID  int64
	FenceEpoch    int64
	WorkspaceHint string
}

// Limits configures the fuse and rate limiter (DESIGN §6.1) plus the
// permission-handshake caps (§6.5).
type Limits struct {
	FuseMaxMessages int
	FuseMaxAgeSecs  int64
	RatePerMinute   int
	// Deterministic task admission (Phase 3). DisallowPeerTasks is the
	// zero-value-safe form: false (the default) keeps historical allow.
	DisallowPeerTasks            bool
	RequireTaskApprovalFromPeers bool
	// MaxOpenPermissions caps unexpired open permission_requests per
	// thread (approval-fatigue guard). <=0 disables the cap.
	MaxOpenPermissions int
	// ProgressThrottleSecs floors spacing between kind=status/progress
	// messages per sender per thread. <=0 disables (besides global rate).
	ProgressThrottleSecs int64
	// Room caps (§6.8): rooms are long-lived conversations, so the fuse is a
	// rolling window (messages within RoomFuseWindowSecs) instead of the
	// whole-thread count/age pair, which would permanently fuse every room
	// after FuseMaxAgeSecs. <=0 disables.
	RoomFuseMaxMessages int
	RoomFuseWindowSecs  int64
	// Orchestration bounds (ADR-0009). <=0 keeps the historical unlimited
	// behaviour for hand-built Limits literals; config always supplies the
	// documented positive defaults through LimitsFromConfig.
	MaxDelegationDepth  int
	MaxDispatchFailures int
	MaxDAGNodes         int
	MaxDAGEdges         int
}

// Rejection is a machine-readable send refusal.
type Rejection struct {
	Code   string // duplicate_id | loop_fuse_tripped | loop_guard | rate_limited
	Reason string
	Retry  int // Retry-After seconds for rate_limited
	// Data is an optional machine-readable hint for the gateway receipt
	// (ticket id, current assignee/generation, depth limits, retry hints).
	// It must never contain tokens or secret plaintext.
	Data map[string]any
}

func (r *Rejection) Error() string { return r.Code + ": " + r.Reason }

// Verdict is the outcome of Check.
type Verdict struct {
	RootID string
	Held   bool // requires_approval → held server-side, caller returns 202
	// Orchestration result (ADR-0009): the delivery gate to persist on the
	// message, the resolved delegation depth/parent, and the normalized DAG
	// edges the queue must create synchronously.
	DeliveryGate   string
	Depth          int
	ParentTicketID int64
	NormalizedDeps []int64
	DepCondition   string
}

// Guard holds rate-limiter state.
type Guard struct {
	st            store.Store
	limits        Limits
	mu            sync.Mutex
	hits          map[string][]int64 // sender → unix-second timestamps
	lastFuseAudit map[string]int64   // actor+"\x00"+rootID → last audit ts
	policyVersion string
}

const fuseAuditWindowSecs = int64(10 * 60)

// New creates a Guard over st.
func New(st store.Store, lim Limits) *Guard {
	return &Guard{
		st:            st,
		limits:        lim,
		hits:          map[string][]int64{},
		lastFuseAudit: map[string]int64{},
		policyVersion: policyVersion(lim),
	}
}

func (g *Guard) allowFuseAudit(actor, rootID string, now int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lastFuseAudit == nil {
		g.lastFuseAudit = map[string]int64{}
	}
	key := actor + "\x00" + rootID
	if last, ok := g.lastFuseAudit[key]; ok && now-last < fuseAuditWindowSecs {
		return false
	}
	g.lastFuseAudit[key] = now
	return true
}

// PolicyVersion is the deterministic identity of the task admission policy.
// Tickets/mandates record it so a later policy change can be audited.
func (g *Guard) PolicyVersion() string { return g.policyVersion }

// PolicyRules is the human-readable snapshot stored in policy_versions. It is
// the single canonical rendering: policyVersion hashes exactly this string, so
// the rules an operator reads and the version they audit can never drift.
func (g *Guard) PolicyRules() string { return policyRules(g.limits) }

func policyRules(lim Limits) string {
	return fmt.Sprintf("allow_peer_tasks=%t;require_task_approval_from_peers=%t;rate_per_minute=%d",
		!lim.DisallowPeerTasks, lim.RequireTaskApprovalFromPeers, lim.RatePerMinute)
}

func policyVersion(lim Limits) string {
	sum := sha256.Sum256([]byte(policyRules(lim)))
	return fmt.Sprintf("%x", sum[:6])
}

// Check validates an envelope. It resolves RootID and reports Held for
// approval-gated messages. A *Rejection error means the send must be refused.
func (g *Guard) Check(env *Envelope, now int64) (*Verdict, error) {
	if env.ID == "" || env.To == "" || env.From == "" || strings.TrimSpace(env.Payload) == "" {
		return nil, &Rejection{Code: "bad_message", Reason: "id/to/from/payload are required"}
	}
	switch env.Kind {
	case "", "task":
		env.Kind = "task"
	case "result", "chat", "system", "status", "permission_request", "permission_decision":
	default:
		return nil, &Rejection{Code: "bad_message", Reason: "kind must be task|result|chat|status|permission_request|permission_decision"}
	}

	// Deterministic task admission (Phase 3): the policy gates peer → peer
	// delegation only. operator/system are never gated, and a peer delegating
	// to the operator or a room is ordinary work, not peer-task delegation.
	if env.Kind == "task" && isPeerIdentity(env.From) && isPeerTaskTarget(env.To) {
		if g.limits.DisallowPeerTasks {
			return nil, &Rejection{Code: "task_not_allowed", Reason: "peer-created peer tasks are disabled by policy"}
		}
		if g.limits.RequireTaskApprovalFromPeers {
			env.RequiresApproval = true
		}
	}

	// Idempotency: UNIQUE(sender,id) — duplicate returns 409 without duplicating.
	if existing, err := g.st.GetBySenderID(env.From, env.ID); err != nil {
		return nil, err
	} else if existing != nil {
		return nil, &Rejection{Code: "duplicate_id", Reason: "sender already used id " + env.ID}
	}

	if err := g.checkRoomTarget(env); err != nil {
		return nil, err
	}

	rootID, err := g.resolveRoot(env)
	if err != nil {
		return nil, err
	}

	// Rate limit before the heavier checks.
	if retry, limited := g.rateCheck(env.From, now); limited {
		return nil, &Rejection{Code: "rate_limited", Reason: "send rate exceeded", Retry: retry,
			Data: map[string]any{"retry_after_secs": retry}}
	}

	// Hard fuse: count and age (minus the admin-cleared watermark).
	// - Operator threads (op/*) never hit whole-thread count/age limits, and
	//   the human operator is never blocked by a thread fuse; non-status peer
	//   traffic in op/* keeps a rolling-window guard against runaway loops.
	// - Rooms (grp_*) use a rolling window on non-status traffic.
	// - Peer-to-peer threads use whole-thread count/age on non-status traffic.
	wm, err := g.st.FuseWatermark(rootID)
	if err != nil {
		return nil, err
	}
	if isOperatorThread(rootID) {
		if env.From != auth.OperatorID && env.Kind != "status" &&
			g.limits.RoomFuseMaxMessages > 0 && g.limits.RoomFuseWindowSecs > 0 {
			count, err := g.st.CountThreadWindow(rootID, wm, now-g.limits.RoomFuseWindowSecs)
			if err != nil {
				return nil, err
			}
			if count >= g.limits.RoomFuseMaxMessages {
				if g.allowFuseAudit(env.From, rootID, now) {
					_ = g.st.AppendAudit(env.From, "thread.fuse_tripped",
						fmt.Sprintf("thread=%s count=%d window=%ds", rootID, count, g.limits.RoomFuseWindowSecs), now)
				}
				return nil, &Rejection{Code: "loop_fuse_tripped",
					Reason: fmt.Sprintf("thread %s exceeded %d messages in %d minutes; wait before posting again",
						rootID, g.limits.RoomFuseMaxMessages, g.limits.RoomFuseWindowSecs/60)}
			}
		}
	} else if isRoomThread(rootID) {
		if env.Kind != "status" && g.limits.RoomFuseMaxMessages > 0 && g.limits.RoomFuseWindowSecs > 0 {
			count, err := g.st.CountThreadWindow(rootID, wm, now-g.limits.RoomFuseWindowSecs)
			if err != nil {
				return nil, err
			}
			if count >= g.limits.RoomFuseMaxMessages {
				if g.allowFuseAudit(env.From, rootID, now) {
					_ = g.st.AppendAudit(env.From, "thread.fuse_tripped",
						fmt.Sprintf("thread=%s count=%d window=%ds", rootID, count, g.limits.RoomFuseWindowSecs), now)
				}
				return nil, &Rejection{Code: "loop_fuse_tripped",
					Reason: fmt.Sprintf("thread %s exceeded %d messages in %d minutes; wait before posting again",
						rootID, g.limits.RoomFuseMaxMessages, g.limits.RoomFuseWindowSecs/60)}
			}
		}
	} else if env.Kind != "status" {
		count, err := g.st.CountThreadSince(rootID, wm)
		if err != nil {
			return nil, err
		}
		if count >= g.limits.FuseMaxMessages {
			if g.allowFuseAudit(env.From, rootID, now) {
				_ = g.st.AppendAudit(env.From, "fuse.tripped",
					fmt.Sprintf("thread=%s count=%d", rootID, count), now)
			}
			return nil, &Rejection{Code: "loop_fuse_tripped",
				Reason: fmt.Sprintf("thread %s exceeded %d messages; ask a human to reset the fuse", rootID, g.limits.FuseMaxMessages)}
		}
		if oldest, err := g.st.ThreadOldestTs(rootID); err != nil {
			return nil, err
		} else if oldest != 0 && now-oldest > g.limits.FuseMaxAgeSecs {
			return nil, &Rejection{Code: "loop_fuse_tripped",
				Reason: fmt.Sprintf("thread %s is older than %d hours", rootID, g.limits.FuseMaxAgeSecs/3600)}
		}
	}

	// Result authority is checked before the loop heuristic: a stale
	// assignee must get assignment_fenced even if its payload would also
	// look like a courtesy loop.
	if env.Kind == "result" {
		if task := g.taskOfResult(env); task != nil {
			if err := g.checkAssignmentFence(env, task); err != nil {
				return nil, err
			}
			if err := g.checkDecisionGate(env, task); err != nil {
				return nil, err
			}
		}
	}
	// Handshake kinds skip the loop heuristic: allow/deny/started are short
	// by design and would otherwise trip courtesy-loop/4-hop rules.
	if !isHandshakeKind(env.Kind) {
		if rej := g.loopCheck(rootID, env); rej != nil {
			return nil, rej
		}
	}

	// Permission handshake semantics (§6.5).
	if env.Kind == "status" || env.Kind == "permission_request" || env.Kind == "permission_decision" {
		if err := g.checkHandshake(env, rootID, now); err != nil {
			return nil, err
		}
	}

	verdict := &Verdict{RootID: rootID}
	if env.Kind == "task" {
		if err := g.prepareTaskDAG(env, verdict); err != nil {
			return nil, err
		}
	}
	// Approval gate: held server-side, delivered only after human approval.
	if env.RequiresApproval {
		_ = g.st.AppendAudit(env.From, "message.held",
			fmt.Sprintf("thread=%s id=%s", rootID, env.ID), now)
		verdict.Held = true
		return verdict, nil
	}
	return verdict, nil
}

// RecordHit notes a successful send for rate accounting. Call after insert.
func (g *Guard) RecordHit(sender string, now int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hits[sender] = append(g.hits[sender], now)
}

// prepareTaskDAG validates and normalizes the Run/DAG metadata of a new
// task: run existence/status, delegation depth, dependency existence and
// limits, and whether the delivery gate must start closed.
func (g *Guard) prepareTaskDAG(env *Envelope, verdict *Verdict) error {
	var run *store.Run
	if env.RunID != "" {
		r, err := g.st.GetRun(env.RunID)
		if err != nil {
			return err
		}
		if r == nil {
			return &Rejection{Code: "bad_message", Reason: "unknown run " + env.RunID}
		}
		if r.Status != "active" {
			return &Rejection{Code: "run_not_active", Reason: "run " + env.RunID + " is " + r.Status}
		}
		run = r
	}
	parent, parentMsg, err := g.parentTicket(env)
	if err != nil {
		return err
	}
	depth := 0
	if parent != nil {
		depth = parent.Depth + 1
		verdict.ParentTicketID = parent.ID
		if env.RunID == "" {
			env.RunID = parent.RunID
		}
		if env.ParentTaskID == "" && parentMsg != nil {
			env.ParentTaskID = parentMsg.ID
		}
		if env.WorkspaceHint == "" {
			env.WorkspaceHint = parent.WorkspaceHint
		}
	}
	// A child task inherits its parent's Run. Validate the inherited run
	// exactly like an explicit one so a cancelled run cannot grow silently.
	if run == nil && env.RunID != "" {
		r, err := g.st.GetRun(env.RunID)
		if err != nil {
			return err
		}
		if r == nil {
			return &Rejection{Code: "bad_message", Reason: "unknown run " + env.RunID}
		}
		if r.Status != "active" {
			return &Rejection{Code: "run_not_active", Reason: "run " + env.RunID + " is " + r.Status}
		}
		run = r
	}
	maxDepth := g.limits.MaxDelegationDepth
	if run != nil && run.MaxDepth > 0 && (maxDepth <= 0 || run.MaxDepth < maxDepth) {
		maxDepth = run.MaxDepth
	}
	if maxDepth > 0 && depth > maxDepth {
		return &Rejection{Code: "delegation_depth_exceeded",
			Reason: fmt.Sprintf("delegation depth %d exceeds max_delegation_depth %d", depth, maxDepth),
			Data:   map[string]any{"depth": depth, "max_depth": maxDepth}}
	}
	verdict.Depth = depth

	deps, err := normalizeDeps(env.DependsOn)
	if err != nil {
		return err
	}
	cond := strings.TrimSpace(env.DepCondition)
	if cond == "" {
		cond = "succeeded"
	}
	if cond != "succeeded" && cond != "settled" {
		return &Rejection{Code: "bad_message", Reason: "depends_on condition must be succeeded or settled"}
	}
	verdict.DepCondition = cond
	verdict.NormalizedDeps = deps

	if env.RunID != "" {
		nodes, err := g.st.CountRunTickets(env.RunID)
		if err != nil {
			return err
		}
		if g.limits.MaxDAGNodes > 0 && nodes+1 > g.limits.MaxDAGNodes {
			return &Rejection{Code: "dag_limit_exceeded",
				Reason: fmt.Sprintf("run has %d tickets; max_dag_nodes is %d", nodes, g.limits.MaxDAGNodes)}
		}
		edges, err := g.st.CountRunEdges(env.RunID)
		if err != nil {
			return err
		}
		if g.limits.MaxDAGEdges > 0 && edges+len(deps) > g.limits.MaxDAGEdges {
			return &Rejection{Code: "dag_limit_exceeded",
				Reason: fmt.Sprintf("run has %d edges; max_dag_edges is %d", edges, g.limits.MaxDAGEdges)}
		}
	}

	waiting := false
	for _, depID := range deps {
		dep, err := g.st.GetTicket(depID)
		if err != nil {
			return err
		}
		if dep == nil {
			return &Rejection{Code: "bad_dependency", Reason: fmt.Sprintf("unknown dependency ticket %d", depID)}
		}
		if cond == "settled" {
			if dep.State == "open" {
				waiting = true
			}
			continue
		}
		switch {
		case dep.State == "done" && dep.Stage == stages.Done:
			// satisfied
		case depFailed(dep):
			return &Rejection{Code: "dependency_failed",
				Reason: fmt.Sprintf("dependency ticket %d is %s/%s", depID, dep.State, dep.Stage)}
		default:
			waiting = true
		}
	}
	if waiting {
		verdict.DeliveryGate = "deps_waiting"
	}
	return nil
}

func normalizeDeps(in []int64) ([]int64, error) {
	seen := make(map[int64]bool, len(in))
	out := make([]int64, 0, len(in))
	for _, id := range in {
		if id <= 0 {
			return nil, &Rejection{Code: "bad_dependency", Reason: "dependency ticket id must be positive"}
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

func depFailed(t *store.Ticket) bool {
	if t == nil {
		return false
	}
	if t.State == "cancelled" || t.State == "failed" {
		return true
	}
	switch t.Stage {
	case stages.PersonFailed, stages.PersonCircuitBroken, stages.PersonDepFailed:
		return true
	}
	return false
}

// parentTicket resolves the nearest ancestor task/ticket. ParentTaskID wins
// over InReplyTo; a numeric ParentTaskID is also accepted as a ticket id so a
// console/curl caller can pass the projection id directly.
func (g *Guard) parentTicket(env *Envelope) (*store.Ticket, *store.Message, error) {
	ids := make([]string, 0, 2)
	if env.ParentTaskID != "" {
		ids = append(ids, env.ParentTaskID)
	}
	if env.InReplyTo != "" && env.InReplyTo != env.ParentTaskID {
		ids = append(ids, env.InReplyTo)
	}
	for _, id := range ids {
		if n, err := strconv.ParseInt(id, 10, 64); err == nil && n > 0 {
			if t, err := g.st.GetTicket(n); err != nil {
				return nil, nil, err
			} else if t != nil {
				return t, nil, nil
			}
		}
		seen := map[string]bool{}
		cur := id
		for depth := 0; depth < 64 && cur != ""; depth++ {
			if seen[cur] {
				break
			}
			seen[cur] = true
			msgs, err := g.st.GetByIDAnySender(cur)
			if err != nil {
				return nil, nil, err
			}
			if len(msgs) == 0 {
				break
			}
			m := msgs[0]
			for _, cand := range msgs {
				if cand.Kind == "task" {
					m = cand
					break
				}
			}
			if m.Kind == "task" {
				if t, err := g.st.GetTicket(m.Seq); err != nil {
					return nil, nil, err
				} else if t != nil {
					return t, m, nil
				}
			}
			if tid, err := g.st.MessageTicket(m.Seq); err != nil {
				return nil, nil, err
			} else if tid != 0 {
				if t, err := g.st.GetTicket(tid); err != nil {
					return nil, nil, err
				} else if t != nil {
					return t, m, nil
				}
			}
			cur = m.InReplyTo
		}
	}
	return nil, nil, nil
}

// taskOfResult returns the task a result directly answers, if any.
func (g *Guard) taskOfResult(env *Envelope) *store.Message {
	if env.InReplyTo == "" {
		return nil
	}
	msgs, err := g.st.GetByIDAnySender(env.InReplyTo)
	if err != nil {
		return nil
	}
	for _, m := range msgs {
		if m.Kind == "task" {
			return m
		}
	}
	return nil
}

// authoritativeAssignee is the latest live generation's assignee, falling
// back to the opening task's recipient for legacy rows with no assignment.
func (g *Guard) authoritativeAssignee(task *store.Message) string {
	if task == nil {
		return ""
	}
	latest, err := g.st.LatestAssignment(task.Seq)
	if err == nil && latest != nil && latest.Status != store.AssignmentEnded {
		return latest.Assignee
	}
	return task.Recipient
}

// checkDecisionGate blocks worker replies while a human decision is pending.
// status=cancelled and permission_decision remain allowed so an executor can
// stop cleanly or answer a separate execution-time approval request.
func (g *Guard) checkDecisionGate(env *Envelope, task *store.Message) error {
	if task == nil {
		return nil
	}
	if env.Kind != "result" && !(env.Kind == "status" && env.Status != "cancelled") {
		return nil
	}
	t, err := g.st.GetTicket(task.Seq)
	if err != nil {
		return err
	}
	if t == nil || t.DecisionGate != "pending" {
		return nil
	}
	return &Rejection{Code: "decision_gate_pending",
		Reason: "ticket decision gate is pending human approval",
		Data:   map[string]any{"ticket_id": t.ID, "decision_gate": "pending"}}
}

func fencedRejection(task *store.Message, latest *store.TicketAssignment, reason string) *Rejection {
	data := map[string]any{}
	if task != nil {
		data["ticket_id"] = task.Seq
	}
	if latest != nil {
		data["current_assignee"] = latest.Assignee
		data["generation"] = latest.FenceEpoch
	}
	return &Rejection{Code: "assignment_fenced", Reason: reason, Data: data}
}

// checkAssignmentFence fixes the reassignment authority inversion: after a
// reassign, the new generation owns the ticket and the old assignee is fenced
// with 409 assignment_fenced. A third party gets 403.
func (g *Guard) checkAssignmentFence(env *Envelope, task *store.Message) error {
	latest, err := g.st.LatestAssignment(task.Seq)
	if err != nil {
		return err
	}
	if latest == nil {
		return nil // legacy path: no ticket/assignment, keep task.Recipient rules
	}
	if env.Kind == "status" && env.Status == "cancelled" {
		if env.From == task.Sender {
			return nil
		}
		if latest.Status != store.AssignmentEnded && env.From == latest.Assignee {
			return nil
		}
		if env.From == task.Recipient {
			return fencedRejection(task, latest, "the previous assignee is fenced; only the current assignment may cancel")
		}
		if prior, _ := g.st.WasPriorAssignee(task.Seq, env.From); prior {
			return fencedRejection(task, latest, "this assignment generation has ended; cancel must come from the current owner")
		}
		return &Rejection{Code: "permission_not_authorized", Reason: "only the task sender or current assignee may cancel"}
	}
	if latest.Status == store.AssignmentEnded {
		return fencedRejection(task, latest, "the assignment generation has ended; wait for a reassign")
	}
	if env.From != latest.Assignee {
		if env.From == task.Recipient {
			return fencedRejection(task, latest, "the previous assignee is fenced; the current assignee owns this ticket")
		}
		if prior, _ := g.st.WasPriorAssignee(task.Seq, env.From); prior {
			return fencedRejection(task, latest, "this assignment generation has ended")
		}
		return &Rejection{Code: "permission_not_authorized",
			Reason: "write must come from the current assignee"}
	}
	if env.AssignmentID > 0 && env.AssignmentID != latest.ID {
		return fencedRejection(task, latest, fmt.Sprintf("assignment id %d is stale (current %d)", env.AssignmentID, latest.ID))
	}
	if env.FenceEpoch > 0 && env.FenceEpoch != latest.FenceEpoch {
		return fencedRejection(task, latest, fmt.Sprintf("fence epoch %d is stale (current %d)", env.FenceEpoch, latest.FenceEpoch))
	}
	return nil
}

func (g *Guard) findReplyParent(env *Envelope) (*store.Message, error) {
	parents, err := g.st.GetByIDAnySender(env.InReplyTo)
	if err != nil || len(parents) == 0 {
		return nil, err
	}
	for _, p := range parents {
		if p.Sender == env.To || env.To == "*" || p.Recipient == env.From || p.Recipient == "*" {
			return p, nil
		}
	}
	return parents[0], nil
}

func (g *Guard) resolveRoot(env *Envelope) (string, error) {
	// Rooms are one long conversation keyed by their alias (§6.8).
	if isRoomThread(env.To) {
		return env.To, nil
	}
	// Explicit replies on an operator DM keep the parent's operator round
	// thread (op/<peer>/<task_id> or legacy op/<peer>). Replies to a broadcast
	// task land in a per-peer round op/<peer>/<task_id> so broadcast handoffs
	// stay isolated from the legacy op/<peer> thread.
	if env.InReplyTo != "" && (env.From == auth.OperatorID || env.To == auth.OperatorID) {
		parent, err := g.findReplyParent(env)
		if err != nil {
			return "", err
		}
		if parent != nil {
			if parent.Recipient != "*" && isOperatorThread(parent.RootID) {
				return parent.RootID, nil
			}
			if parent.Recipient == "*" && env.To == auth.OperatorID {
				return "op/" + env.From + "/" + parent.ID, nil
			}
		}
	}
	// Each fresh operator task starts its own round thread & FIFO scope so a
	// single stalled task never blocks subsequent tasks or bloats one thread.
	if env.From == auth.OperatorID {
		if env.Kind == "task" {
			return "op/" + env.To + "/" + env.ID, nil
		}
		return "op/" + env.To, nil
	}
	if env.To == auth.OperatorID {
		return "op/" + env.From, nil
	}
	if env.InReplyTo != "" {
		parent, err := g.findReplyParent(env)
		if err != nil {
			return "", err
		}
		if parent != nil {
			if parent.RootID != "" {
				return parent.RootID, nil
			}
			return threadRootOf(parent), nil
		}
		// Unknown parent: start a thread keyed by the reply target so the
		// fuse still bounds it instead of silently forking.
		return env.From + "/" + env.InReplyTo, nil
	}
	return env.From + "/" + env.ID, nil
}

func threadRootOf(m *store.Message) string {
	if m.RootID != "" {
		return m.RootID
	}
	return m.Sender + "/" + m.ID
}

// isPeerIdentity reports whether id is a registered-peer-shaped identity
// rather than one of the reserved routing identities.
func isPeerIdentity(id string) bool {
	switch id {
	case "", auth.OperatorID, auth.SystemID, "*":
		return false
	}
	return !strings.HasPrefix(id, "grp_")
}

// isPeerTaskTarget reports whether a task is delegation to another peer. It
// deliberately treats an unregistered direct recipient as a peer target: the
// Ticket projection keeps that work item and shows the assignee offline, so
// the policy must cover it too.
func isPeerTaskTarget(to string) bool { return isPeerIdentity(to) }

// rateCheck implements a sliding-window limiter: RatePerMinute sends per
// 60s with a burst of 10. Returns (retryAfterSecs, limited).
func (g *Guard) rateCheck(sender string, now int64) (int, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	window := g.hits[sender]
	kept := window[:0]
	for _, t := range window {
		if now-t < 60 {
			kept = append(kept, t)
		}
	}
	g.hits[sender] = kept
	limit := g.limits.RatePerMinute
	if limit <= 0 {
		limit = 60
	}
	// Burst allowance: first 10 sends in a window always pass so interactive
	// use never trips on a short burst; the per-minute cap applies after.
	if len(kept) < 10 {
		return 0, false
	}
	if len(kept) >= limit {
		retry := int(60 - (now - kept[0]))
		if retry < 1 {
			retry = 1
		}
		return retry, true
	}
	return 0, false
}

// ---- loop heuristic (DESIGN §6.2) ----

var ackOnlyTokens = map[string]bool{
	"received": true, "收到": true, "ack": true, "ok": true, "👍": true,
	"gotit": true, "got it": true, "noted": true, "roger": true,
	"copy": true, "confirmed": true, "确认": true, "收到谢谢": true,
}

// normalize strips whitespace/punctuation and lowercases for dup comparison.
func normalize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isAckOnly(payload string) bool {
	n := normalize(payload)
	if ackOnlyTokens[n] {
		return true
	}
	// Short payloads (<8 runes after normalize) that carry no content words.
	if len([]rune(n)) <= 6 {
		return true
	}
	return false
}

func (g *Guard) loopCheck(rootID string, env *Envelope) *Rejection {
	// The heuristic exists for assistant-to-assistant courtesy loops. The
	// reserved operator identity is the human at the console and system is
	// the relay itself, so neither can acknowledge forever. Exempt messages
	// they sent — and messages whose most recent thread neighbour is one of
	// them — from the whole heuristic (duplicate/ack/alternating); the hard
	// fuse and rate limiter still bound every send.
	if !isPeerIdentity(env.From) {
		return nil
	}
	last, err := g.st.LastNInThread(rootID, 5)
	if err != nil || len(last) == 0 {
		return nil
	}
	if !isPeerIdentity(last[len(last)-1].Sender) {
		return nil
	}
	norm := normalize(env.Payload)
	for _, m := range last {
		if normalize(m.Payload) == norm && norm != "" {
			return &Rejection{Code: "loop_guard",
				Reason: "identical payload already present in this thread; on 409 do not retry — summarize and escalate to your human"}
		}
	}
	// Pure-ack following a pure-ack: courtesy ping-pong with no content.
	if isAckOnly(env.Payload) && isAckOnly(last[len(last)-1].Payload) {
		return &Rejection{Code: "loop_guard",
			Reason: "consecutive acknowledgement-only messages look like an LLM courtesy loop; stop and escalate to your human"}
	}
	// Alternating A→B→A→B with no payload growth across 4 hops.
	if len(last) >= 3 {
		chain := append(append([]*store.Message{}, last...), &store.Message{Sender: env.From, Payload: env.Payload})
		if len(chain) >= 4 {
			tail := chain[len(chain)-4:]
			senders := map[string]bool{tail[0].Sender: true, tail[1].Sender: true}
			if len(senders) == 2 &&
				tail[0].Sender == tail[2].Sender &&
				tail[1].Sender == tail[3].Sender &&
				tail[0].Sender != tail[1].Sender {
				maxLen, minLen := 0, -1
				for _, m := range tail {
					l := len([]rune(m.Payload))
					if l > maxLen {
						maxLen = l
					}
					if minLen < 0 || l < minLen {
						minLen = l
					}
				}
				if maxLen-minLen < 16 {
					return &Rejection{Code: "loop_guard",
						Reason: "alternating A→B→A→B with no new content across 4 hops; stop and escalate to your human"}
				}
			}
		}
	}
	return nil
}

// ---- permission handshake validation (DESIGN §6.5) ----

func isHandshakeKind(kind string) bool {
	return kind == "status" || kind == "permission_request" || kind == "permission_decision"
}

// validHandshakeStatuses is the status value vocabulary for kind=status.
var validHandshakeStatuses = map[string]bool{
	"started": true, "progress": true, "blocked": true, "resumed": true, "cancelled": true,
	"waiting": true, "ready": true, "failed": true, "dropped": true,
}

// taskOf finds the task message a handshake refers to. For status and
// permission_request, InReplyTo names the task id; for permission_decision
// it names the request message id, whose own InReplyTo names the task.
func (g *Guard) taskOf(env *Envelope) *store.Message {
	msgs, err := g.st.GetByIDAnySender(env.InReplyTo)
	if err != nil || len(msgs) == 0 {
		return nil
	}
	if env.Kind == "permission_decision" {
		for _, m := range msgs {
			if m.Kind != "permission_request" {
				continue
			}
			tasks, err := g.st.GetByIDAnySender(m.InReplyTo)
			if err != nil || len(tasks) == 0 {
				return nil
			}
			return tasks[0]
		}
		return nil
	}
	return msgs[0]
}

// checkHandshake enforces reference integrity, direction rules, permission
// lifecycle (first decision wins, expiry is fail-closed), the open-request
// cap, and the progress throttle. RequiresApproval is refused on handshake
// kinds: pre-send approval and execution approval are separate gates.
func (g *Guard) checkHandshake(env *Envelope, rootID string, now int64) error {
	if env.RequiresApproval {
		return &Rejection{Code: "bad_message", Reason: "requires_approval is not allowed on handshake kinds"}
	}
	if env.InReplyTo == "" {
		return &Rejection{Code: "bad_permission_ref", Reason: "in_reply_to is required on handshake kinds"}
	}
	task := g.taskOf(env)
	if task == nil || task.Kind != "task" {
		return &Rejection{Code: "bad_permission_ref", Reason: "in_reply_to does not reference a task"}
	}
	// Handshakes are a 1:1 contract (§6.5): a task addressed to a room has N
	// possible respondents, so the direction rules ("from the task recipient
	// back to its sender") cannot apply. Ask the operator in a DM instead.
	if isRoomThread(task.Recipient) {
		return &Rejection{Code: "bad_permission_ref",
			Reason: "tasks addressed to a room have no 1:1 handshake; DM the operator (to=" + auth.OperatorID + ") instead"}
	}
	if task.Recipient == "*" {
		return &Rejection{Code: "bad_permission_ref",
			Reason: "broadcast tasks have no 1:1 handshake; reply with kind=result to the sender instead"}
	}
	if task.RootID != "" && rootID != task.RootID {
		return &Rejection{Code: "bad_permission_ref", Reason: "handshake is in a different thread than its task"}
	}
	// Assignment generation fence (ADR-0009 §2): the latest live generation
	// owns the ticket. This runs before the direction rules so an old assignee
	// gets 409 assignment_fenced, not a misleading 403.
	if env.Kind == "status" || env.Kind == "permission_request" {
		if err := g.checkAssignmentFence(env, task); err != nil {
			return err
		}
	}
	if err := g.checkDecisionGate(env, task); err != nil {
		return err
	}
	assignee := g.authoritativeAssignee(task)
	switch env.Kind {
	case "status":
		if !validHandshakeStatuses[env.Status] {
			return &Rejection{Code: "bad_message", Reason: "status must be started|progress|blocked|resumed|cancelled|waiting|ready|failed|dropped"}
		}
		if env.Status == "cancelled" {
			// Either side may cancel: the task sender or its recipient.
			if env.From != task.Sender && env.From != assignee {
				return &Rejection{Code: "permission_not_authorized",
					Reason: "only the task sender or current assignee may cancel"}
			}
			if done, err := g.st.HasTaskTerminal(env.From, env.InReplyTo); err != nil {
				return err
			} else if done {
				return &Rejection{Code: "status_already_terminal",
					Reason: "task already has a terminal result or cancellation from this sender"}
			}
			return nil
		}
		// Lifecycle signals come from the task recipient (B) only.
		if env.From != assignee || env.To != task.Sender {
			return &Rejection{Code: "permission_not_authorized",
				Reason: "lifecycle status must flow from the current assignee back to the task sender"}
		}
		if env.Status == "started" {
			if done, err := g.st.HasTaskTerminal(env.From, env.InReplyTo); err != nil {
				return err
			} else if done {
				return &Rejection{Code: "status_already_terminal",
					Reason: "task already has a terminal result or cancellation from this sender"}
			}
			cnt, err := g.st.CountTaskStatus(rootID, env.From, env.InReplyTo, "started")
			if err != nil {
				return err
			}
			if cnt >= 3 {
				return &Rejection{Code: "status_throttled",
					Reason: "started status limit reached for this task"}
			}
			if cnt >= 1 {
				last, err := g.st.LastTaskHandshakeTs(env.From, env.InReplyTo, "started")
				if err != nil {
					return err
				}
				if last != 0 && now-last < 600 {
					return &Rejection{Code: "status_throttled",
						Reason: "duplicate started status within 10 minutes"}
				}
			}
		}
		if env.Status == "progress" && g.limits.ProgressThrottleSecs > 0 {
			last, err := g.st.LastHandshakeTs(rootID, env.From, "progress")
			if err != nil {
				return err
			}
			if last != 0 && now-last < g.limits.ProgressThrottleSecs {
				return &Rejection{Code: "progress_throttled",
					Reason: fmt.Sprintf("progress updates throttled: one per %d seconds per thread", g.limits.ProgressThrottleSecs)}
			}
		}
		return nil
	case "permission_request":
		// Requests come from the task recipient (B) back to its sender (A).
		if env.From != assignee || env.To != task.Sender {
			return &Rejection{Code: "permission_not_authorized",
				Reason: "permission requests must flow from the current assignee back to the task sender"}
		}
		if g.limits.MaxOpenPermissions > 0 {
			n, err := g.st.CountOpenPermissions(rootID, now)
			if err != nil {
				return err
			}
			if n >= g.limits.MaxOpenPermissions {
				return &Rejection{Code: "permission_rate_limited",
					Reason: fmt.Sprintf("too many open permission requests in thread %s", rootID)}
			}
		}
		return nil
	case "permission_decision":
		if env.Decision != "allow" && env.Decision != "deny" {
			return &Rejection{Code: "bad_message", Reason: "decision must be allow|deny"}
		}
		pr, err := g.st.GetPermissionRequest(env.InReplyTo)
		if err != nil {
			return err
		}
		if pr == nil {
			return &Rejection{Code: "bad_permission_ref", Reason: "unknown permission request"}
		}
		// Only the request's approver (A) may decide.
		if env.From != pr.Approver || env.To != pr.Requester {
			return &Rejection{Code: "permission_not_authorized",
				Reason: "only the requested approver may decide"}
		}
		if pr.Status != "pending" {
			// Same value re-sent: let the queue layer answer idempotently
			// with the original decision seq. Conflicting flips stop here.
			if (pr.Status == "allowed") != (env.Decision == "allow") {
				return &Rejection{Code: "permission_already_decided", Reason: "request already decided"}
			}
			return nil
		}
		if now >= pr.ExpiresAt {
			return &Rejection{Code: "permission_expired", Reason: "request expired; the recipient must treat it as denied"}
		}
		return nil
	}
	return nil
}

// isRoomThread reports whether a thread key or target names a room.
func isRoomThread(s string) bool { return strings.HasPrefix(s, "grp_") }

// isOperatorThread reports whether a thread key is an operator DM (op/<peer>).
func isOperatorThread(s string) bool { return strings.HasPrefix(s, "op/") }

// checkRoomTarget validates a send addressed to a room (§6.8): the room must
// exist and be open, and the sender must be a member. The operator (console)
// may post into any room. A non-member gets 403 (identity misuse), an unknown
// or archived room 400 — never a silent black hole, which is what a typo in a
// room alias would otherwise produce.
func (g *Guard) checkRoomTarget(env *Envelope) error {
	if !isRoomThread(env.To) {
		return nil
	}
	room, err := g.st.GetRoom(env.To)
	if err != nil {
		return err
	}
	if room == nil {
		return &Rejection{Code: "bad_message", Reason: "unknown room " + env.To}
	}
	if room.ArchivedAt != 0 {
		return &Rejection{Code: "bad_message", Reason: "room " + env.To + " is archived"}
	}
	// The relay's own identities speak in every room: the console operator
	// (the human) and system notices (roster changes).
	if env.From == auth.OperatorID || env.From == auth.SystemID {
		return nil
	}
	member, err := g.st.IsRoomMember(env.To, env.From)
	if err != nil {
		return err
	}
	if !member {
		return &Rejection{Code: "permission_not_authorized",
			Reason: fmt.Sprintf("sender %s is not a member of room %s", env.From, env.To)}
	}
	return nil
}

// ResetFuse is the admin "reset fuse" action: it moves the watermark to the
// current max so history is kept but accounting restarts (DESIGN §6.1).
func (g *Guard) ResetFuse(rootID string, now int64) error {
	maxSeq, err := g.st.MaxSeq()
	if err != nil {
		return err
	}
	if err := g.st.SetFuseWatermark(rootID, maxSeq); err != nil {
		return err
	}
	return g.st.AppendAudit("admin", "fuse.reset", "thread="+rootID, now)
}
