package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

func idemDo(t *testing.T, f *fixture, path string, body any, token, key string) (int, map[string]any, http.Header) {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest("POST", path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out == nil {
		out = map[string]any{}
	}
	return rec.Code, out, rec.Header()
}

func idemAdminDo(t *testing.T, f *fixture, path string, body any, cookie, key string) (int, map[string]any, http.Header) {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest("POST", path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "agent_relay_admin", Value: cookie})
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out == nil {
		out = map[string]any{}
	}
	return rec.Code, out, rec.Header()
}

func TestIdempotencyReplayConflictIsolationAndNoErrorCache(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "muse")
	wireWork(t, f)

	body := map[string]any{"id": "i1", "to": "bob", "from": "alice", "payload": "idempotent hello with content"}
	code, out, hdr := idemDo(t, f, "/messages", body, f.tok["alice"], "k1")
	if code != 200 || out["ok"] != true {
		t.Fatalf("first: %d %+v", code, out)
	}
	if hdr.Get("X-Idempotency-Replay") != "" {
		t.Fatal("first response marked replay")
	}
	code, out, hdr = idemDo(t, f, "/messages", body, f.tok["alice"], "k1")
	if code != 200 || out["ok"] != true || hdr.Get("X-Idempotency-Replay") != "1" {
		t.Fatalf("replay: %d %+v hdr=%v", code, out, hdr)
	}
	if msgs, _ := f.srv.st.GetByIDAnySender("i1"); len(msgs) != 1 {
		t.Fatalf("replay duplicated message: %d", len(msgs))
	}

	// Same key, different body -> conflict, and the new body is not applied.
	code, out, _ = idemDo(t, f, "/messages",
		map[string]any{"id": "i2", "to": "bob", "from": "alice", "payload": "different body"}, f.tok["alice"], "k1")
	if code != 409 || out["code"] != "idempotency_conflict" {
		t.Fatalf("conflict: %d %+v", code, out)
	}
	if msgs, _ := f.srv.st.GetByIDAnySender("i2"); len(msgs) != 0 {
		t.Fatalf("conflict side effect: %d", len(msgs))
	}

	// The same key is scoped by actor: bob executes, not replay alice.
	code, out, hdr = idemDo(t, f, "/messages",
		map[string]any{"id": "i1", "to": "alice", "from": "bob", "payload": "actor scoped idempotency"}, f.tok["bob"], "k1")
	if code != 200 || hdr.Get("X-Idempotency-Replay") != "" {
		t.Fatalf("actor isolation: %d %+v hdr=%v", code, out, hdr)
	}

	// 4xx responses are not cached: the same key can be retried with a fix.
	code, out, _ = idemDo(t, f, "/messages",
		map[string]any{"id": "bad1", "to": "bob", "from": "alice", "payload": ""}, f.tok["alice"], "k-retry")
	if code != 400 {
		t.Fatalf("bad request: %d %+v", code, out)
	}
	code, out, _ = idemDo(t, f, "/messages",
		map[string]any{"id": "bad1", "to": "bob", "from": "alice", "payload": "now with a valid payload"}, f.tok["alice"], "k-retry")
	if code != 200 {
		t.Fatalf("retry after 4xx: %d %+v", code, out)
	}

	// Admin route replay.
	cookie := f.adminLogin(t)
	code, out, _ = idemAdminDo(t, f, "/admin/runs", map[string]any{"id": "run-idem", "objective": "x"}, cookie, "rk1")
	if code != 200 {
		t.Fatalf("admin run: %d %+v", code, out)
	}
	code, out, hdr = idemAdminDo(t, f, "/admin/runs", map[string]any{"id": "run-idem", "objective": "x"}, cookie, "rk1")
	if code != 200 || hdr.Get("X-Idempotency-Replay") != "1" {
		t.Fatalf("admin replay: %d %+v hdr=%v", code, out, hdr)
	}

	code, out = f.doAuth(t, "GET", "/admin/health", nil, cookie)
	if code != 200 {
		t.Fatalf("health: %d %+v", code, out)
	}
	idem, _ := out["idempotency"].(map[string]any)
	if idem == nil || idem["replays_total"].(float64) < 2 || idem["conflicts_total"].(float64) < 1 ||
		idem["stored_keys"].(float64) < 3 {
		t.Fatalf("idempotency health: %+v", out)
	}
}

func TestIdempotencyConcurrentSameKey(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "muse")
	body := map[string]any{"id": "i-conc", "to": "bob", "from": "alice", "payload": "concurrent idempotency body"}
	var replays atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _, hdr := idemDo(t, f, "/messages", body, f.tok["alice"], "k-conc")
			if code != 200 {
				t.Errorf("concurrent code = %d", code)
			}
			if hdr.Get("X-Idempotency-Replay") == "1" {
				replays.Add(1)
			}
		}()
	}
	wg.Wait()
	if replays.Load() != 5 {
		t.Fatalf("replays = %d, want 5", replays.Load())
	}
	if msgs, _ := f.srv.st.GetByIDAnySender("i-conc"); len(msgs) != 1 {
		t.Fatalf("concurrent duplicated message: %d", len(msgs))
	}
}

func TestIdempotencyDoesNotCache429(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "alice", "muse")
	var calls atomic.Int32
	h := f.srv.idempotencyMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, `{"ok":false,"error":"rate_limited"}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	}))
	do := func() (int, http.Header) {
		req := httptest.NewRequest("POST", "/messages", bytes.NewReader([]byte(`{}`)))
		req.Header.Set("Authorization", "Bearer "+f.tok["alice"])
		req.Header.Set("Idempotency-Key", "k-429")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Header()
	}
	if code, _ := do(); code != 429 {
		t.Fatalf("first = %d", code)
	}
	code, hdr := do()
	if code != 200 || hdr.Get("X-Idempotency-Replay") != "" {
		t.Fatalf("second = %d replay=%q (429 must not be cached)", code, hdr.Get("X-Idempotency-Replay"))
	}
	if calls.Load() != 2 {
		t.Fatalf("handler calls = %d, want 2", calls.Load())
	}
}

// A peer may legally register as id="admin"; that must not share the operator
// admin idempotency namespace. The peer actor is namespaced as "peer:<id>".
func TestIdempotencyAdminPeerNamespaceIsolation(t *testing.T) {
	f := newFixture(t)
	f.registerPeer(t, "admin", "muse")
	wireWork(t, f)
	cookie := f.adminLogin(t)

	code, out, _ := idemAdminDo(t, f, "/admin/runs",
		map[string]any{"id": "run-admin-idem", "objective": "operator"}, cookie, "k-collide")
	if code != 200 {
		t.Fatalf("admin run: %d %+v", code, out)
	}
	code, out, hdr := idemDo(t, f, "/runs",
		map[string]any{"id": "run-peer-idem", "objective": "peer"}, f.tok["admin"], "k-collide")
	if code != 200 || hdr.Get("X-Idempotency-Replay") != "" {
		t.Fatalf("peer run collided with admin namespace: %d %+v hdr=%v", code, out, hdr)
	}
	if rec, _ := f.srv.st.GetIdempotencyKey("admin", "k-collide"); rec == nil {
		t.Fatal("admin idempotency record missing")
	}
	if rec, _ := f.srv.st.GetIdempotencyKey("peer:admin", "k-collide"); rec == nil {
		t.Fatal("peer idempotency record missing")
	}
}
