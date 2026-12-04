package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestOpenMigratesPreScopeDatabase reproduces the upgrade path that matters
// most: an existing database whose messages table predates the scope column.
// The index on messages(scope, seq) must not run before the ALTER that adds
// the column, and old rows must be backfilled.
func TestOpenMigratesPreScopeDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE messages (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		id TEXT NOT NULL,
		sender TEXT NOT NULL,
		recipient TEXT NOT NULL,
		kind TEXT DEFAULT 'task',
		in_reply_to TEXT DEFAULT '',
		root_id TEXT DEFAULT '',
		requires_approval INTEGER DEFAULT 0,
		approval_state TEXT DEFAULT 'n/a',
		payload TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		status TEXT DEFAULT '',
		op TEXT DEFAULT '',
		target TEXT DEFAULT '',
		detail TEXT DEFAULT '',
		decision TEXT DEFAULT '',
		expires_at INTEGER DEFAULT 0,
		UNIQUE(sender, id)
	)`)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO messages(id,sender,recipient,kind,root_id,payload,created_at)
		VALUES('old-dm','alice','bob','task','','hello',1),
		      ('old-room','alice','grp_ops','chat','grp_ops','room hello',2)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open old database: %v", err)
	}
	defer st.Close()
	s := st.(*sqliteStore)
	for id, want := range map[string]string{
		"old-dm":   "dm:alice|bob",
		"old-room": "room:grp_ops",
	} {
		var got string
		if err := s.db.QueryRow(`SELECT scope FROM messages WHERE id=?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s scope = %q, want %q", id, got, want)
		}
	}
	// Phase 2/3 hot-upgrade surface: the new message/ticket/assignment
	// columns and the runs/ticket_deps tables must exist after Open.
	if _, err := s.db.Exec(`SELECT run_id,parent_task_id,depends_on_json,assignment_id,fence_epoch,delivery_gate,workspace_hint FROM messages LIMIT 1`); err != nil {
		t.Fatalf("messages phase2/3 columns: %v", err)
	}
	if _, err := s.db.Exec(`SELECT run_id,parent_ticket_id,depth,deps_state,consecutive_failures,circuit_broken,reopen_count,workspace_hint,decision_gate,decision_reason,decision_requested_by,decision_decided_by,decision_decided_at FROM tickets LIMIT 1`); err != nil {
		t.Fatalf("tickets phase2/3 columns: %v", err)
	}
	if _, err := s.db.Exec(`SELECT attempt_no,fence_epoch,outcome,lease_paused_at,last_heartbeat_at,start_seq FROM ticket_assignments LIMIT 1`); err != nil {
		t.Fatalf("ticket_assignments phase2/3 columns: %v", err)
	}
	if _, err := s.db.Exec(`SELECT COUNT(*) FROM runs`); err != nil {
		t.Fatalf("runs table: %v", err)
	}
	if _, err := s.db.Exec(`SELECT COUNT(*) FROM ticket_deps`); err != nil {
		t.Fatalf("ticket_deps table: %v", err)
	}
	if _, err := s.db.Exec(`SELECT COUNT(*) FROM idempotency_keys`); err != nil {
		t.Fatalf("idempotency_keys table: %v", err)
	}
	// Old rows get the documented defaults, not NULL.
	var gate, depsState string
	var attempt int
	if err := s.db.QueryRow(`SELECT delivery_gate FROM messages WHERE id='old-dm'`).Scan(&gate); err != nil {
		t.Fatal(err)
	}
	if gate != "" {
		t.Fatalf("old message delivery_gate = %q", gate)
	}
	if err := s.db.QueryRow(`SELECT deps_state FROM tickets LIMIT 1`).Scan(&depsState); err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT attempt_no FROM ticket_assignments LIMIT 1`).Scan(&attempt); err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
}
