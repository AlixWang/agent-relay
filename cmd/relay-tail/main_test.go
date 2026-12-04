package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func testCfg(t *testing.T, srv *httptest.Server) *cfg {
	t.Helper()
	dir := t.TempDir()
	cl := *srv.Client()
	cl.Timeout = 5 * time.Second
	return &cfg{
		relay: srv.URL, base: dir, ident: "tester", token: "tok",
		http:          &cl,
		seqPath:       filepath.Join(dir, ".last_seq"),
		verPath:       filepath.Join(dir, ".prompt_version"),
		stagedPath:    filepath.Join(dir, ".prompt_version.staged"),
		updatePath:    filepath.Join(dir, "prompt-update.md"),
		changePath:    filepath.Join(dir, "prompt-changes.json"),
		clientVerPath: filepath.Join(dir, ".client_version"),

		resourcesRevPath:    filepath.Join(dir, ".resources_rev"),
		resourcesStagedPath: filepath.Join(dir, ".resources_rev.staged"),
		mode:                "cursor",
		exclusive:           true,
		readTimeout:         2 * time.Second,
	}
}

func sseHandler(frame string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, frame)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
}

func TestHoldStreamControl4401(t *testing.T) {
	srv := httptest.NewServer(sseHandler("event: control\ndata: {\"type\":\"close\",\"code\":4401,\"reason\":\"token revoked\"}\n\n"))
	defer srv.Close()
	out := testCfg(t, srv).holdStream(0)
	if out.closeCode != 4401 || out.reason != "token revoked" {
		t.Fatalf("outcome: %+v", out)
	}
}

func TestHoldStreamControl4409Superseded(t *testing.T) {
	srv := httptest.NewServer(sseHandler("event: control\ndata: {\"type\":\"close\",\"code\":4409,\"reason\":\"superseded\",\"generation\":7}\n\n"))
	defer srv.Close()
	out := testCfg(t, srv).holdStream(0)
	if out.closeCode != 4409 {
		t.Fatalf("outcome: %+v", out)
	}
}

func TestHoldStreamControl4503CarriesRetry(t *testing.T) {
	srv := httptest.NewServer(sseHandler("event: control\ndata: {\"type\":\"close\",\"code\":4503,\"reason\":\"server draining\",\"retry_ms\":1234}\n\n"))
	defer srv.Close()
	out := testCfg(t, srv).holdStream(0)
	if out.closeCode != 4503 || out.retryMs != 1234 {
		t.Fatalf("outcome: %+v", out)
	}
}

// A nudge runs the heartbeat but must not end the held connection; the next
// message frame still arrives and advances the cursor.
func TestHoldStreamNudgeKeepsConnection(t *testing.T) {
	var heartbeats atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		heartbeats.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})
	mux.HandleFunc("/messages/stream", sseHandler(
		"event: control\ndata: {\"type\":\"nudge\",\"nudge_kind\":\"resources_update\"}\n\n"+
			"id: 42\nevent: message\ndata: {\"seq\":42,\"id\":\"m42\"}\n\n"))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := testCfg(t, srv)
	out := c.holdStream(0)
	if out.status != 200 || out.closeCode != 0 {
		t.Fatalf("outcome: %+v", out)
	}
	if heartbeats.Load() != 1 {
		t.Fatalf("heartbeats = %d, want 1 (nudge)", heartbeats.Load())
	}
	if got := c.readSeq(); got != 42 {
		t.Fatalf("cursor = %d, want 42", got)
	}
}

// A server that sends headers and then goes silent must be cut by the read
// watchdog instead of blocking forever.
func TestHoldStreamReadWatchdog(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() { close(release); srv.Close() }()

	c := testCfg(t, srv)
	c.readTimeout = 150 * time.Millisecond
	start := time.Now()
	done := make(chan streamOutcome, 1)
	go func() { done <- c.holdStream(0) }()
	select {
	case out := <-done:
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("watchdog took %s", elapsed)
		}
		if out.status == 200 {
			t.Fatalf("silent stream reported clean: %+v", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("read watchdog did not fire")
	}
}

func TestStreamURLParams(t *testing.T) {
	var seen atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.URL.RawQuery)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": ping\n\n")
	}))
	defer srv.Close()

	c := testCfg(t, srv)
	c.holdStream(7)
	q := seen.Load().(string)
	if !containsAll(q, "for=tester", "since=7", "exclusive=1") || containsAll(q, "mode=") {
		t.Fatalf("default query: %s", q)
	}

	c.mode = "scope_head"
	c.exclusive = false
	c.holdStream(0)
	q = seen.Load().(string)
	if !containsAll(q, "mode=scope_head") || containsAll(q, "exclusive=") {
		t.Fatalf("scope_head query: %s", q)
	}
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !contains(s, p) {
			return false
		}
	}
	return true
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestRunSSEExitCodes(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	})
	mux.HandleFunc("/messages/stream", sseHandler("event: control\ndata: {\"type\":\"close\",\"code\":4401}\n\n"))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	if code := testCfg(t, srv).runSSE(); code != 2 {
		t.Fatalf("4401 exit = %d, want 2", code)
	}

	mux2 := http.NewServeMux()
	mux2.HandleFunc("/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true}`)
	})
	mux2.HandleFunc("/messages/stream", sseHandler("event: control\ndata: {\"type\":\"close\",\"code\":4409}\n\n"))
	srv2 := httptest.NewServer(mux2)
	defer srv2.Close()
	c := testCfg(t, srv2)
	c.exitOnSuperseded = true
	if code := c.runSSE(); code != 3 {
		t.Fatalf("4409 exit = %d, want 3", code)
	}
}

func TestJitterDurationRange(t *testing.T) {
	base := 2 * time.Second
	lo, hi := base/2, base+base/2
	for i := 0; i < 2000; i++ {
		d := jitterDuration(base)
		if d < lo || d > hi {
			t.Fatalf("jitter %s outside [%s,%s]", d, lo, hi)
		}
	}
	if jitterDuration(0) != 0 {
		t.Fatal("zero base must stay zero")
	}
}
