package work

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AlixWang/agent-relay/internal/stages"
	"github.com/AlixWang/agent-relay/internal/store"
)

// TicketView is a store.Ticket plus the presence-dependent fields the console
// needs. EffectiveStage is not persisted because presence and lease deadlines
// change at any time.
type TicketView struct {
	store.Ticket
	EffectiveStage string                      `json:"effective_stage"`
	Attention      bool                        `json:"attention"`
	AssigneeOnline bool                        `json:"assignee_online"`
	LeaseExpired   bool                        `json:"lease_expired,omitempty"`
	Assignment     *store.TicketAssignment     `json:"assignment,omitempty"`
	Assignments    []*store.TicketAssignment   `json:"assignments,omitempty"`
	Subscriptions  []*store.TicketSubscription `json:"subscriptions,omitempty"`
	Mandate        *store.Mandate              `json:"mandate,omitempty"`
	Deps           []*store.TicketDep          `json:"deps,omitempty"`
	// Liveness is the tri-state executor evidence (ADR-0009 §5):
	// live|exited|unverifiable. unverifiable never triggers a reassignment.
	Liveness       string `json:"liveness"`
	LivenessReason string `json:"liveness_reason,omitempty"`
}

// Service owns the message → ticket projection loop.
type Service struct {
	st            store.Store
	onlineSecs    int64
	ticketTTLDays int
	policyVersion string
	now           func() int64

	mu          sync.RWMutex
	ready       bool
	lastErr     string
	cursor      int64
	lastRefresh int64

	// wake is an event-driven poke: a new message becomes a work item in
	// milliseconds instead of waiting for the 2s fallback tick. Capacity 1
	// coalesces bursts; the ticker remains the liveness floor for lease
	// expiry and the 30s open-ticket refresh.
	wake chan struct{}

	// Phase 2/3 orchestration wiring. maxDispatchFailures=0 falls back to 3;
	// maxDAGEdges=0 means unlimited (config supplies the default).
	maxDispatchFailures int
	maxDAGEdges         int
	livePeers           func() map[string]bool
	// OnTaskUnblocked is called outside the store transaction when a DAG gate
	// opens, so the gateway can wake the assignee without holding SQL locks.
	OnTaskUnblocked func(ticketID int64, assignee, threadRoot string)
}

// New creates a projection service. onlineSecs is the presence window used
// only for the person/offline display overlay.
func New(st store.Store, onlineSecs int64) *Service {
	return &Service{
		st:                  st,
		onlineSecs:          onlineSecs,
		now:                 func() int64 { return time.Now().Unix() },
		wake:                make(chan struct{}, 1),
		maxDispatchFailures: 3,
	}
}

// SetPolicyVersion records the deterministic admission policy version on
// newly projected tickets. It must be called before Start/Rebuild.
func (s *Service) SetPolicyVersion(v string) { s.policyVersion = v }

// SetTicketTTLDays configures ended-ticket pruning right after Rebuild so
// expired historical tickets are not rebuilt on boot only to be pruned 5m later.
func (s *Service) SetTicketTTLDays(days int) { s.ticketTTLDays = days }

// SetMaxDispatchFailures configures the consecutive-failure circuit breaker.
func (s *Service) SetMaxDispatchFailures(n int) {
	if n > 0 {
		s.maxDispatchFailures = n
	}
}

// SetLivePeersFunc wires the SSE hub's live-peer snapshot for liveness
// decoration. Nil means "no live evidence" (presence/lease still count).
func (s *Service) SetLivePeersFunc(fn func() map[string]bool) { s.livePeers = fn }

// SetMaxDAGEdges bounds the edges of one Run when adding a dependency through
// the service. Zero means unlimited (the guard still enforces the configured
// cap on task sends).
func (s *Service) SetMaxDAGEdges(n int) {
	if n > 0 {
		s.maxDAGEdges = n
	}
}

// Start rebuilds the projection in the background and then runs a 2 second
// pass loop. It never blocks the relay's HTTP server; projection is a read
// model and must not affect message delivery.
func (s *Service) Start(ctx context.Context) {
	go func() {
		for {
			if err := s.Rebuild(ctx); err != nil {
				s.setErr(err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(60 * time.Second):
					continue
				}
			}
			break
		}
		s.loop(ctx)
	}()
}

// Rebuild clears and replays the whole message log. Safe to call repeatedly.
func (s *Service) Rebuild(ctx context.Context) error {
	s.mu.Lock()
	s.ready = false
	s.lastErr = ""
	s.mu.Unlock()
	if err := s.st.ResetTickets(); err != nil {
		return fmt.Errorf("reset tickets: %w", err)
	}
	start := time.Now()
	var after int64
	var messages int
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		msgs, err := s.st.MessagesAfter(after, 500)
		if err != nil {
			return fmt.Errorf("scan messages after %d: %w", after, err)
		}
		if len(msgs) == 0 {
			break
		}
		for _, m := range msgs {
			if err := s.project(m); err != nil {
				return fmt.Errorf("project seq %d: %w", m.Seq, err)
			}
			messages++
			after = m.Seq
		}
	}
	maxSeq, err := s.st.MaxSeq()
	if err != nil {
		return fmt.Errorf("max seq: %w", err)
	}
	_, _ = s.st.PruneOrphanTickets()
	if s.ticketTTLDays > 0 {
		_, _ = s.st.PruneTickets(s.now() - int64(s.ticketTTLDays)*86400)
	}
	if _, err := s.st.ExpireAssignmentLeasesWithTickets(s.now(), s.failureLimit()); err != nil {
		return fmt.Errorf("expire assignment leases: %w", err)
	}
	_ = s.ReconcileWaitingDeps(s.now())
	tickets, mappings, _ := s.st.TicketStats()
	s.mu.Lock()
	s.cursor = after
	s.ready = true
	s.lastErr = ""
	s.lastRefresh = s.now()
	s.mu.Unlock()
	log.Printf("work: rebuilt tickets=%d mappings=%d messages=%d cursor=%d duration=%s",
		tickets, mappings, messages, maxSeq, time.Since(start).Round(time.Millisecond))
	return nil
}

func (s *Service) loop(ctx context.Context) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	wake := s.wakeChan()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			if err := s.Pass(ctx); err != nil {
				s.setErr(err)
				log.Printf("work: pass: %v", err)
			}
		case <-t.C:
			if err := s.Pass(ctx); err != nil {
				s.setErr(err)
				log.Printf("work: pass: %v", err)
			}
		}
	}
}

// wakeChan returns the wake channel, initializing it for a zero-value
// Service. All access goes through mu so a concurrent Notify is safe.
func (s *Service) wakeChan() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	return s.wake
}

// Notify asks the projector to run a pass now. Non-blocking and idempotent:
// a burst of messages coalesces into one pass, which drains the whole backlog.
func (s *Service) Notify() {
	if s == nil {
		return
	}
	wake := s.wakeChan()
	select {
	case wake <- struct{}{}:
	default:
	}
}

// Pass projects new messages and periodically refreshes open tickets for
// events that do not insert a message (approval, permission expiry).
func (s *Service) Pass(ctx context.Context) error {
	s.mu.RLock()
	cursor := s.cursor
	lastRefresh := s.lastRefresh
	s.mu.RUnlock()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		msgs, err := s.st.MessagesAfter(cursor, 500)
		if err != nil {
			return fmt.Errorf("scan after %d: %w", cursor, err)
		}
		if len(msgs) == 0 {
			break
		}
		for _, m := range msgs {
			if err := s.project(m); err != nil {
				return fmt.Errorf("project seq %d: %w", m.Seq, err)
			}
			cursor = m.Seq
			s.mu.Lock()
			s.cursor = cursor
			s.mu.Unlock()
		}
	}
	if _, err := s.st.ExpireAssignmentLeasesWithTickets(s.now(), s.failureLimit()); err != nil {
		return fmt.Errorf("expire assignment leases: %w", err)
	}
	if err := s.ReconcileWaitingDeps(s.now()); err != nil {
		return fmt.Errorf("reconcile waiting deps: %w", err)
	}
	if s.now()-lastRefresh >= 30 {
		if err := s.RefreshOpen(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		s.lastRefresh = s.now()
		s.mu.Unlock()
	}
	s.mu.Lock()
	s.ready = true
	s.lastErr = ""
	s.mu.Unlock()
	return nil
}

// RefreshOpen recomputes every open ticket. This catches approval_state
// changes and expired permission requests that never created a message.
func (s *Service) RefreshOpen(ctx context.Context) error {
	ids, err := s.st.OpenTicketIDs()
	if err != nil {
		return fmt.Errorf("open ticket ids: %w", err)
	}
	for _, id := range ids {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if err := s.refresh(id); err != nil {
			return fmt.Errorf("refresh ticket %d: %w", id, err)
		}
	}
	return nil
}

func (s *Service) project(m *store.Message) error {
	if id, err := s.st.MessageTicket(m.Seq); err != nil {
		return err
	} else if id != 0 {
		return s.refresh(id)
	}
	if isEligibleTask(m) {
		if err := s.ensureTicket(m); err != nil {
			return err
		}
		return s.refresh(m.Seq)
	}
	if m.InReplyTo == "" {
		return nil
	}
	id, err := s.resolveParentTicket(m)
	if err != nil {
		return err
	}
	if id == 0 {
		return nil
	}
	if err := s.st.SetMessageTicket(m.Seq, id); err != nil {
		return err
	}
	return s.refresh(id)
}

func isEligibleTask(m *store.Message) bool {
	if m == nil || m.Kind != "task" || m.Sender == "system" {
		return false
	}
	if strings.HasPrefix(m.RootID, "verify/") {
		return false
	}
	switch {
	case m.Recipient == "*", m.Recipient == "operator", m.Recipient == "system":
		return false
	case strings.HasPrefix(m.Recipient, "grp_"):
		return false
	}
	return m.Recipient != ""
}

func (s *Service) ensureTicket(task *store.Message) error {
	t, err := s.st.GetTicket(task.Seq)
	if err != nil {
		return err
	}
	root := task.RootID
	if root == "" {
		root = task.Sender + "/" + task.ID
	}
	parentID, depth, inheritedRun, inheritedHint := s.parentMeta(task)
	if t == nil {
		stage := stages.Queued
		depsState := "ready"
		switch task.DeliveryGate {
		case "deps_waiting":
			stage = stages.WaitingDeps
			depsState = "waiting_deps"
		case "deps_failed":
			stage = stages.PersonDepFailed
			depsState = "dep_failed"
		}
		t = &store.Ticket{
			ID:             task.Seq,
			ThreadRoot:     root,
			Requester:      task.Sender,
			Assignee:       task.Recipient,
			State:          "open",
			Stage:          stage,
			CreatedAt:      task.CreatedAt,
			UpdatedAt:      task.CreatedAt,
			LastSeq:        task.Seq,
			RunID:          firstNonEmpty(task.RunID, inheritedRun),
			ParentTicketID: parentID,
			Depth:          depth,
			DepsState:      depsState,
			WorkspaceHint:  firstNonEmpty(task.WorkspaceHint, inheritedHint),
		}
		if err := s.st.CreateTicket(t); err != nil {
			return err
		}
	} else {
		// Rebuild path: keep the projected state, but fill orchestration
		// metadata that predates the column or was written by an older
		// projector. Never overwrite a live/circuit state with task defaults.
		changed := false
		if t.ThreadRoot == "" {
			t.ThreadRoot = root
			changed = true
		}
		if t.Assignee == "" {
			t.Assignee = task.Recipient
			changed = true
		}
		if t.RunID == "" {
			if v := firstNonEmpty(task.RunID, inheritedRun); v != "" {
				t.RunID = v
				changed = true
			}
		}
		if t.ParentTicketID == 0 && parentID != 0 {
			t.ParentTicketID = parentID
			t.Depth = depth
			changed = true
		}
		if t.WorkspaceHint == "" {
			if v := firstNonEmpty(task.WorkspaceHint, inheritedHint); v != "" {
				t.WorkspaceHint = v
				changed = true
			}
		}
		if t.DepsState == "" {
			t.DepsState = "ready"
			changed = true
		}
		// Keep the ticket gate in sync with the message barrier. A stale
		// ticket row must not make a gated message deliverable on rebuild.
		if !t.CircuitBroken && task.DeliveryGate == "deps_waiting" && t.DepsState != "waiting_deps" {
			t.DepsState = "waiting_deps"
			t.Stage = stages.WaitingDeps
			changed = true
		}
		if !t.CircuitBroken && task.DeliveryGate == "deps_failed" && t.DepsState != "dep_failed" {
			t.DepsState = "dep_failed"
			t.Stage = stages.PersonDepFailed
			changed = true
		}
		if changed {
			if err := s.st.UpdateTicket(t); err != nil {
				return err
			}
		}
	}
	if err := s.st.SetMessageTicket(task.Seq, task.Seq); err != nil {
		return err
	}
	if err := s.ensureTicketDeps(task, t); err != nil {
		return err
	}
	// Never re-arm a circuit-broken or closed ticket during a rebuild: a
	// missing assignment is legitimate there, and EnsureAssignment would
	// create a new generation behind the operator's back.
	if t.State == "open" && !t.CircuitBroken {
		if _, err := s.st.EnsureAssignment(store.AssignmentCommand{
			TicketID: task.Seq, Assignee: t.Assignee, Now: s.now(),
		}); err != nil {
			return err
		}
	}
	if m, err := s.st.GetMandate(task.Seq); err != nil {
		return err
	} else if m == nil {
		if err := s.st.CreateMandate(&store.Mandate{
			TicketID: task.Seq, PolicyVersion: s.policyVersion, Scope: "task",
			Requester: task.Sender, RequesterKind: requesterKind(task.Sender), CreatedAt: task.CreatedAt,
		}); err != nil {
			return err
		}
	}
	return s.st.SubscribeTicket(task.Seq, root, "own", s.now())
}

// parentMeta resolves the parent task's ticket metadata for a message. The
// message carries only parent_task_id, so a full Rebuild must re-derive the
// ticket id, depth and inherited run/workspace from it.
func (s *Service) parentMeta(task *store.Message) (parentID int64, depth int, runID, hint string) {
	if task == nil {
		return 0, 0, "", ""
	}
	parentRef := task.ParentTaskID
	if parentRef == "" {
		parentRef = task.InReplyTo
	}
	if parentRef == "" {
		return 0, 0, "", ""
	}
	if n, err := strconv.ParseInt(parentRef, 10, 64); err == nil && n > 0 {
		if t, err := s.st.GetTicket(n); err == nil && t != nil {
			return t.ID, t.Depth + 1, t.RunID, t.WorkspaceHint
		}
	}
	msgs, err := s.st.GetByIDAnySender(parentRef)
	if err != nil || len(msgs) == 0 {
		return 0, 0, "", ""
	}
	m := msgs[0]
	for _, cand := range msgs {
		if cand.Kind == "task" {
			m = cand
			break
		}
	}
	tid := m.Seq
	if m.Kind != "task" {
		if id, err := s.st.MessageTicket(m.Seq); err == nil && id != 0 {
			tid = id
		}
	}
	if t, err := s.st.GetTicket(tid); err == nil && t != nil {
		return t.ID, t.Depth + 1, t.RunID, t.WorkspaceHint
	}
	return 0, 0, "", ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ensureTicketDeps replays the message's depends_on_json into ticket_deps.
// ON CONFLICT DO NOTHING preserves the per-edge condition chosen when the
// dependency was first added.
func (s *Service) ensureTicketDeps(task *store.Message, t *store.Ticket) error {
	if task.DependsOnJSON == "" {
		return nil
	}
	var ids []int64
	if err := json.Unmarshal([]byte(task.DependsOnJSON), &ids); err != nil {
		return fmt.Errorf("ticket %d depends_on_json: %w", task.Seq, err)
	}
	if len(ids) == 0 {
		return nil
	}
	deps := make([]store.TicketDep, 0, len(ids))
	for _, id := range ids {
		deps = append(deps, store.TicketDep{
			TicketID: t.ID, DependsOnTicketID: id, Condition: "succeeded", CreatedAt: task.CreatedAt,
		})
	}
	return s.st.AddTicketDeps(t.ID, deps)
}

func (s *Service) resolveParentTicket(m *store.Message) (int64, error) {
	parentID := m.InReplyTo
	seenIDs := map[string]bool{}
	seenSeqs := map[int64]bool{}
	for depth := 0; depth < 64 && parentID != ""; depth++ {
		if seenIDs[parentID] {
			return 0, nil
		}
		seenIDs[parentID] = true
		cands, err := s.st.GetByIDAnySender(parentID)
		if err != nil {
			return 0, err
		}
		parent := pickParent(cands, m.RootID)
		if parent == nil || seenSeqs[parent.Seq] {
			return 0, nil
		}
		seenSeqs[parent.Seq] = true
		if id, err := s.st.MessageTicket(parent.Seq); err != nil {
			return 0, err
		} else if id != 0 {
			return id, nil
		}
		if isEligibleTask(parent) {
			if err := s.ensureTicket(parent); err != nil {
				return 0, err
			}
			return parent.Seq, nil
		}
		parentID = parent.InReplyTo
	}
	return 0, nil
}

func pickParent(cands []*store.Message, root string) *store.Message {
	if len(cands) == 0 {
		return nil
	}
	for _, m := range cands {
		if root != "" && m.RootID == root {
			return m
		}
	}
	return cands[0]
}

func (s *Service) refresh(id int64) error {
	task, err := s.st.GetBySeq(id)
	if err != nil || task == nil {
		return err
	}
	t, err := s.st.GetTicket(id)
	if err != nil {
		return err
	}
	if t == nil {
		return nil
	}
	now := s.now()
	msgs, err := s.st.TicketMessages(id, 2000)
	if err != nil {
		return err
	}
	hasOpen, err := s.st.TicketHasOpenPermission(id, now)
	if err != nil {
		return err
	}
	// A pending decision gate pauses the lease clock; resolving it resumes
	// the remaining time instead of expiring the ticket while the human thinks.
	if hasOpen || t.DecisionGate == "pending" {
		if err := s.st.PauseAssignmentLease(id, now); err != nil {
			return err
		}
	} else {
		if err := s.st.ResumeAssignmentLease(id, now); err != nil {
			return err
		}
	}
	latest, err := s.st.LatestAssignment(id)
	if err != nil {
		return err
	}
	// Generation scoping: after Reopen/Reassign, history older than the
	// generation's start_seq must not re-close the ticket or mark the new
	// pending assignment running. The first generation (StartSeq 0) keeps
	// the full history for backward compatibility.
	genMsgs := msgs
	if latest != nil && latest.AttemptNo > 1 && latest.StartSeq > 0 {
		genMsgs = make([]*store.Message, 0, len(msgs))
		genMsgs = append(genMsgs, task)
		for _, m := range msgs {
			if m.Seq > latest.StartSeq {
				genMsgs = append(genMsgs, m)
			}
		}
	}
	d := Derive(task, genMsgs, hasOpen)
	if latest != nil && d.UpdatedAt < latest.CreatedAt {
		d.UpdatedAt = latest.CreatedAt
	}
	decisionRejected := t.DecisionGate == "rejected"
	if decisionRejected {
		// A rejected Decision Gate is terminal. The store already ended the
		// assignment as decision_rejected; never overwrite that with the
		// generic ticket_closed reason below.
		d.State = "cancelled"
		d.Stage = stages.Cancelled
		if t.DecisionDecidedAt > d.EndedAt {
			d.EndedAt = t.DecisionDecidedAt
		}
		if t.EndedAt > d.EndedAt {
			d.EndedAt = t.EndedAt
		}
		if d.UpdatedAt < t.DecisionDecidedAt {
			d.UpdatedAt = t.DecisionDecidedAt
		}
	} else if t.DecisionGate == "pending" && d.State == "open" && !t.CircuitBroken {
		d.Stage = stages.PersonApproval
	}
	if t.CircuitBroken && d.State == "open" {
		d.Stage = stages.PersonCircuitBroken
	}
	t.ThreadRoot = task.RootID
	if t.ThreadRoot == "" {
		t.ThreadRoot = task.Sender + "/" + task.ID
	}
	t.Requester = task.Sender
	if t.Assignee == "" {
		t.Assignee = task.Recipient
	}
	if t.RunID == "" && task.RunID != "" {
		t.RunID = task.RunID
	}
	if t.DepsState == "" {
		t.DepsState = "ready"
	}
	t.State = d.State
	t.Stage = d.Stage
	t.UpdatedAt = d.UpdatedAt
	t.EndedAt = d.EndedAt
	t.LastSeq = d.LastSeq
	// The generation-scoped Derive may not see pre-start_seq rows; keep the
	// ticket cursor monotonic over the full log.
	if len(msgs) > 0 && msgs[len(msgs)-1].Seq > t.LastSeq {
		t.LastSeq = msgs[len(msgs)-1].Seq
	}
	if err := s.st.SubscribeTicket(id, t.ThreadRoot, "own", now); err != nil {
		return err
	}
	if m, err := s.st.GetMandate(id); err != nil {
		return err
	} else if m == nil {
		if err := s.st.CreateMandate(&store.Mandate{
			TicketID: id, PolicyVersion: s.policyVersion, Scope: "task",
			Requester: task.Sender, RequesterKind: requesterKind(task.Sender), CreatedAt: task.CreatedAt,
		}); err != nil {
			return err
		}
	}
	leaseExpired := leaseDead(latest, now)
	// Failure accounting is idempotent: RecordTicketFailure only counts the
	// first terminal failure of a generation (outcome='' guard), so the 30s
	// refresh cannot inflate the counter.
	if d.Stage == stages.PersonFailed && latest != nil && latest.Status != store.AssignmentEnded &&
		!leaseExpired && failureAfterAssignment(msgs, latest) {
		tripped, err := s.st.RecordTicketFailure(id, latest.ID, "failed", s.failureLimit(), now)
		if err != nil {
			return err
		}
		if tripped {
			t.CircuitBroken = true
			d.Stage = stages.PersonCircuitBroken
			t.Stage = d.Stage
		}
		// RecordTicketFailure mutated consecutive_failures/circuit_broken in
		// the database; reload so UpdateTicket cannot write the stale values
		// back over the increment.
		updated, err := s.st.GetTicket(id)
		if err != nil {
			return err
		}
		if updated != nil {
			t.ConsecutiveFailures = updated.ConsecutiveFailures
			t.CircuitBroken = updated.CircuitBroken
			if updated.CircuitBroken {
				d.Stage = stages.PersonCircuitBroken
				t.Stage = d.Stage
			}
		}
	}
	// A successful/ready/working signal resets the consecutive-failure
	// counter; only an explicit Reopen clears a tripped circuit.
	if !t.CircuitBroken && t.ConsecutiveFailures > 0 {
		switch {
		case d.Stage == stages.Working, d.Stage == stages.PersonReview,
			d.Stage == stages.Done, d.State == "done":
			t.ConsecutiveFailures = 0
			if latest != nil && latest.Status != store.AssignmentEnded {
				if err := s.st.ClearAssignmentOutcome(id, latest.ID); err != nil {
					return err
				}
			}
		}
	}
	if decisionRejected {
		// decision_rejected is the authoritative assignment ending reason.
	} else if d.State == "open" && !t.CircuitBroken && t.DepsState != "waiting_deps" && t.DepsState != "dep_failed" {
		// An expired lease is not silently re-armed: the operator must
		// reassign, and until then the ticket shows as person/offline.
		if !leaseExpired {
			if _, err := s.st.EnsureAssignment(store.AssignmentCommand{
				TicketID: id, Assignee: t.Assignee, Now: now,
			}); err != nil {
				return err
			}
			if d.Stage != stages.Queued && d.Stage != stages.PersonApproval &&
				d.Stage != stages.WaitingDeps && d.Stage != stages.PersonDepFailed {
				if err := s.st.MarkAssignmentRunning(id, now); err != nil {
					return err
				}
			}
		}
	} else if d.State != "open" {
		if err := s.st.EndAssignments(id, store.AssignmentReasonClosed, now); err != nil {
			return err
		}
	}
	if err := s.st.UpdateTicket(t); err != nil {
		return err
	}
	// A terminal/failed ticket can unblock (or fail) its downstream DAG.
	if d.State != "open" || d.Stage == stages.PersonFailed ||
		d.Stage == stages.PersonCircuitBroken || d.Stage == stages.PersonDepFailed {
		if err := s.ReconcileWaitingDeps(now); err != nil {
			return err
		}
		if err := s.RollupRunStatus(t.RunID, now); err != nil {
			return err
		}
	}
	return nil
}

// List returns a page of tickets with effective stages. Attention filtering
// includes the offline overlay, which is why it is applied after decoration.
func (s *Service) List(f store.TicketFilter, limit, offset int) ([]*TicketView, int, error) {
	if f.Stage == "attention" {
		f.Stage = ""
		f.State = "open"
		items, _, err := s.st.ListTickets(f, 200, 0)
		if err != nil {
			return nil, 0, err
		}
		views := s.decorate(items)
		filtered := make([]*TicketView, 0, len(views))
		for _, v := range views {
			if v.Attention {
				filtered = append(filtered, v)
			}
		}
		sortViews(filtered)
		total := len(filtered)
		return pageViews(filtered, limit, offset), total, nil
	}
	items, total, err := s.st.ListTickets(f, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	return s.decorate(items), total, nil
}

// Attention returns the highest-priority work waiting for a person.
func (s *Service) Attention(limit int) ([]*TicketView, int, error) {
	items, _, err := s.st.ListTickets(store.TicketFilter{State: "open"}, 200, 0)
	if err != nil {
		return nil, 0, err
	}
	views := s.decorate(items)
	out := make([]*TicketView, 0, len(views))
	for _, v := range views {
		if v.Attention {
			out = append(out, v)
		}
	}
	sortViews(out)
	total := len(out)
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, total, nil
}

// AttentionPage is one round-trip answer for the console's attention view:
// the items, their total, and the effective per-stage counts. Assembling it in
// the work service keeps the gateway out of ticket business logic.
type AttentionPage struct {
	Items  []*TicketView  `json:"items"`
	Total  int            `json:"total"`
	Counts map[string]int `json:"counts"`
}

// AttentionPage returns the highest-priority work waiting for a person plus
// the stage counts for the badges.
func (s *Service) AttentionPage(limit int) (*AttentionPage, error) {
	items, total, err := s.Attention(limit)
	if err != nil {
		return nil, err
	}
	counts, err := s.StageCounts()
	if err != nil {
		return nil, err
	}
	return &AttentionPage{Items: items, Total: total, Counts: counts}, nil
}

// StageCounts returns effective stage counts (presence + lease overlays).
func (s *Service) StageCounts() (map[string]int, error) {
	return s.st.TicketStageCounts(s.now(), s.onlineSecs)
}

// Get returns one ticket with the same presence/assignment decoration as List.
func (s *Service) Get(id int64) (*TicketView, error) {
	t, err := s.st.GetTicket(id)
	if err != nil || t == nil {
		return nil, err
	}
	v := s.decorate([]*store.Ticket{t})
	if len(v) == 0 {
		return nil, nil
	}
	return v[0], nil
}

// Subscribe adds a context/own subscription for the ticket's assignee. The
// privacy rule is enforced here as well as in the delivery query: the peer must
// already be a participant in the thread.
func (s *Service) Subscribe(id int64, peerID, threadRoot, mode string) (*TicketView, error) {
	t, err := s.st.GetTicket(id)
	if err != nil || t == nil {
		return nil, err
	}
	if t.Assignee != peerID {
		return nil, fmt.Errorf("ticket is assigned to another peer")
	}
	ok, err := s.st.PeerInThread(threadRoot, peerID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("peer is not a participant in thread %s", threadRoot)
	}
	if err := s.st.SubscribeTicket(id, threadRoot, mode, s.now()); err != nil {
		return nil, err
	}
	return s.Get(id)
}

func (s *Service) decorate(items []*store.Ticket) []*TicketView {
	now := s.now()
	out := make([]*TicketView, 0, len(items))
	if len(items) == 0 {
		return out
	}
	ids := make([]int64, 0, len(items))
	for _, t := range items {
		ids = append(ids, t.ID)
	}
	// Three batched queries instead of three per ticket: the console list is
	// the hot path and a 200-ticket page used to issue 600 queries.
	var livePeers map[string]bool
	if s.livePeers != nil {
		livePeers = s.livePeers()
	}
	assignmentsBy, _ := s.st.ListAssignmentsByTickets(ids)
	subsBy, _ := s.st.ListSubscriptionsByTickets(ids)
	mandatesBy, _ := s.st.ListMandatesByTickets(ids)
	depsBy, _ := s.st.ListTicketDepsByTickets(ids)
	for _, t := range items {
		assignments := assignmentsBy[t.ID]
		latest := (*store.TicketAssignment)(nil)
		if n := len(assignments); n > 0 {
			latest = assignments[n-1]
		}
		var current *store.TicketAssignment
		for i := len(assignments) - 1; i >= 0; i-- {
			if assignments[i].Status != store.AssignmentEnded {
				current = assignments[i]
				break
			}
		}
		leaseExpired := leaseDead(latest, now)
		stage, attention, online := EffectiveLease(t, leaseExpired, now, s.onlineSecs)
		liveness, reason := s.livenessFor(t, current, latest, leaseExpired, now, livePeers)
		v := &TicketView{
			Ticket: *t, EffectiveStage: stage, Attention: attention,
			AssigneeOnline: online, LeaseExpired: leaseExpired,
			Assignment: current, Assignments: assignments,
			Subscriptions: subsBy[t.ID], Mandate: mandatesBy[t.ID],
			Deps: depsBy[t.ID], Liveness: liveness, LivenessReason: reason,
		}
		out = append(out, v)
	}
	return out
}

func sortViews(v []*TicketView) {
	sort.SliceStable(v, func(i, j int) bool {
		wi, wj := stages.Rank(v[i].EffectiveStage), stages.Rank(v[j].EffectiveStage)
		if wi != wj {
			return wi < wj
		}
		return v[i].UpdatedAt > v[j].UpdatedAt
	})
}

func pageViews(v []*TicketView, limit, offset int) []*TicketView {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= len(v) {
		return []*TicketView{}
	}
	end := offset + limit
	if end > len(v) {
		end = len(v)
	}
	return v[offset:end]
}

func (s *Service) Counts() (*store.TicketCounts, error) {
	return s.st.TicketCounts(s.now(), s.onlineSecs)
}

// Ready reports whether the initial rebuild finished.
func (s *Service) Ready() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ready
}

// LastError returns the most recent projection error, if any.
func (s *Service) LastError() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastErr
}

func (s *Service) setErr(err error) {
	s.mu.Lock()
	s.lastErr = err.Error()
	s.mu.Unlock()
}

func requesterKind(sender string) string {
	switch sender {
	case "operator":
		return "operator"
	case "system":
		return "system"
	default:
		return "peer"
	}
}
