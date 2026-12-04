package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AlixWang/agent-relay/internal/config"
)

func TestPreAuthFailureWindowReturns429(t *testing.T) {
	f := newFixtureWithConfig(t, func(c *config.Config) {
		c.MaxPreAuthFailsPerMin = 3
		c.MaxPreAuthPerIP = 0
	})
	// Wrong admin password three times: each is a counted failure.
	for i := 0; i < 3; i++ {
		code, _ := f.do(t, "POST", "/admin/login", map[string]any{"password": "nope"}, "")
		if code != 401 {
			t.Fatalf("attempt %d: %d", i, code)
		}
	}
	req := httptest.NewRequest("POST", "/admin/login", strings.NewReader(`{"password":"nope"}`))
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("fourth attempt: %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 without Retry-After")
	}
	if f.srv.preAuth.RejectedTotal() == 0 {
		t.Fatal("rejected counter not incremented")
	}
	// The correct password is blocked too: the gate is per-IP, not per
	// credential. This is the point of the failure window.
	code, _ := f.do(t, "POST", "/admin/login", map[string]any{"password": "secret"}, "")
	if code != http.StatusTooManyRequests {
		t.Fatalf("valid login during block: %d, want 429", code)
	}
}

func TestPreAuthBearerFailuresAreCounted(t *testing.T) {
	f := newFixtureWithConfig(t, func(c *config.Config) {
		c.MaxPreAuthFailsPerMin = 2
		c.MaxPreAuthPerIP = 0
	})
	f.registerPeer(t, "alice", "muse")
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest("GET", "/messages?for=alice", nil)
		req.Header.Set("Authorization", "Bearer not-a-token")
		rec := httptest.NewRecorder()
		f.mux.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatalf("bad token %d: %d", i, rec.Code)
		}
	}
	req := httptest.NewRequest("GET", "/messages?for=alice", nil)
	req.Header.Set("Authorization", "Bearer not-a-token")
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third bad token: %d, want 429", rec.Code)
	}
}

// A legitimate request must never feed the failure window: the test suite
// (and real fleets behind one proxy IP) issue far more than the cap.
func TestPreAuthLegitimateTrafficIsNotCounted(t *testing.T) {
	f := newFixtureWithConfig(t, func(c *config.Config) {
		c.MaxPreAuthFailsPerMin = 3
		c.MaxPreAuthPerIP = 64
	})
	f.registerPeer(t, "alice", "muse")
	f.registerPeer(t, "bob", "claw")
	for i := 0; i < 30; i++ {
		code, out := f.do(t, "POST", "/messages", map[string]any{
			"id": fmt.Sprintf("m%d", i), "to": "alice", "from": "bob", "payload": "hello",
		}, f.tok["bob"])
		if code != 200 || out["ok"] != true {
			t.Fatalf("send %d: %d %+v", i, code, out)
		}
	}
	for i := 0; i < 10; i++ {
		code, _ := f.do(t, "POST", "/admin/login", map[string]any{"password": "secret"}, "")
		if code != 200 {
			t.Fatalf("valid login %d: %d", i, code)
		}
	}
	if got := f.srv.preAuth.RejectedTotal(); got != 0 {
		t.Fatalf("legitimate traffic rejected %d times", got)
	}
	f.srv.preAuth.mu.Lock()
	fails := len(f.srv.preAuth.fails["192.0.2.1"])
	f.srv.preAuth.mu.Unlock()
	if fails != 0 {
		t.Fatalf("legitimate traffic recorded %d failures", fails)
	}
}

func TestPreAuthConcurrentLimitPerIP(t *testing.T) {
	g := newPreAuthGate(1, 0)
	release, retry, ok := g.begin("10.0.0.1")
	if !ok {
		t.Fatalf("first request rejected: retry=%d", retry)
	}
	if _, retry, ok := g.begin("10.0.0.1"); ok || retry != 5 {
		t.Fatalf("second concurrent request admitted: ok=%v retry=%d", ok, retry)
	}
	// Another IP has its own budget.
	release2, _, ok := g.begin("10.0.0.2")
	if !ok {
		t.Fatal("other IP rejected")
	}
	release()
	release()
	release2()
	if release3, _, ok := g.begin("10.0.0.1"); !ok {
		t.Fatal("slot not released")
	} else {
		release3()
	}
	if got := g.RejectedTotal(); got != 1 {
		t.Fatalf("rejected = %d, want 1", got)
	}
}

func TestPreAuthZeroDisables(t *testing.T) {
	g := newPreAuthGate(0, 0)
	for i := 0; i < 100; i++ {
		release, _, ok := g.begin("ip")
		if !ok {
			t.Fatalf("zero-config gate rejected request %d", i)
		}
		release()
		g.recordFail("ip")
	}
	if g.blocked("ip") {
		t.Fatal("zero failure limit blocked the IP")
	}
	release, _, ok := g.begin("ip")
	if !ok {
		t.Fatal("zero-config gate rejected after failures")
	}
	release()
	if g.RejectedTotal() != 0 {
		t.Fatal("zero-config gate counted a rejection")
	}
}

// Two goroutines hammering the same IP must never let more than the cap in
// and must never deadlock. Every goroutine attempts begin while the admitted
// ones still hold their slots, so the limit is actually exercised.
func TestPreAuthConcurrentHammer(t *testing.T) {
	g := newPreAuthGate(4, 0)
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted := 0
	var attempted atomic.Int32
	finish := make(chan struct{})
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, _, ok := g.begin("ip")
			attempted.Add(1)
			if !ok {
				return
			}
			mu.Lock()
			admitted++
			mu.Unlock()
			<-finish
			release()
		}()
	}
	for attempted.Load() < 32 {
		time.Sleep(time.Millisecond)
	}
	close(finish)
	wg.Wait()
	if admitted == 0 || admitted > 4 {
		t.Fatalf("admitted = %d, want 1..4", admitted)
	}
	if g.RejectedTotal() == 0 {
		t.Fatal("expected concurrent rejections")
	}
}
