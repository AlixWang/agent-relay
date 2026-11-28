package muse

// Round-2 Codex review, PARTIAL MEDIUM 4: the approval list/decide calls used
// to block on the Noise writer's ordinary mutex before reaching the
// context-aware WebSocket write. These tests exercise the narrow context-aware
// writer path and prove ordinary chat traffic keeps its blocking behavior.

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/AlixWang/agent-relay/internal/muse/musetest"
)

func newCtxWriteNoiseConn(t *testing.T) (*noiseConn, *musetest.Server) {
	t.Helper()
	ws := musetest.New(t)
	ws.SetHandler(func(r musetest.Request) musetest.Response {
		return musetest.Response{Status: 200, Body: []byte(`{"ok":true}`), EndBody: true}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialNoiseConn(ctx, &http.Client{Timeout: 3 * time.Second}, ws.URL, "vm-ctxwrite", "token")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if err := conn.handshake(ctx, 2*time.Second); err != nil {
		conn.close()
		t.Fatalf("handshake: %v", err)
	}
	t.Cleanup(conn.close)
	return conn, ws
}

func ctxWriteFrame(streamID int64) *serviceFrame {
	return &serviceFrame{
		StreamID: streamID,
		Request:  buildAppRequest(http.MethodGet, "/approvals", nil, nil),
	}
}

func waitCtxWriteRequests(t *testing.T, ws *musetest.Server, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(ws.Requests()) >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("expected %d request(s) at the loopback Noise server, got %d", want, len(ws.Requests()))
}

// A writer already in progress must not hold a sentinel/approval call past its
// deadline, and the abandoned call must not advance the Noise send cipher.
func TestNoiseContextAwareWriterHonorsDeadline(t *testing.T) {
	conn, ws := newCtxWriteNoiseConn(t)
	conn.writeMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := conn.sendServiceFrameWithServiceContext(ctx, chatProbeService, ctxWriteFrame(1))
	elapsed := time.Since(start)
	conn.writeMu.Unlock()
	if err == nil {
		t.Fatal("context-aware write acquired a held writer instead of timing out")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline error, got %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("context-aware acquisition waited too long: %s", elapsed)
	}
	if got := len(ws.Requests()); got != 0 {
		t.Fatalf("timed-out call sent %d request(s)", got)
	}

	// The aborted call must not have advanced the send cipher: this ordinary
	// frame has to decrypt on the first try at the loopback server.
	if err := conn.sendServiceFrame(context.Background(), ctxWriteFrame(2)); err != nil {
		t.Fatalf("normal send after a timed-out call: %v", err)
	}
	waitCtxWriteRequests(t, ws, 1)
}

// An already-expired context must fail before encryptFrame advances the send
// cipher, even when the writer is free.
func TestNoiseContextAwareWriterChecksDeadlineBeforeCipher(t *testing.T) {
	conn, ws := newCtxWriteNoiseConn(t)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := conn.sendServiceFrameWithServiceContext(ctx, chatProbeService, ctxWriteFrame(1)); err == nil {
		t.Fatal("expired context still sent a frame")
	}
	if err := conn.sendServiceFrame(context.Background(), ctxWriteFrame(2)); err != nil {
		t.Fatalf("normal send after expired context: %v", err)
	}
	waitCtxWriteRequests(t, ws, 1)
}

// Ordinary chat traffic (service 0) keeps the historical blocking mutex
// behavior; only the approval calls use the context-aware path.
func TestNoiseOrdinaryWriterStillBlocks(t *testing.T) {
	conn, ws := newCtxWriteNoiseConn(t)
	conn.writeMu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- conn.sendServiceFrame(context.Background(), ctxWriteFrame(7))
	}()
	select {
	case err := <-done:
		t.Fatalf("ordinary write did not block on the held writer: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	conn.writeMu.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("ordinary write after release: %v", err)
	}
	waitCtxWriteRequests(t, ws, 1)
}
