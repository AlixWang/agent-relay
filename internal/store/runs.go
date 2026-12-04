package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// Run is the orchestration aggregate root (ADR-0009 §1). Tickets are its DAG
// nodes; ticket_deps are the edges. The message log remains the write model:
// a Run row is an operator/coordinator intent that the projection attaches
// tickets to.
type Run struct {
	ID          string `json:"id"`
	Objective   string `json:"objective,omitempty"`
	Coordinator string `json:"coordinator"`
	Status      string `json:"status"` // active|completed|failed|cancelled
	MaxDepth    int    `json:"max_depth"`
	CreatedAt   int64  `json:"created_at"`
	UpdatedAt   int64  `json:"updated_at"`
	EndedAt     int64  `json:"ended_at,omitempty"`
}

// TicketDep is one DAG edge: ticket_id waits for depends_on_ticket_id.
// condition=succeeded requires state=done & stage=done; settled accepts any
// non-open terminal state (done or cancelled/failed).
type TicketDep struct {
	TicketID          int64  `json:"ticket_id"`
	DependsOnTicketID int64  `json:"depends_on_ticket_id"`
	Condition         string `json:"condition"`
	CreatedAt         int64  `json:"created_at"`
}

const runSelect = `SELECT id,objective,coordinator,status,max_depth,created_at,updated_at,ended_at FROM runs`

func scanRun(row rowScanner) (*Run, error) {
	var r Run
	if err := row.Scan(&r.ID, &r.Objective, &r.Coordinator, &r.Status, &r.MaxDepth,
		&r.CreatedAt, &r.UpdatedAt, &r.EndedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &r, nil
}

// CreateRun inserts one run. Empty status/max_depth get the documented
// defaults (active / 4) so callers can omit them.
func (s *sqliteStore) CreateRun(r *Run) error {
	if r == nil {
		return fmt.Errorf("nil run")
	}
	if strings.TrimSpace(r.ID) == "" {
		return fmt.Errorf("run id is required")
	}
	if r.Status == "" {
		r.Status = "active"
	}
	if r.MaxDepth <= 0 {
		r.MaxDepth = 4
	}
	if r.UpdatedAt == 0 {
		r.UpdatedAt = r.CreatedAt
	}
	_, err := s.db.Exec(`INSERT INTO runs(id,objective,coordinator,status,max_depth,created_at,updated_at,ended_at)
		VALUES(?,?,?,?,?,?,?,?)`, r.ID, r.Objective, r.Coordinator, r.Status, r.MaxDepth,
		r.CreatedAt, r.UpdatedAt, r.EndedAt)
	return err
}

func (s *sqliteStore) GetRun(id string) (*Run, error) {
	return scanRun(s.db.QueryRow(runSelect+` WHERE id=?`, id))
}

// ListRuns pages runs, optionally filtered by status and by participant
// (coordinator, requester, or assignee of one of its tickets).
func (s *sqliteStore) ListRuns(status, participant string, limit, offset int) ([]*Run, error) {
	limit, offset = clampPage(limit, offset, 20, 200)
	where := []string{"1=1"}
	var args []any
	if st := strings.TrimSpace(status); st != "" {
		where = append(where, "r.status=?")
		args = append(args, st)
	}
	if p := strings.TrimSpace(participant); p != "" {
		where = append(where, `(r.coordinator=? OR EXISTS (
			SELECT 1 FROM tickets t WHERE t.run_id=r.id AND (t.assignee=? OR t.requester=?)))`)
		args = append(args, p, p, p)
	}
	rows, err := s.db.Query(runSelect+` r WHERE `+strings.Join(where, " AND ")+
		` ORDER BY r.updated_at DESC, r.id DESC LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Run{}
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *sqliteStore) UpdateRunStatus(id, status string, now, endedAt int64) error {
	_, err := s.db.Exec(`UPDATE runs SET status=?, updated_at=?, ended_at=? WHERE id=?`,
		status, now, endedAt, id)
	return err
}

func (s *sqliteStore) CountRunTickets(runID string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM tickets WHERE run_id=?`, runID).Scan(&n)
	return n, err
}

func (s *sqliteStore) CountRunEdges(runID string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM ticket_deps d
		JOIN tickets t ON t.id=d.ticket_id WHERE t.run_id=?`, runID).Scan(&n)
	return n, err
}

// AddTicketDeps inserts edges idempotently. Callers that can create a cycle
// must check HasDependencyCycle first (the store cannot know whether the
// caller is rebuilding an existing graph or adding a new edge).
func (s *sqliteStore) AddTicketDeps(ticketID int64, deps []TicketDep) error {
	if len(deps) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, d := range deps {
		cond := d.Condition
		if cond == "" {
			cond = "succeeded"
		}
		if cond != "succeeded" && cond != "settled" {
			return fmt.Errorf("bad dependency condition %q", cond)
		}
		created := d.CreatedAt
		if created == 0 {
			created = 0
		}
		if _, err := tx.Exec(`INSERT INTO ticket_deps(ticket_id,depends_on_ticket_id,condition,created_at)
			VALUES(?,?,?,?) ON CONFLICT(ticket_id,depends_on_ticket_id) DO NOTHING`,
			ticketID, d.DependsOnTicketID, cond, created); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *sqliteStore) TicketDeps(ticketID int64) ([]*TicketDep, error) {
	rows, err := s.db.Query(`SELECT ticket_id,depends_on_ticket_id,condition,created_at
		FROM ticket_deps WHERE ticket_id=? ORDER BY depends_on_ticket_id`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*TicketDep{}
	for rows.Next() {
		var d TicketDep
		if err := rows.Scan(&d.TicketID, &d.DependsOnTicketID, &d.Condition, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &d)
	}
	return out, rows.Err()
}

func (s *sqliteStore) ListTicketDepsByTickets(ticketIDs []int64) (map[int64][]*TicketDep, error) {
	out := map[int64][]*TicketDep{}
	for _, chunk := range chunkIDs(ticketIDs) {
		rows, err := s.db.Query(`SELECT ticket_id,depends_on_ticket_id,condition,created_at
			FROM ticket_deps WHERE ticket_id IN (`+placeholders(len(chunk))+`)
			ORDER BY ticket_id, depends_on_ticket_id`, idArgs(chunk)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var d TicketDep
			if err := rows.Scan(&d.TicketID, &d.DependsOnTicketID, &d.Condition, &d.CreatedAt); err != nil {
				rows.Close()
				return nil, err
			}
			out[d.TicketID] = append(out[d.TicketID], &d)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *sqliteStore) ListRunDeps(runID string) ([]*TicketDep, error) {
	rows, err := s.db.Query(`SELECT d.ticket_id,d.depends_on_ticket_id,d.condition,d.created_at
		FROM ticket_deps d JOIN tickets t ON t.id=d.ticket_id
		WHERE t.run_id=? ORDER BY d.ticket_id, d.depends_on_ticket_id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*TicketDep{}
	for rows.Next() {
		var d TicketDep
		if err := rows.Scan(&d.TicketID, &d.DependsOnTicketID, &d.Condition, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &d)
	}
	return out, rows.Err()
}

func (s *sqliteStore) DownstreamTicketIDs(upstreamID int64) ([]int64, error) {
	rows, err := s.db.Query(`SELECT ticket_id FROM ticket_deps WHERE depends_on_ticket_id=? ORDER BY ticket_id`, upstreamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (s *sqliteStore) WaitingDepTicketIDs() ([]int64, error) {
	rows, err := s.db.Query(`SELECT id FROM tickets WHERE state='open' AND deps_state='waiting_deps' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// HasDependencyCycle reports whether adding ticketID -> dependsOnID would
// create a cycle: true when dependsOnID is already reachable from ticketID
// through existing edges, or when the edge is a self-loop. The traversal is
// bounded so a corrupt graph cannot pin the request goroutine.
func (s *sqliteStore) HasDependencyCycle(ticketID, dependsOnID int64) (bool, error) {
	if ticketID == dependsOnID {
		return true, nil
	}
	seen := map[int64]bool{dependsOnID: true}
	queue := []int64{dependsOnID}
	for steps := 0; len(queue) > 0 && steps < 10000; steps++ {
		cur := queue[0]
		queue = queue[1:]
		if cur == ticketID {
			return true, nil
		}
		rows, err := s.db.Query(`SELECT depends_on_ticket_id FROM ticket_deps WHERE ticket_id=?`, cur)
		if err != nil {
			return false, err
		}
		for rows.Next() {
			var next int64
			if err := rows.Scan(&next); err != nil {
				rows.Close()
				return false, err
			}
			if !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return false, err
		}
	}
	return false, nil
}
