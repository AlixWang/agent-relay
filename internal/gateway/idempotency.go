package gateway

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AlixWang/agent-relay/internal/store"
)

// idemLock serializes concurrent in-flight requests for one (actor,key).
// refs lets the map entry disappear once the last waiter leaves.
type idemLock struct {
	mu   sync.Mutex
	refs int
}

func idempotentPath(path string) bool {
	switch path {
	case "/messages", "/runs", "/admin/runs":
		return true
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 3 && parts[0] == "tickets" {
		switch parts[2] {
		case "claim", "renew", "abandon", "deps", "decision-gate":
			return true
		}
	}
	if len(parts) == 4 && parts[0] == "admin" && parts[1] == "tickets" {
		switch parts[3] {
		case "reassign", "abandon", "reopen", "deps", "decision-gate":
			return true
		}
	}
	if len(parts) == 3 && parts[0] == "runs" && parts[2] == "cancel" {
		return true
	}
	if len(parts) == 4 && parts[0] == "admin" && parts[1] == "runs" && parts[3] == "cancel" {
		return true
	}
	return false
}

// idempotencyActor scopes a key to the authenticated principal. Admin routes
// use the admin session; agent routes use the bearer token. An unauthenticated
// request falls through to the normal handler so its 401/403 stays unchanged.
func (s *Server) idempotencyActor(r *http.Request) string {
	if strings.HasPrefix(r.URL.Path, "/admin/") {
		if s.isAdmin(r) {
			return "admin"
		}
		return ""
	}
	p, _, _ := s.auth.Authenticate(bearer(r))
	if p != nil {
		// Explicit namespace: a peer registered as "admin" must never share
		// idempotency rows with operator admin sessions.
		return "peer:" + p.ID
	}
	return ""
}

// idempotencyMiddleware implements optional Idempotency-Key replay for write
// endpoints. Without the header the request path is byte-for-byte unchanged.
func (s *Server) idempotencyMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		if key == "" || r.Method != http.MethodPost || !idempotentPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if len(key) > 128 {
			s.writeReceipt(w, http.StatusBadRequest, "bad_request",
				"Idempotency-Key must be at most 128 characters", nil)
			return
		}
		actor := s.idempotencyActor(r)
		if actor == "" {
			next.ServeHTTP(w, r)
			return
		}
		maxBody := s.cfg.MaxBodyBytes
		if maxBody <= 0 {
			maxBody = 1 << 20
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, int64(maxBody)+1))
		if err != nil {
			s.writeReceipt(w, http.StatusBadRequest, "bad_request", "bad request body", nil)
			return
		}
		if len(raw) > maxBody {
			s.writeReceipt(w, http.StatusBadRequest, "bad_request", "request body too large", nil)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		r.ContentLength = int64(len(raw))
		sum := sha256.Sum256([]byte(r.Method + "\n" + r.URL.Path + "\n" + string(raw)))
		hash := fmt.Sprintf("%x", sum)

		replay := func(rec *store.IdempotencyRecord) {
			if rec.BodyHash != hash {
				s.idemConflicts.Add(1)
				s.writeReceipt(w, http.StatusConflict, "idempotency_conflict",
					"Idempotency-Key was already used with a different request body", nil)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Idempotency-Replay", "1")
			w.WriteHeader(rec.StatusCode)
			_, _ = io.WriteString(w, rec.Response)
			s.idemReplays.Add(1)
		}
		if rec, err := s.st.GetIdempotencyKey(actor, key); err == nil && rec != nil {
			replay(rec)
			return
		}

		release := s.acquireIdemLock(actor + "\x00" + key)
		defer release()
		// Double-check after taking the per-key lock: a concurrent request
		// may have committed while we waited.
		if rec, err := s.st.GetIdempotencyKey(actor, key); err == nil && rec != nil {
			replay(rec)
			return
		}

		rec := &idempotencyRecorder{s: s}
		next.ServeHTTP(rec, r)
		status := rec.statusCode()
		for k, vals := range rec.header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(status)
		_, _ = w.Write(rec.body.Bytes())
		if status >= 200 && status < 300 {
			_ = s.st.PutIdempotencyKey(&store.IdempotencyRecord{
				Actor: actor, Key: key, BodyHash: hash,
				StatusCode: status, Response: rec.body.String(), CreatedAt: time.Now().Unix(),
			})
		}
	})
}

func (s *Server) acquireIdemLock(key string) func() {
	s.idemMu.Lock()
	if s.idemLocks == nil {
		s.idemLocks = map[string]*idemLock{}
	}
	l := s.idemLocks[key]
	if l == nil {
		l = &idemLock{}
		s.idemLocks[key] = l
	}
	l.refs++
	s.idemMu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.idemMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(s.idemLocks, key)
		}
		s.idemMu.Unlock()
	}
}

// idempotencyRecorder buffers a handler response so it can be stored without
// leaking a partial body to the client.
type idempotencyRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
	s      *Server
}

func (r *idempotencyRecorder) receiptServer() *Server { return r.s }

func (r *idempotencyRecorder) Header() http.Header {
	if r.header == nil {
		r.header = http.Header{}
	}
	return r.header
}

func (r *idempotencyRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}

func (r *idempotencyRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.body.Write(p)
}

func (r *idempotencyRecorder) statusCode() int {
	if r.status == 0 {
		return http.StatusOK
	}
	return r.status
}
