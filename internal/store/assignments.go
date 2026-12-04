package store

import (
	"database/sql"
	"errors"
)

// AssignmentStatus values. ended_reason records why a non-active row stopped
// being authoritative, so an expired lease is not silently re-armed by the
// next projector refresh.
const (
	AssignmentPending                = "pending"
	AssignmentRunning                = "running"
	AssignmentEnded                  = "ended"
	AssignmentReasonReassign         = "reassigned"
	AssignmentReasonLease            = "lease_expired"
	AssignmentReasonClosed           = "ticket_closed"
	AssignmentReasonAbandon          = "abandoned"
	AssignmentReasonCircuit          = "circuit_broken"
	AssignmentReasonRunCancel        = "run_cancelled"
	AssignmentReasonDecisionRejected = "decision_rejected"
)

// Sentinel errors returned by the claim/renew/abandon state machine. The
// gateway maps them to 409 with a stable code so an LLM can decide whether to
// wait, escalate, or stop.
var (
	ErrCircuitBroken        = errors.New("circuit_broken")
	ErrNotClaimable         = errors.New("not_claimable")
	ErrWaitingDeps          = errors.New("waiting_deps")
	ErrAssignmentFenced     = errors.New("assignment_fenced")
	ErrDecisionGateConflict = errors.New("decision_gate_conflict")
)

// TicketAssignment is one executor binding. A ticket can have several over
// time: reassignment ends the old row and starts a new pending one.
type TicketAssignment struct {
	ID              int64  `json:"id"`
	TicketID        int64  `json:"ticket_id"`
	Assignee        string `json:"assignee"`
	Status          string `json:"status"` // pending|running|ended
	LeaseExpiresAt  int64  `json:"lease_expires_at,omitempty"`
	EndedReason     string `json:"ended_reason,omitempty"`
	CreatedAt       int64  `json:"created_at"`
	StartedAt       int64  `json:"started_at,omitempty"`
	EndedAt         int64  `json:"ended_at,omitempty"`
	AttemptNo       int    `json:"attempt_no"`
	FenceEpoch      int64  `json:"fence_epoch"`
	Outcome         string `json:"outcome,omitempty"`
	LeasePausedAt   int64  `json:"lease_paused_at,omitempty"`
	LastHeartbeatAt int64  `json:"last_heartbeat_at,omitempty"`
	// StartSeq is the message-log position at which this generation began.
	// Generations after the first ignore older status/result rows when the
	// projector derives the current stage (so Reopen/Reassign cannot be
	// immediately re-closed by history).
	StartSeq int64 `json:"start_seq,omitempty"`
}

// AssignmentCommand bundles the ticket/assignee/lease tuple shared by
// EnsureAssignment and ReassignTicket. A bare (ticketID, assignee, now)
// triple repeated in three signatures was the data clump this replaces.
type AssignmentCommand struct {
	TicketID  int64
	Assignee  string
	LeaseSecs int64
	Now       int64
}

const assignmentSelect = `SELECT id,ticket_id,assignee,status,lease_expires_at,ended_reason,created_at,started_at,ended_at,
	attempt_no,fence_epoch,outcome,lease_paused_at,last_heartbeat_at,start_seq
	FROM ticket_assignments`

func scanAssignment(row rowScanner) (*TicketAssignment, error) {
	var a TicketAssignment
	if err := row.Scan(&a.ID, &a.TicketID, &a.Assignee, &a.Status, &a.LeaseExpiresAt,
		&a.EndedReason, &a.CreatedAt, &a.StartedAt, &a.EndedAt,
		&a.AttemptNo, &a.FenceEpoch, &a.Outcome, &a.LeasePausedAt, &a.LastHeartbeatAt,
		&a.StartSeq); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &a, nil
}

// insertAssignmentTx creates one assignment generation. attempt_no and
// fence_epoch are monotonic per ticket (first row = 1); the caller owns the
// transaction, so this helper never touches s.db.
func insertAssignmentTx(tx *sql.Tx, cmd AssignmentCommand, status string) (int64, error) {
	var prevAttempt, prevFence int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(attempt_no),0), COALESCE(MAX(fence_epoch),0)
		FROM ticket_assignments WHERE ticket_id=?`, cmd.TicketID).Scan(&prevAttempt, &prevFence); err != nil {
		return 0, err
	}
	attempt := prevAttempt + 1
	if attempt < 1 {
		attempt = 1
	}
	fence := prevFence + 1
	if fence < 1 {
		fence = 1
	}
	lease := int64(0)
	if cmd.LeaseSecs > 0 {
		lease = cmd.Now + cmd.LeaseSecs
	}
	started := int64(0)
	if status == AssignmentRunning {
		started = cmd.Now
	}
	startSeq := int64(0)
	if attempt > 1 {
		if err := tx.QueryRow(`SELECT COALESCE(MAX(seq),0) FROM messages`).Scan(&startSeq); err != nil {
			return 0, err
		}
	}
	res, err := tx.Exec(`INSERT INTO ticket_assignments(ticket_id,assignee,status,lease_expires_at,created_at,started_at,
		attempt_no,fence_epoch,last_heartbeat_at,start_seq)
		VALUES(?,?,?,?,?,?,?,?,?,?)`,
		cmd.TicketID, cmd.Assignee, status, lease, cmd.Now, started, attempt, fence, started, startSeq)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *sqliteStore) GetAssignment(id int64) (*TicketAssignment, error) {
	return scanAssignment(s.db.QueryRow(assignmentSelect+` WHERE id=?`, id))
}

// LatestAssignment returns the newest binding regardless of status, so the
// projector can distinguish "never assigned" from "lease expired".
func (s *sqliteStore) LatestAssignment(ticketID int64) (*TicketAssignment, error) {
	return scanAssignment(s.db.QueryRow(assignmentSelect+` WHERE ticket_id=? ORDER BY id DESC LIMIT 1`, ticketID))
}

// ListAssignments returns the full assignment history for one ticket.
func (s *sqliteStore) ListAssignments(ticketID int64) ([]*TicketAssignment, error) {
	rows, err := s.db.Query(assignmentSelect+` WHERE ticket_id=? ORDER BY id`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*TicketAssignment{}
	for rows.Next() {
		a, err := scanAssignment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// EnsureAssignment keeps the current binding in sync with the ticket's
// assignee. It is idempotent and is called by the projector on every refresh.
//
// A lease that already expired is deliberately not re-armed: renewal must be
// an explicit reassignment, otherwise the lease would mean nothing.
func (s *sqliteStore) EnsureAssignment(cmd AssignmentCommand) (*TicketAssignment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	latest, err := scanAssignment(tx.QueryRow(assignmentSelect+
		` WHERE ticket_id=? ORDER BY id DESC LIMIT 1`, cmd.TicketID))
	if err != nil {
		return nil, err
	}
	if latest != nil {
		if latest.Status != AssignmentEnded && latest.Assignee == cmd.Assignee {
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return latest, nil
		}
		if latest.Status == AssignmentEnded &&
			(latest.EndedReason == AssignmentReasonLease || latest.EndedReason == AssignmentReasonAbandon ||
				latest.EndedReason == AssignmentReasonCircuit || latest.EndedReason == AssignmentReasonRunCancel) &&
			latest.Assignee == cmd.Assignee {
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return nil, nil
		}
		if latest.Status != AssignmentEnded {
			if _, err := tx.Exec(`UPDATE ticket_assignments SET status='ended', ended_reason=?, ended_at=?
				WHERE id=? AND status != 'ended'`, AssignmentReasonReassign, cmd.Now, latest.ID); err != nil {
				return nil, err
			}
		}
	}
	id, err := insertAssignmentTx(tx, cmd, AssignmentPending)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetAssignment(id)
}

func (s *sqliteStore) MarkAssignmentRunning(ticketID, now int64) error {
	_, err := s.db.Exec(`UPDATE ticket_assignments SET status='running', started_at=?
		WHERE ticket_id=? AND status='pending'`, now, ticketID)
	return err
}

// EndAssignments closes every live binding for a ticket. reason is recorded so
// a later refresh can tell a normal close from an expired lease.
func (s *sqliteStore) EndAssignments(ticketID int64, reason string, now int64) error {
	if reason == "" {
		reason = AssignmentReasonClosed
	}
	_, err := s.db.Exec(`UPDATE ticket_assignments SET status='ended', ended_reason=?, ended_at=?
		WHERE ticket_id=? AND status != 'ended'`, reason, now, ticketID)
	return err
}

// ExpireAssignmentLeases ends every live binding whose lease deadline passed.
// The projector calls it on each refresh; the ticket is then shown as
// person/offline until an operator reassigns it.
func (s *sqliteStore) ExpireAssignmentLeases(now int64) (int64, error) {
	res, err := s.db.Exec(`UPDATE ticket_assignments SET status='ended', ended_reason=?, ended_at=?
		WHERE status != 'ended' AND lease_paused_at = 0 AND lease_expires_at > 0 AND lease_expires_at <= ?`,
		AssignmentReasonLease, now, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ReassignTicket ends the current binding(s) and starts a new pending one in a
// single transaction; the ticket id never changes. An empty lease means no
// deadline.
func (s *sqliteStore) ReassignTicket(cmd AssignmentCommand) (*TicketAssignment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE ticket_assignments SET status='ended', ended_reason=?, ended_at=?
		WHERE ticket_id=? AND status != 'ended'`, AssignmentReasonReassign, cmd.Now, cmd.TicketID); err != nil {
		return nil, err
	}
	id, err := insertAssignmentTx(tx, cmd, AssignmentPending)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE tickets SET assignee=?, updated_at=? WHERE id=?`, cmd.Assignee, cmd.Now, cmd.TicketID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetAssignment(id)
}

// batchChunk bounds one IN (...) list. SQLite's default parameter cap is 999;
// 400 keeps three such lists safely under it and is far above any console page.
const batchChunk = 400

// chunkIDs splits ids into deterministic chunks, dropping duplicates so one
// ticket never appears twice in a query.
func chunkIDs(ids []int64) [][]int64 {
	seen := make(map[int64]struct{}, len(ids))
	uniq := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniq = append(uniq, id)
	}
	var out [][]int64
	for len(uniq) > 0 {
		n := batchChunk
		if len(uniq) < n {
			n = len(uniq)
		}
		out = append(out, uniq[:n])
		uniq = uniq[n:]
	}
	return out
}

func idArgs(ids []int64) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}

// ListAssignmentsByTickets batch-loads assignment history for many tickets in
// one query per chunk. Rows are ordered by ticket_id, id so the caller sees the
// same history order ListAssignments would produce.
func (s *sqliteStore) ListAssignmentsByTickets(ticketIDs []int64) (map[int64][]*TicketAssignment, error) {
	out := map[int64][]*TicketAssignment{}
	for _, chunk := range chunkIDs(ticketIDs) {
		rows, err := s.db.Query(assignmentSelect+
			` WHERE ticket_id IN (`+placeholders(len(chunk))+`) ORDER BY ticket_id, id`,
			idArgs(chunk)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			a, err := scanAssignment(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[a.TicketID] = append(out[a.TicketID], a)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ClaimTicket is the atomic claim state machine (ADR-0009 §2). It only
// admits two transitions:
//
//	(a) no active assignment and the ticket is unassigned ("", "@pool", or
//	    already this peer) -> create a running generation;
//	(b) the current assignment is pending and belongs to this peer -> run it.
//
// An active assignment owned by someone else, or an ended (lease-expired /
// abandoned) generation, is never stolen: those need an operator reassign.
func (s *sqliteStore) ClaimTicket(ticketID int64, peerID string, leaseSecs, now int64) (*TicketAssignment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var state, assignee, depsState string
	var circuit int
	if err := tx.QueryRow(`SELECT state,assignee,deps_state,circuit_broken FROM tickets WHERE id=?`, ticketID).
		Scan(&state, &assignee, &depsState, &circuit); err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrNotClaimable
		}
		return nil, err
	}
	if state != "open" {
		return nil, ErrNotClaimable
	}
	if circuit != 0 {
		return nil, ErrCircuitBroken
	}
	if depsState != "" && depsState != "ready" {
		return nil, ErrWaitingDeps
	}
	latest, err := scanAssignment(tx.QueryRow(assignmentSelect+` WHERE ticket_id=? ORDER BY id DESC LIMIT 1`, ticketID))
	if err != nil {
		return nil, err
	}
	cmd := AssignmentCommand{TicketID: ticketID, Assignee: peerID, LeaseSecs: leaseSecs, Now: now}
	if latest == nil {
		if assignee != "" && assignee != "@pool" && assignee != peerID {
			return nil, ErrNotClaimable
		}
		id, err := insertAssignmentTx(tx, cmd, AssignmentRunning)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE tickets SET assignee=?, updated_at=? WHERE id=?`, peerID, now, ticketID); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return s.GetAssignment(id)
	}
	if latest.Status == AssignmentEnded {
		return nil, ErrNotClaimable
	}
	if latest.Assignee != peerID {
		// A pool ticket ("@pool" or unassigned) may be claimed by any peer
		// while its assignment is still pending. Anything else is owned.
		if latest.Status == AssignmentPending &&
			(latest.Assignee == "" || latest.Assignee == "@pool") &&
			(assignee == "" || assignee == "@pool" || assignee == peerID) {
			if _, err := tx.Exec(`UPDATE ticket_assignments SET assignee=? WHERE id=?`, peerID, latest.ID); err != nil {
				return nil, err
			}
			latest.Assignee = peerID
		} else {
			return nil, ErrNotClaimable
		}
	}
	if latest.Status == AssignmentRunning {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return latest, nil
	}
	lease := int64(0)
	if leaseSecs > 0 {
		lease = now + leaseSecs
	}
	if _, err := tx.Exec(`UPDATE ticket_assignments
		SET status='running', started_at=CASE WHEN started_at=0 THEN ? ELSE started_at END,
		    lease_expires_at=?, last_heartbeat_at=?
		WHERE id=? AND status='pending'`, now, lease, now, latest.ID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE tickets SET assignee=?, updated_at=? WHERE id=?`, peerID, now, ticketID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetAssignment(latest.ID)
}

// RenewAssignment extends a live lease. A supplied assignment id or fence
// epoch must match exactly; a stale generation is fenced, not renewed.
func (s *sqliteStore) RenewAssignment(ticketID int64, peerID string, assignmentID, fenceEpoch, leaseSecs, now int64) (*TicketAssignment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	latest, err := scanAssignment(tx.QueryRow(assignmentSelect+` WHERE ticket_id=? ORDER BY id DESC LIMIT 1`, ticketID))
	if err != nil {
		return nil, err
	}
	if latest == nil {
		return nil, ErrNotClaimable
	}
	// Generation identity is checked before liveness/ownership: a caller
	// holding a stale id/epoch must get assignment_fenced even if the latest
	// generation already ended or belongs to someone else.
	if (assignmentID > 0 && assignmentID != latest.ID) ||
		(fenceEpoch > 0 && fenceEpoch != latest.FenceEpoch) {
		return nil, ErrAssignmentFenced
	}
	priorCount := func() (int, error) {
		var n int
		err := tx.QueryRow(`SELECT COUNT(*) FROM ticket_assignments WHERE ticket_id=? AND assignee=?`,
			ticketID, peerID).Scan(&n)
		return n, err
	}
	if latest.Status == AssignmentEnded {
		if latest.Assignee == peerID {
			return nil, ErrAssignmentFenced
		}
		n, err := priorCount()
		if err != nil {
			return nil, err
		}
		if n > 0 {
			return nil, ErrAssignmentFenced
		}
		return nil, ErrNotClaimable
	}
	if latest.Assignee != peerID {
		n, err := priorCount()
		if err != nil {
			return nil, err
		}
		if n > 0 {
			return nil, ErrAssignmentFenced
		}
		return nil, ErrNotClaimable
	}
	lease := int64(0)
	if leaseSecs > 0 {
		lease = now + leaseSecs
	}
	if _, err := tx.Exec(`UPDATE ticket_assignments
		SET lease_expires_at=?, last_heartbeat_at=?, status='running',
		    started_at=CASE WHEN started_at=0 THEN ? ELSE started_at END
		WHERE id=?`, lease, now, now, latest.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetAssignment(latest.ID)
}

// AbandonAssignment ends the live assignment as abandoned and counts one
// failure toward the circuit breaker.
func (s *sqliteStore) AbandonAssignment(ticketID int64, maxFailures int, now int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	latest, err := scanAssignment(tx.QueryRow(assignmentSelect+` WHERE ticket_id=? AND status!='ended' ORDER BY id DESC LIMIT 1`, ticketID))
	if err != nil {
		return false, err
	}
	if latest == nil {
		return false, tx.Commit()
	}
	if _, err := tx.Exec(`UPDATE ticket_assignments
		SET status='ended', ended_reason=?, outcome=?, ended_at=?
		WHERE id=?`, AssignmentReasonAbandon, AssignmentReasonAbandon, now, latest.ID); err != nil {
		return false, err
	}
	tripped, err := bumpFailuresTx(tx, ticketID, maxFailures, now)
	if err != nil {
		return false, err
	}
	return tripped, tx.Commit()
}

// PauseAssignmentLease freezes the lease clock while a decision gate is
// pending. Repeated calls are idempotent.
func (s *sqliteStore) PauseAssignmentLease(ticketID, now int64) error {
	_, err := s.db.Exec(`UPDATE ticket_assignments SET lease_paused_at=?
		WHERE ticket_id=? AND status!='ended' AND lease_paused_at=0
		  AND lease_expires_at>?`,
		now, ticketID, now)
	return err
}

// ResumeAssignmentLease adds the paused interval back to the lease deadline.
func (s *sqliteStore) ResumeAssignmentLease(ticketID, now int64) error {
	_, err := s.db.Exec(`UPDATE ticket_assignments
		SET lease_expires_at=lease_expires_at + (? - lease_paused_at), lease_paused_at=0
		WHERE ticket_id=? AND status!='ended' AND lease_paused_at>0 AND lease_expires_at>0`,
		now, ticketID)
	return err
}

// ExpireAssignmentLeasesWithTickets is the projector's failure-aware lease
// sweep: each expired generation records outcome='lease_expired', increments
// the ticket's failure counter and trips the circuit at maxFailures. Paused
// leases are skipped.
func (s *sqliteStore) ExpireAssignmentLeasesWithTickets(now int64, maxFailures int) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id,ticket_id FROM ticket_assignments
		WHERE status!='ended' AND lease_paused_at=0 AND lease_expires_at>0 AND lease_expires_at<=?
		ORDER BY ticket_id,id`, now)
	if err != nil {
		return nil, err
	}
	type expired struct{ id, ticketID int64 }
	var list []expired
	for rows.Next() {
		var e expired
		if err := rows.Scan(&e.id, &e.ticketID); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	seen := map[int64]bool{}
	var ids []int64
	for _, e := range list {
		if _, err := tx.Exec(`UPDATE ticket_assignments
			SET status='ended', ended_reason=?, outcome=?, ended_at=?
			WHERE id=? AND status!='ended'`, AssignmentReasonLease, AssignmentReasonLease, now, e.id); err != nil {
			return nil, err
		}
		if _, err := bumpFailuresTx(tx, e.ticketID, maxFailures, now); err != nil {
			return nil, err
		}
		if !seen[e.ticketID] {
			seen[e.ticketID] = true
			ids = append(ids, e.ticketID)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// WasPriorAssignee reports whether peerID ever held a generation for the
// ticket. The guard uses it to distinguish "old owner writing after a
// reassign" (409 assignment_fenced) from an unrelated third party (403).
func (s *sqliteStore) WasPriorAssignee(ticketID int64, peerID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM ticket_assignments WHERE ticket_id=? AND assignee=?`,
		ticketID, peerID).Scan(&n)
	return n > 0, err
}

// ClearAssignmentOutcome re-arms failure accounting for one live generation.
// The projector calls it when a success/ready signal resets the ticket's
// consecutive-failure counter, so a later failure in the same generation can
// be counted again without weakening the per-assignment idempotency guard.
func (s *sqliteStore) ClearAssignmentOutcome(ticketID, assignmentID int64) error {
	_, err := s.db.Exec(`UPDATE ticket_assignments SET outcome=''
		WHERE id=? AND ticket_id=? AND status!='ended'`, assignmentID, ticketID)
	return err
}
