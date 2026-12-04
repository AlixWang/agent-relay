package store

import "database/sql"

// IdempotencyRecord is one stored successful write response, scoped by
// authenticated actor + client key. Only 2xx responses are ever stored.
type IdempotencyRecord struct {
	Actor      string `json:"actor"`
	Key        string `json:"key"`
	BodyHash   string `json:"body_hash"`
	StatusCode int    `json:"status_code"`
	Response   string `json:"response"`
	CreatedAt  int64  `json:"created_at"`
}

func (s *sqliteStore) GetIdempotencyKey(actor, key string) (*IdempotencyRecord, error) {
	var r IdempotencyRecord
	err := s.db.QueryRow(`SELECT actor,key,body_hash,status_code,response,created_at
		FROM idempotency_keys WHERE actor=? AND key=?`, actor, key).
		Scan(&r.Actor, &r.Key, &r.BodyHash, &r.StatusCode, &r.Response, &r.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// PutIdempotencyKey stores one response with INSERT OR IGNORE. The gateway
// serializes same-key requests, so a duplicate here is a benign race with a
// concurrent replay; the first stored response wins.
func (s *sqliteStore) PutIdempotencyKey(r *IdempotencyRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT OR IGNORE INTO idempotency_keys
		(actor,key,body_hash,status_code,response,created_at) VALUES(?,?,?,?,?,?)`,
		r.Actor, r.Key, r.BodyHash, r.StatusCode, r.Response, r.CreatedAt)
	return err
}

func (s *sqliteStore) PruneIdempotencyKeys(olderThan int64) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM idempotency_keys WHERE created_at < ?`, olderThan)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *sqliteStore) CountIdempotencyKeys() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM idempotency_keys`).Scan(&n)
	return n, err
}
