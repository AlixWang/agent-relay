package work

import (
	"fmt"

	"github.com/AlixWang/agent-relay/internal/stages"
	"github.com/AlixWang/agent-relay/internal/store"
)

// ErrCircuitBroken is returned by Reassign when the operator must use Reopen
// instead of silently re-arming a broken dispatch loop. It aliases the store
// sentinel so errors.Is works for callers that only know the store package.
var ErrCircuitBroken = store.ErrCircuitBroken

// RunView is the console/agent read shape of one Run: the run row, its
// projected tickets and the DAG edges.
type RunView struct {
	Run     *store.Run         `json:"run"`
	Tickets []*TicketView      `json:"tickets"`
	Deps    []*store.TicketDep `json:"deps"`
}

// failureLimit is the zero-value-safe circuit threshold (config defaults 3).
func (s *Service) failureLimit() int {
	if s.maxDispatchFailures > 0 {
		return s.maxDispatchFailures
	}
	return 3
}

// ReconcileWaitingDeps scans DAG-gated tickets and opens/fails their gates.
// The callback fires after the transaction commits so the gateway can wake
// the assignee without holding SQLite's single connection.
func (s *Service) ReconcileWaitingDeps(now int64) error {
	ids, err := s.st.WaitingDepTicketIDs()
	if err != nil {
		return err
	}
	for _, id := range ids {
		deps, err := s.st.TicketDeps(id)
		if err != nil {
			return err
		}
		if len(deps) == 0 {
			if err := s.st.SetTicketDepsState(id, "ready", "", stages.Queued, now); err != nil {
				return err
			}
			continue
		}
		allSatisfied, anyFailed := true, false
		for _, d := range deps {
			dep, err := s.st.GetTicket(d.DependsOnTicketID)
			if err != nil {
				return err
			}
			if dep == nil {
				anyFailed = true
				continue
			}
			if d.Condition == "settled" {
				if dep.State == "open" {
					allSatisfied = false
				}
				continue
			}
			switch {
			case dep.State == "done" && dep.Stage == stages.Done:
				// satisfied
			case ticketFailed(dep):
				anyFailed = true
			default:
				allSatisfied = false
			}
		}
		if anyFailed {
			if err := s.st.SetTicketDepsState(id, "dep_failed", "deps_failed", stages.PersonDepFailed, now); err != nil {
				return err
			}
			_ = s.st.AppendAudit("system", "task.deps_failed",
				fmt.Sprintf("ticket=%d deps_failed", id), now)
			continue
		}
		if !allSatisfied {
			continue
		}
		t, err := s.st.GetTicket(id)
		if err != nil {
			return err
		}
		if err := s.st.SetTicketDepsState(id, "ready", "", stages.Queued, now); err != nil {
			return err
		}
		_ = s.st.AppendAudit("system", "task.deps_unblocked",
			fmt.Sprintf("ticket=%d deps_ready", id), now)
		if s.OnTaskUnblocked != nil && t != nil {
			s.OnTaskUnblocked(id, t.Assignee, t.ThreadRoot)
		}
	}
	return nil
}

func ticketFailed(t *store.Ticket) bool {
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

// RollupRunStatus closes a Run once no ticket is open. A failed/cancelled
// ticket marks the run failed; otherwise it completed.
func (s *Service) RollupRunStatus(runID string, now int64) error {
	if runID == "" {
		return nil
	}
	run, err := s.st.GetRun(runID)
	if err != nil || run == nil {
		return err
	}
	if run.Status == "cancelled" {
		return nil
	}
	var all []*store.Ticket
	offset := 0
	for {
		items, total, err := s.st.ListTickets(store.TicketFilter{RunID: runID}, 200, offset)
		if err != nil {
			return err
		}
		all = append(all, items...)
		offset += len(items)
		if offset >= total || len(items) == 0 {
			break
		}
	}
	open, failed := false, false
	for _, t := range all {
		if t.State == "open" {
			open = true
			continue
		}
		if ticketFailed(t) || t.State == "cancelled" {
			failed = true
		}
	}
	if open {
		if run.Status != "active" {
			return s.st.UpdateRunStatus(runID, "active", now, 0)
		}
		return nil
	}
	status := "completed"
	if failed {
		status = "failed"
	}
	return s.st.UpdateRunStatus(runID, status, now, now)
}

// livenessFor computes the tri-state evidence (ADR-0009 §5). "unverifiable"
// is deliberately not "dead": it never triggers an automatic reassignment.
func (s *Service) livenessFor(t *store.Ticket, current, latest *store.TicketAssignment, leaseExpired bool, now int64, livePeers map[string]bool) (string, string) {
	if t == nil {
		return "unverifiable", "missing_ticket"
	}
	if t.State != "open" {
		return "exited", "terminal"
	}
	if t.DepsState == "waiting_deps" || t.Stage == stages.WaitingDeps {
		return "exited", "waiting_deps"
	}
	if current == nil {
		if latest != nil && latest.Status == store.AssignmentEnded {
			switch latest.EndedReason {
			case store.AssignmentReasonLease:
				return "unverifiable", "lease_expired"
			case store.AssignmentReasonAbandon:
				return "unverifiable", "abandoned"
			default:
				return "exited", latest.EndedReason
			}
		}
		return "unverifiable", "no_assignment"
	}
	if leaseExpired {
		return "unverifiable", "lease_expired"
	}
	live := false
	if livePeers[current.Assignee] {
		live = true
	}
	if t.AssigneeLastSeen > 0 && now-t.AssigneeLastSeen <= s.onlineSecs {
		live = true
	}
	if current.LastHeartbeatAt > 0 && now-current.LastHeartbeatAt <= s.onlineSecs {
		live = true
	}
	if live {
		return "live", "recent_evidence"
	}
	return "unverifiable", "no_recent_evidence"
}

// Claim runs the atomic claim state machine and returns the refreshed view.
func (s *Service) Claim(id int64, peerID string, leaseSecs int64) (*TicketView, error) {
	if _, err := s.st.ClaimTicket(id, peerID, leaseSecs, s.now()); err != nil {
		return nil, err
	}
	if err := s.refresh(id); err != nil {
		return nil, err
	}
	return s.Get(id)
}

// Renew extends the lease of the caller's current generation.
func (s *Service) Renew(id int64, peerID string, assignmentID, fenceEpoch, leaseSecs int64) (*TicketView, error) {
	if _, err := s.st.RenewAssignment(id, peerID, assignmentID, fenceEpoch, leaseSecs, s.now()); err != nil {
		return nil, err
	}
	if err := s.refresh(id); err != nil {
		return nil, err
	}
	return s.Get(id)
}

// Abandon ends the caller's assignment and counts one failure.
func (s *Service) Abandon(id int64) (*TicketView, error) {
	if _, err := s.st.AbandonAssignment(id, s.failureLimit(), s.now()); err != nil {
		return nil, err
	}
	if err := s.refresh(id); err != nil {
		return nil, err
	}
	return s.Get(id)
}

// Reopen is the operator reset after a circuit break.
func (s *Service) Reopen(id int64, assignee string, leaseSecs int64) (*TicketView, error) {
	if _, err := s.st.ReopenTicket(id, assignee, leaseSecs, s.now()); err != nil {
		return nil, err
	}
	if err := s.ReconcileWaitingDeps(s.now()); err != nil {
		return nil, err
	}
	if err := s.refresh(id); err != nil {
		return nil, err
	}
	return s.Get(id)
}

// AddDep adds one DAG edge. A cycle or a self-loop is rejected before the
// edge is written; a not-yet-satisfied dependency immediately gates delivery.
func (s *Service) AddDep(ticketID, dependsOnID int64, condition string) (*TicketView, error) {
	if condition == "" {
		condition = "succeeded"
	}
	if condition != "succeeded" && condition != "settled" {
		return nil, fmt.Errorf("bad_dependency: condition must be succeeded or settled")
	}
	t, err := s.st.GetTicket(ticketID)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, nil
	}
	if t.State != "open" {
		return nil, fmt.Errorf("%w: ticket is not open", store.ErrNotClaimable)
	}
	dep, err := s.st.GetTicket(dependsOnID)
	if err != nil {
		return nil, err
	}
	if dep == nil {
		return nil, fmt.Errorf("bad_dependency: unknown dependency ticket %d", dependsOnID)
	}
	cycle, err := s.st.HasDependencyCycle(ticketID, dependsOnID)
	if err != nil {
		return nil, err
	}
	if cycle {
		return nil, fmt.Errorf("cyclic_dependency: ticket %d already depends on %d", dependsOnID, ticketID)
	}
	now := s.now()
	if t.RunID != "" && s.maxDAGEdges > 0 {
		edges, err := s.st.CountRunEdges(t.RunID)
		if err != nil {
			return nil, err
		}
		if edges >= s.maxDAGEdges {
			return nil, fmt.Errorf("dag_limit_exceeded: run %s has %d edges; max_dag_edges is %d",
				t.RunID, edges, s.maxDAGEdges)
		}
	}
	if err := s.st.AddTicketDeps(ticketID, []store.TicketDep{{
		TicketID: ticketID, DependsOnTicketID: dependsOnID, Condition: condition, CreatedAt: now,
	}}); err != nil {
		return nil, err
	}
	satisfied := dep.State == "done" && dep.Stage == stages.Done
	if condition == "settled" {
		satisfied = dep.State != "open"
	}
	if !satisfied && t.CircuitBroken == false {
		if err := s.st.SetTicketDepsState(ticketID, "waiting_deps", "deps_waiting", stages.WaitingDeps, now); err != nil {
			return nil, err
		}
	}
	if err := s.ReconcileWaitingDeps(now); err != nil {
		return nil, err
	}
	return s.Get(ticketID)
}

// CreateRun records a new Run aggregate.
func (s *Service) CreateRun(r *store.Run) (*store.Run, error) {
	if r.CreatedAt == 0 {
		r.CreatedAt = s.now()
	}
	if r.UpdatedAt == 0 {
		r.UpdatedAt = r.CreatedAt
	}
	if err := s.st.CreateRun(r); err != nil {
		return nil, err
	}
	return s.st.GetRun(r.ID)
}

// GetRunView returns the run, its ticket views and DAG edges.
func (s *Service) GetRunView(id string) (*RunView, error) {
	run, err := s.st.GetRun(id)
	if err != nil || run == nil {
		return nil, err
	}
	views := []*TicketView{}
	offset := 0
	for {
		items, total, err := s.List(store.TicketFilter{RunID: id}, 200, offset)
		if err != nil {
			return nil, err
		}
		views = append(views, items...)
		offset += len(items)
		if offset >= total || len(items) == 0 {
			break
		}
	}
	deps, err := s.st.ListRunDeps(id)
	if err != nil {
		return nil, err
	}
	return &RunView{Run: run, Tickets: views, Deps: deps}, nil
}

// ListRuns pages the run aggregate list.
func (s *Service) ListRuns(status, participant string, limit, offset int) ([]*store.Run, error) {
	return s.st.ListRuns(status, participant, limit, offset)
}

// CancelRun closes every open ticket in the run and marks the run cancelled.
func (s *Service) CancelRun(id string) (*RunView, error) {
	now := s.now()
	ids, err := s.st.CancelRunTickets(id, now)
	if err != nil {
		return nil, err
	}
	if err := s.st.UpdateRunStatus(id, "cancelled", now, now); err != nil {
		return nil, err
	}
	for _, ticketID := range ids {
		_ = s.st.AppendAudit("operator", "run.ticket_cancelled",
			fmt.Sprintf("run=%s ticket=%d", id, ticketID), now)
	}
	_ = s.ReconcileWaitingDeps(now)
	return s.GetRunView(id)
}

// RunHasParticipant reports whether peerID coordinates the run or owns/requests
// one of its tickets. The agent-facing GET /runs/{id} uses it as the privacy
// predicate.
func (s *Service) RunHasParticipant(id, peerID string) (bool, error) {
	run, err := s.st.GetRun(id)
	if err != nil || run == nil {
		return false, err
	}
	if run.Coordinator == peerID {
		return true, nil
	}
	items, _, err := s.st.ListTickets(store.TicketFilter{RunID: id, Assignee: peerID}, 1, 0)
	if err != nil {
		return false, err
	}
	if len(items) > 0 {
		return true, nil
	}
	items, _, err = s.st.ListTickets(store.TicketFilter{RunID: id}, 200, 0)
	if err != nil {
		return false, err
	}
	for _, t := range items {
		if t.Requester == peerID {
			return true, nil
		}
	}
	return false, nil
}

// Reassign refuses to re-arm a circuit-broken ticket: the operator must use
// Reopen, which is audited as an explicit reset.
func (s *Service) Reassign(id int64, assignee string, leaseSecs int64) (*TicketView, error) {
	if t, err := s.st.GetTicket(id); err != nil {
		return nil, err
	} else if t == nil {
		return nil, nil
	} else if t.CircuitBroken {
		return nil, ErrCircuitBroken
	}
	if _, err := s.st.ReassignTicket(store.AssignmentCommand{
		TicketID: id, Assignee: assignee, LeaseSecs: leaseSecs, Now: s.now(),
	}); err != nil {
		return nil, err
	}
	if err := s.refresh(id); err != nil {
		return nil, err
	}
	return s.Get(id)
}

// assignmentDead reports a generation that ended without completing and must
// not be silently re-armed: an expired lease or an explicit abandon. Both
// surface as unverifiable until a human reassigns.
func assignmentDead(a *store.TicketAssignment) bool {
	if a == nil || a.Status != store.AssignmentEnded {
		return false
	}
	return a.EndedReason == store.AssignmentReasonLease ||
		a.EndedReason == store.AssignmentReasonAbandon
}

// leaseDead also catches a live assignment whose deadline passed before the
// next expiry sweep: the console must not show it as "live" in that window.
func leaseDead(a *store.TicketAssignment, now int64) bool {
	if assignmentDead(a) {
		return true
	}
	return a != nil && a.Status != store.AssignmentEnded && a.LeasePausedAt == 0 &&
		a.LeaseExpiresAt > 0 && now >= a.LeaseExpiresAt
}

// failureAfterAssignment reports whether the latest failed status was written
// by the current generation. Without this, reopening a ticket would re-count
// the old failure that caused the circuit in the first place. Timestamps are
// second-granular, so generations after the first require a strictly newer
// failure; the first generation accepts an equal second (task + failure in the
// same second is common).
func failureAfterAssignment(msgs []*store.Message, a *store.TicketAssignment) bool {
	if a == nil {
		return false
	}
	if a.AttemptNo > 1 && a.StartSeq > 0 {
		for _, m := range msgs {
			if m.Kind == "status" && m.Status == "failed" && m.Seq > a.StartSeq {
				return true
			}
		}
		return false
	}
	var latest int64
	for _, m := range msgs {
		if m.Kind == "status" && m.Status == "failed" && m.CreatedAt > latest {
			latest = m.CreatedAt
		}
	}
	if a.AttemptNo <= 1 {
		return latest >= a.CreatedAt
	}
	return latest > a.CreatedAt
}

// RequestDecisionGate asks a human to decide a ticket. The store pauses the
// active lease atomically; refresh then projects person/approval.
func (s *Service) RequestDecisionGate(id int64, requestedBy, reason string) (*TicketView, error) {
	if _, err := s.st.RequestDecisionGate(id, requestedBy, reason, s.now()); err != nil {
		return nil, err
	}
	if err := s.refresh(id); err != nil {
		return nil, err
	}
	return s.Get(id)
}

// DecideDecisionGate approves or rejects a pending gate. Approval resumes the
// paused lease; rejection is terminal and can fail downstream DAG tickets.
func (s *Service) DecideDecisionGate(id int64, approve bool, decidedBy, reason string) (*TicketView, error) {
	now := s.now()
	if _, err := s.st.DecideDecisionGate(id, approve, decidedBy, reason, now); err != nil {
		return nil, err
	}
	if err := s.refresh(id); err != nil {
		return nil, err
	}
	v, err := s.Get(id)
	if err != nil || v == nil {
		return v, err
	}
	if !approve {
		if err := s.ReconcileWaitingDeps(now); err != nil {
			return nil, err
		}
		if err := s.RollupRunStatus(v.RunID, now); err != nil {
			return nil, err
		}
	}
	return v, nil
}
