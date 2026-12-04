package store

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/AlixWang/agent-relay/internal/stages"
)

// Ticket is a read-model row projected from messages. It is not an
// independent source of truth: see docs/adr/0001-work-items-as-projection.md.
type Ticket struct {
	ID               int64  `json:"id"`
	ThreadRoot       string `json:"thread_root"`
	Requester        string `json:"requester"`
	Assignee         string `json:"assignee"`
	State            string `json:"state"` // open|done|cancelled
	Stage            string `json:"stage"` // queued|working|person/*|done|cancelled
	CreatedAt        int64  `json:"created_at"`
	UpdatedAt        int64  `json:"updated_at"`
	EndedAt          int64  `json:"ended_at"`
	LastSeq          int64  `json:"last_seq"`
	AssigneeLastSeen int64  `json:"-"`
	LastSender       string `json:"last_sender,omitempty"`
	LastKind         string `json:"last_kind,omitempty"`
	LastPreview      string `json:"last_preview,omitempty"`
	// Orchestration projection (ADR-0009). RunID ties the ticket to a Run;
	// ParentTicketID/Depth are the delegation chain; DepsState mirrors the
	// DAG gate (ready|waiting_deps|dep_failed); CircuitBroken stops automatic
	// re-dispatch until an operator reopens; WorkspaceHint is advisory.
	RunID               string `json:"run_id,omitempty"`
	ParentTicketID      int64  `json:"parent_ticket_id,omitempty"`
	Depth               int    `json:"depth,omitempty"`
	DepsState           string `json:"deps_state,omitempty"`
	ConsecutiveFailures int    `json:"consecutive_failures,omitempty"`
	CircuitBroken       bool   `json:"circuit_broken,omitempty"`
	ReopenCount         int    `json:"reopen_count,omitempty"`
	WorkspaceHint       string `json:"workspace_hint,omitempty"`
	// Ticket-level Decision Gate (ADR-0009 §6). pending pauses the active
	// assignment lease; rejected cancels the ticket and its assignment.
	DecisionGate        string `json:"decision_gate,omitempty"`
	DecisionReason      string `json:"decision_reason,omitempty"`
	DecisionRequestedBy string `json:"decision_requested_by,omitempty"`
	DecisionDecidedBy   string `json:"decision_decided_by,omitempty"`
	DecisionDecidedAt   int64  `json:"decision_decided_at,omitempty"`
}

// TicketFilter narrows the work-item list. Stage accepts an exact stage or
// "attention" for every person/* stage.
type TicketFilter struct {
	Stage    string
	State    string
	Assignee string
	Q        string
	RunID    string
}

// TicketCounts feeds the console badges and /admin/stats.
type TicketCounts struct {
	Open      int `json:"open"`
	Attention int `json:"attention"`
}

func (s *sqliteStore) CreateTicket(t *Ticket) error {
	if t.State == "" {
		t.State = "open"
	}
	if t.Stage == "" {
		t.Stage = "queued"
	}
	if t.DepsState == "" {
		t.DepsState = "ready"
	}
	if t.DecisionGate == "" {
		t.DecisionGate = "none"
	}
	_, err := s.db.Exec(`INSERT INTO tickets(id,thread_root,requester,assignee,state,stage,created_at,updated_at,ended_at,last_seq,
		run_id,parent_ticket_id,depth,deps_state,consecutive_failures,circuit_broken,reopen_count,workspace_hint,
		decision_gate,decision_reason,decision_requested_by,decision_decided_by,decision_decided_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO NOTHING`,
		t.ID, t.ThreadRoot, t.Requester, t.Assignee, t.State, t.Stage,
		t.CreatedAt, t.UpdatedAt, t.EndedAt, t.LastSeq,
		t.RunID, t.ParentTicketID, t.Depth, t.DepsState, t.ConsecutiveFailures,
		boolToInt(t.CircuitBroken), t.ReopenCount, t.WorkspaceHint,
		t.DecisionGate, t.DecisionReason, t.DecisionRequestedBy, t.DecisionDecidedBy, t.DecisionDecidedAt)
	return err
}

func (s *sqliteStore) UpdateTicket(t *Ticket) error {
	if t.DecisionGate == "" {
		t.DecisionGate = "none"
	}
	_, err := s.db.Exec(`UPDATE tickets
		SET thread_root=?, requester=?, assignee=?, state=?, stage=?, updated_at=?, ended_at=?, last_seq=?,
		    run_id=?, parent_ticket_id=?, depth=?, deps_state=?, consecutive_failures=?,
		    circuit_broken=?, reopen_count=?, workspace_hint=?,
		    decision_gate=?, decision_reason=?, decision_requested_by=?, decision_decided_by=?, decision_decided_at=?
		WHERE id=?`,
		t.ThreadRoot, t.Requester, t.Assignee, t.State, t.Stage,
		t.UpdatedAt, t.EndedAt, t.LastSeq,
		t.RunID, t.ParentTicketID, t.Depth, t.DepsState, t.ConsecutiveFailures,
		boolToInt(t.CircuitBroken), t.ReopenCount, t.WorkspaceHint,
		t.DecisionGate, t.DecisionReason, t.DecisionRequestedBy, t.DecisionDecidedBy, t.DecisionDecidedAt, t.ID)
	return err
}

func (s *sqliteStore) GetTicket(id int64) (*Ticket, error) {
	row := s.db.QueryRow(ticketSelect+` WHERE t.id=?`, id)
	return scanTicket(row)
}

const ticketSelect = `SELECT t.id,t.thread_root,t.requester,t.assignee,t.state,t.stage,
	t.created_at,t.updated_at,t.ended_at,t.last_seq,
	t.run_id,t.parent_ticket_id,t.depth,t.deps_state,t.consecutive_failures,t.circuit_broken,t.reopen_count,t.workspace_hint,
	t.decision_gate,t.decision_reason,t.decision_requested_by,t.decision_decided_by,t.decision_decided_at,
	COALESCE(p.last_seen,0),
	COALESCE(m.sender,''),COALESCE(m.kind,''),COALESCE(substr(m.payload,1,160),'')
	FROM tickets t
	LEFT JOIN messages m ON m.seq=t.last_seq
	LEFT JOIN peers p ON p.id=t.assignee`

func scanTicket(row rowScanner) (*Ticket, error) {
	var t Ticket
	var circuit int
	if err := row.Scan(&t.ID, &t.ThreadRoot, &t.Requester, &t.Assignee, &t.State, &t.Stage,
		&t.CreatedAt, &t.UpdatedAt, &t.EndedAt, &t.LastSeq,
		&t.RunID, &t.ParentTicketID, &t.Depth, &t.DepsState, &t.ConsecutiveFailures, &circuit, &t.ReopenCount, &t.WorkspaceHint,
		&t.DecisionGate, &t.DecisionReason, &t.DecisionRequestedBy, &t.DecisionDecidedBy, &t.DecisionDecidedAt,
		&t.AssigneeLastSeen,
		&t.LastSender, &t.LastKind, &t.LastPreview); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	t.CircuitBroken = circuit != 0
	if t.DecisionGate == "" {
		t.DecisionGate = "none"
	}
	return &t, nil
}

// ListTickets returns one page ordered by attention priority, then activity.
func (s *sqliteStore) ListTickets(f TicketFilter, limit, offset int) ([]*Ticket, int, error) {
	limit, offset = clampPage(limit, offset, 20, 200)
	where := []string{"1=1"}
	var args []any
	if st := strings.TrimSpace(f.Stage); st != "" {
		if st == "attention" {
			where = append(where, "t.stage LIKE 'person/%'")
		} else {
			where = append(where, "t.stage=?")
			args = append(args, st)
		}
	}
	if st := strings.TrimSpace(f.State); st != "" {
		where = append(where, "t.state=?")
		args = append(args, st)
	}
	if a := strings.TrimSpace(f.Assignee); a != "" {
		where = append(where, "t.assignee=?")
		args = append(args, a)
	}
	if r := strings.TrimSpace(f.RunID); r != "" {
		where = append(where, "t.run_id=?")
		args = append(args, r)
	}
	if q := strings.TrimSpace(f.Q); q != "" {
		like := "%" + likeEscape(q) + "%"
		where = append(where, `(t.thread_root LIKE ? ESCAPE '\' OR t.requester LIKE ? ESCAPE '\'
			OR t.assignee LIKE ? ESCAPE '\' OR COALESCE(m.payload,'') LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like, like)
	}
	cond := strings.Join(where, " AND ")
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM tickets t LEFT JOIN messages m ON m.seq=t.last_seq LEFT JOIN peers p ON p.id=t.assignee WHERE `+cond, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	q := ticketSelect + ` WHERE ` + cond + ` ORDER BY ` + ticketOrder + ` LIMIT ? OFFSET ?`
	rows, err := s.db.Query(q, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []*Ticket{}
	for rows.Next() {
		t, err := scanTicket(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, t)
	}
	return out, total, rows.Err()
}

// ticketOrder is generated from internal/stages, the single ordering source
// shared with the work service and the console response.
var ticketOrder = stages.OrderCase("t.stage") + `, t.updated_at DESC, t.id DESC`

// TicketMessages returns one ticket's messages oldest-first.
func (s *sqliteStore) TicketMessages(ticketID int64, limit int) ([]*Message, error) {
	if limit <= 0 || limit > 2000 {
		limit = 1000
	}
	rows, err := s.db.Query(visibleSelect+`
		JOIN message_tickets mt ON mt.message_seq=m.seq
		WHERE mt.ticket_id=? ORDER BY m.seq ASC LIMIT ?`, ticketID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MessagesAfter is the projector's cursor scan over the immutable message log.
func (s *sqliteStore) MessagesAfter(afterSeq int64, limit int) ([]*Message, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	rows, err := s.db.Query(visibleSelect+` WHERE m.seq > ? ORDER BY m.seq ASC LIMIT ?`, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *sqliteStore) MessageTicket(seq int64) (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT ticket_id FROM message_tickets WHERE message_seq=?`, seq).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return id, err
}

func (s *sqliteStore) SetMessageTicket(seq, ticketID int64) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO message_tickets(message_seq,ticket_id) VALUES(?,?)`, seq, ticketID)
	return err
}

// ResetTickets clears only the message→ticket mapping before a full rebuild.
// Ticket rows (and their assignment/subscription/mandate history) survive; the
// projector updates matching rows and PruneOrphanTickets removes rows whose
// source messages no longer exist.
func (s *sqliteStore) ResetTickets() error {
	_, err := s.db.Exec(`DELETE FROM message_tickets`)
	return err
}

// PruneOrphanTickets drops ticket rows that no message maps to any more.
func (s *sqliteStore) PruneOrphanTickets() (int64, error) {
	res, err := s.db.Exec(`DELETE FROM tickets WHERE id NOT IN (SELECT DISTINCT ticket_id FROM message_tickets)`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// OpenTicketMessageSeqs reports which of seqs belong to an open ticket.
// Retention uses this to pin evidence for work that is still in progress.
func (s *sqliteStore) OpenTicketMessageSeqs(seqs []int64) (map[int64]bool, error) {
	out := map[int64]bool{}
	for start := 0; start < len(seqs); start += 400 {
		end := start + 400
		if end > len(seqs) {
			end = len(seqs)
		}
		chunk := seqs[start:end]
		ph := strings.Repeat("?,", len(chunk))
		ph = strings.TrimSuffix(ph, ",")
		args := make([]any, 0, len(chunk))
		for _, seq := range chunk {
			args = append(args, seq)
		}
		rows, err := s.db.Query(`SELECT mt.message_seq FROM message_tickets mt
			JOIN tickets t ON t.id=mt.ticket_id
			WHERE t.state='open' AND mt.message_seq IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var seq int64
			if err := rows.Scan(&seq); err != nil {
				rows.Close()
				return nil, err
			}
			out[seq] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// PruneTickets drops ended tickets older than cutoff. Mappings cascade.
func (s *sqliteStore) PruneTickets(olderThan int64) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM message_tickets WHERE ticket_id IN
		(SELECT id FROM tickets WHERE state != 'open' AND updated_at < ?)`, olderThan); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM tickets WHERE state != 'open' AND updated_at < ?`, olderThan)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// ticketEffectiveStages scans every open ticket once and applies the same
// overlays the console uses (presence + expired assignment lease). The store
// owns the SQL and internal/stages owns the rule, so counts and the HTTP view
// cannot drift.
func (s *sqliteStore) ticketEffectiveStages(now, onlineSecs int64) (map[string]int, error) {
	rows, err := s.db.Query(`SELECT t.stage, COALESCE(p.last_seen,0),
		CASE WHEN (a.status='ended' AND a.ended_reason IN ('lease_expired','abandoned'))
		       OR (a.status!='ended' AND a.lease_paused_at=0 AND a.lease_expires_at>0 AND a.lease_expires_at<=?)
		     THEN 1 ELSE 0 END
		FROM tickets t
		LEFT JOIN peers p ON p.id=t.assignee
		LEFT JOIN ticket_assignments a ON a.id=(SELECT MAX(id) FROM ticket_assignments WHERE ticket_id=t.id)
		WHERE t.state='open'`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var stored string
		var lastSeen int64
		var leaseExpired int
		if err := rows.Scan(&stored, &lastSeen, &leaseExpired); err != nil {
			return nil, err
		}
		stage, _, _ := stages.Effective(stored, lastSeen, now, onlineSecs, leaseExpired != 0)
		out[stage]++
	}
	return out, rows.Err()
}

// TicketCounts counts open work, including the presence and lease overlays
// used by the console: a queued/working ticket whose assignee is offline, or
// whose assignment lease expired, needs a person.
func (s *sqliteStore) TicketCounts(now, onlineSecs int64) (*TicketCounts, error) {
	stagesByCount, err := s.ticketEffectiveStages(now, onlineSecs)
	if err != nil {
		return nil, err
	}
	c := &TicketCounts{}
	for stage, n := range stagesByCount {
		c.Open += n
		if stages.Attention(stage) {
			c.Attention += n
		}
	}
	return c, nil
}

// TicketStats is a small debug helper used by the work service health line.
func (s *sqliteStore) TicketStats() (tickets, mappings int, err error) {
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM tickets`).Scan(&tickets); err != nil {
		return 0, 0, fmt.Errorf("count tickets: %w", err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM message_tickets`).Scan(&mappings); err != nil {
		return 0, 0, fmt.Errorf("count message_tickets: %w", err)
	}
	return tickets, mappings, nil
}

// OpenTicketIDs lists every open ticket, used by the periodic refresh.
func (s *sqliteStore) OpenTicketIDs() ([]int64, error) {
	rows, err := s.db.Query(`SELECT id FROM tickets WHERE state='open' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// TicketHasOpenPermission reports whether one ticket has a pending, unexpired
// permission request. Used by the projector's single-ticket refresh.
func (s *sqliteStore) TicketHasOpenPermission(ticketID, now int64) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*)
		FROM permission_requests pr
		JOIN messages m ON m.id=pr.request_id
		JOIN message_tickets mt ON mt.message_seq=m.seq
		WHERE mt.ticket_id=? AND pr.status='pending' AND pr.expires_at > ?`, ticketID, now).Scan(&n)
	return n > 0, err
}

// TicketStageCounts returns effective stage counts, applying the same
// presence and lease overlays as the console without mutating stored stages.
func (s *sqliteStore) TicketStageCounts(now, onlineSecs int64) (map[string]int, error) {
	return s.ticketEffectiveStages(now, onlineSecs)
}

// SetTicketDepsState atomically moves a ticket's DAG gate and the delivery
// gate of every message mapped to it. stage is applied only to an open,
// non-circuit-broken ticket; circuit_broken is the operator's decision and a
// dependency event must not overwrite it.
func (s *sqliteStore) SetTicketDepsState(ticketID int64, depsState, messageGate, stage string, now int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE messages SET delivery_gate=?
		WHERE seq IN (SELECT message_seq FROM message_tickets WHERE ticket_id=?)`,
		messageGate, ticketID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE tickets SET deps_state=?, stage=?, updated_at=?
		WHERE id=? AND state='open' AND circuit_broken=0`,
		depsState, stage, now, ticketID); err != nil {
		return err
	}
	return tx.Commit()
}

// bumpFailuresTx increments a ticket's consecutive-failure counter and trips
// the circuit at maxFailures. It must run inside the caller's transaction.
func bumpFailuresTx(tx *sql.Tx, ticketID int64, maxFailures int, now int64) (bool, error) {
	if _, err := tx.Exec(`UPDATE tickets SET consecutive_failures=consecutive_failures+1, updated_at=? WHERE id=?`,
		now, ticketID); err != nil {
		return false, err
	}
	var n int
	if err := tx.QueryRow(`SELECT consecutive_failures FROM tickets WHERE id=?`, ticketID).Scan(&n); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	if maxFailures <= 0 || n < maxFailures {
		return false, nil
	}
	if _, err := tx.Exec(`UPDATE tickets SET circuit_broken=1, stage=?, updated_at=? WHERE id=?`,
		stages.PersonCircuitBroken, now, ticketID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`UPDATE ticket_assignments
		SET status='ended', ended_reason=?, outcome=CASE WHEN outcome='' THEN ? ELSE outcome END, ended_at=?
		WHERE ticket_id=? AND status!='ended'`,
		AssignmentReasonCircuit, AssignmentReasonCircuit, now, ticketID); err != nil {
		return false, err
	}
	return true, nil
}

// RecordTicketFailure records one terminal failure for an assignment exactly
// once (outcome=” is the idempotency guard: the projector's 30s refresh must
// not count the same failed status again). It returns tripped=true when the
// circuit breaker fired.
func (s *sqliteStore) RecordTicketFailure(ticketID, assignmentID int64, outcome string, maxFailures int, now int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE ticket_assignments SET outcome=?
		WHERE id=? AND ticket_id=? AND outcome=''`, outcome, assignmentID, ticketID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, tx.Commit()
	}
	tripped, err := bumpFailuresTx(tx, ticketID, maxFailures, now)
	if err != nil {
		return false, err
	}
	return tripped, tx.Commit()
}

// ReopenTicket is the operator's explicit reset after a circuit break (or a
// finished ticket). It clears the failure counter, increments reopen_count,
// reopens the ticket and starts a new assignment generation.
func (s *sqliteStore) ReopenTicket(ticketID int64, newAssignee string, leaseSecs, now int64) (*TicketAssignment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var current string
	if err := tx.QueryRow(`SELECT assignee FROM tickets WHERE id=?`, ticketID).Scan(&current); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	assignee := strings.TrimSpace(newAssignee)
	if assignee == "" {
		assignee = current
	}
	if _, err := tx.Exec(`UPDATE tickets
		SET circuit_broken=0, consecutive_failures=0, reopen_count=reopen_count+1,
		    state='open', stage=?, deps_state=CASE WHEN deps_state='dep_failed' THEN 'waiting_deps' ELSE deps_state END,
		    assignee=?, ended_at=0, updated_at=?,
		    decision_gate='none', decision_decided_by='', decision_decided_at=0
		WHERE id=?`, stages.Queued, assignee, now, ticketID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE messages SET delivery_gate='deps_waiting'
		WHERE delivery_gate='deps_failed' AND seq IN (SELECT message_seq FROM message_tickets WHERE ticket_id=?)`,
		ticketID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE ticket_assignments
		SET status='ended', ended_reason=?, outcome=CASE WHEN outcome='' THEN ? ELSE outcome END, ended_at=?
		WHERE ticket_id=? AND status!='ended'`,
		AssignmentReasonReassign, AssignmentReasonReassign, now, ticketID); err != nil {
		return nil, err
	}
	id, err := insertAssignmentTx(tx, AssignmentCommand{
		TicketID: ticketID, Assignee: assignee, LeaseSecs: leaseSecs, Now: now,
	}, AssignmentPending)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetAssignment(id)
}

// CancelRunTickets closes every open ticket in a run and fails their pending
// DAG-gated messages. It returns the affected ticket ids so the caller can
// wake the console/assignees.
func (s *sqliteStore) CancelRunTickets(runID string, now int64) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id FROM tickets WHERE run_id=? AND state='open' ORDER BY id`, runID)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE tickets SET state='cancelled', stage=?, ended_at=?, updated_at=? WHERE id=?`,
			stages.Cancelled, now, now, id); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE messages SET delivery_gate='deps_failed'
			WHERE delivery_gate != '' AND seq IN (SELECT message_seq FROM message_tickets WHERE ticket_id=?)`, id); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE ticket_assignments
			SET status='ended', ended_reason=?, outcome=CASE WHEN outcome='' THEN 'cancelled' ELSE outcome END, ended_at=?
			WHERE ticket_id=? AND status!='ended'`, AssignmentReasonRunCancel, now, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// RequestDecisionGate opens (or re-opens) a ticket-level Decision Gate. The
// active assignment's lease is paused in the same transaction so a human
// decision cannot race an expiry. Calling it again while already pending is
// idempotent and must not move lease_paused_at.
func (s *sqliteStore) RequestDecisionGate(ticketID int64, requestedBy, reason string, now int64) (*Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t, err := scanTicket(tx.QueryRow(ticketSelect+` WHERE t.id=?`, ticketID))
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, nil
	}
	if t.State != "open" {
		return nil, ErrNotClaimable
	}
	if t.CircuitBroken {
		return nil, ErrCircuitBroken
	}
	if t.DecisionGate == "pending" {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return t, nil
	}
	if _, err := tx.Exec(`UPDATE tickets
		SET decision_gate='pending', decision_reason=?, decision_requested_by=?,
		    decision_decided_by='', decision_decided_at=0, stage=?, updated_at=?
		WHERE id=?`, reason, requestedBy, stages.PersonApproval, now, ticketID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE ticket_assignments SET lease_paused_at=?
		WHERE ticket_id=? AND status!='ended' AND lease_paused_at=0 AND lease_expires_at>?`,
		now, ticketID, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetTicket(ticketID)
}

// DecideDecisionGate approves or rejects a pending Decision Gate. Approval
// resumes the paused lease; rejection cancels the ticket and ends its active
// assignment with decision_rejected. Repeated identical decisions are
// idempotent; a conflicting decision is ErrDecisionGateConflict.
func (s *sqliteStore) DecideDecisionGate(ticketID int64, approve bool, decidedBy, reason string, now int64) (*Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t, err := scanTicket(tx.QueryRow(ticketSelect+` WHERE t.id=?`, ticketID))
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, nil
	}
	if t.DecisionGate != "pending" {
		if (t.DecisionGate == "approved" && approve) || (t.DecisionGate == "rejected" && !approve) {
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return t, nil
		}
		return nil, ErrDecisionGateConflict
	}
	if approve {
		if _, err := tx.Exec(`UPDATE tickets
			SET decision_gate='approved', decision_decided_by=?, decision_decided_at=?,
			    decision_reason=CASE WHEN ? <> '' THEN ? ELSE decision_reason END,
			    updated_at=?
			WHERE id=?`, decidedBy, now, reason, reason, now, ticketID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE ticket_assignments
			SET lease_expires_at=lease_expires_at + (? - lease_paused_at), lease_paused_at=0
			WHERE ticket_id=? AND status!='ended' AND lease_paused_at>0 AND lease_expires_at>0`,
			now, ticketID); err != nil {
			return nil, err
		}
	} else {
		if _, err := tx.Exec(`UPDATE tickets
			SET decision_gate='rejected', decision_decided_by=?, decision_decided_at=?,
			    decision_reason=CASE WHEN ? <> '' THEN ? ELSE decision_reason END,
			    state='cancelled', stage=?, ended_at=?, updated_at=?
			WHERE id=?`, decidedBy, now, reason, reason, stages.Cancelled, now, now, ticketID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE ticket_assignments
			SET status='ended', ended_reason=?, outcome=?, lease_paused_at=0, ended_at=?
			WHERE ticket_id=? AND status!='ended'`,
			AssignmentReasonDecisionRejected, AssignmentReasonDecisionRejected, now, ticketID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetTicket(ticketID)
}

// OrchestrationStats is the /admin/health orchestration block.
type OrchestrationStats struct {
	ActiveRuns           int `json:"active_runs"`
	WaitingDepsTickets   int `json:"waiting_deps_tickets"`
	CircuitBrokenTickets int `json:"circuit_broken_tickets"`
	PendingDecisionGates int `json:"pending_decision_gates"`
	IdempotencyKeys      int `json:"idempotency_keys"`
}

// CountOrchestrationStats feeds the operator health block.
func (s *sqliteStore) CountOrchestrationStats() (*OrchestrationStats, error) {
	out := &OrchestrationStats{}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM runs WHERE status='active'`).Scan(&out.ActiveRuns); err != nil {
		return nil, err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM tickets WHERE state='open' AND deps_state='waiting_deps'`).Scan(&out.WaitingDepsTickets); err != nil {
		return nil, err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM tickets WHERE state='open' AND circuit_broken=1`).Scan(&out.CircuitBrokenTickets); err != nil {
		return nil, err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM tickets WHERE state='open' AND decision_gate='pending'`).Scan(&out.PendingDecisionGates); err != nil {
		return nil, err
	}
	n, err := s.CountIdempotencyKeys()
	if err != nil {
		return nil, err
	}
	out.IdempotencyKeys = n
	return out, nil
}
