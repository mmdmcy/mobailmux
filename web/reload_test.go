package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunManagerIdleTracking(t *testing.T) {
	rm := newRunManager()
	if !rm.isIdle() || rm.activeCount() != 0 || rm.totalQueuedCount() != 0 {
		t.Fatalf("new RunManager should be idle: idle=%v active=%d queued=%d", rm.isIdle(), rm.activeCount(), rm.totalQueuedCount())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if !rm.waitUntilIdle(ctx) {
		t.Fatal("expected waitUntilIdle to return true immediately when idle")
	}

	// Active turn blocks waitUntilIdle until finished.
	run, err := rm.start("s1", func() {})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if rm.isIdle() || rm.activeCount() != 1 || rm.totalQueuedCount() != 0 {
		t.Fatalf("unexpected busy state: idle=%v active=%d queued=%d", rm.isIdle(), rm.activeCount(), rm.totalQueuedCount())
	}

	// Context cancellation aborts waitUntilIdle promptly.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer shortCancel()
	if rm.waitUntilIdle(shortCtx) {
		t.Fatal("expected waitUntilIdle to return false when context expires")
	}

	// Enqueue an item while s1 is active; finishing without draining leaves queued item blocking idle.
	queued, _, _, _, _, err := rm.enqueueOrStart("s1", QueuedMessage{ID: "q1", Text: "follow up"})
	if err != nil || !queued {
		t.Fatalf("enqueueOrStart: queued=%v err=%v", queued, err)
	}
	if rm.totalQueuedCount() != 1 {
		t.Fatalf("expected totalQueuedCount=1, got %d", rm.totalQueuedCount())
	}

	waitDone := make(chan bool, 1)
	go func() {
		wctx, wcancel := context.WithTimeout(context.Background(), time.Second)
		defer wcancel()
		waitDone <- rm.waitUntilIdle(wctx)
	}()

	rm.finish("s1", run)
	if rm.isIdle() || rm.activeCount() != 0 || rm.totalQueuedCount() != 1 {
		t.Fatalf("expected queued item to keep RunManager busy: idle=%v active=%d queued=%d", rm.isIdle(), rm.activeCount(), rm.totalQueuedCount())
	}
	select {
	case got := <-waitDone:
		t.Fatalf("waitUntilIdle returned early while queued item remained: %v", got)
	case <-time.After(40 * time.Millisecond):
	}

	// Removing the last queued item notifies idle waiters immediately.
	removed, _ := rm.removeQueued("s1", "q1")
	if !removed {
		t.Fatal("expected q1 to be removed")
	}
	select {
	case got := <-waitDone:
		if !got {
			t.Fatal("expected waitUntilIdle to succeed after queue cleared")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("waitUntilIdle did not unblock after queue cleared")
	}

	// clearQueue also notifies idle waiters when no active turns remain.
	run2, err := rm.start("s2", func() {})
	if err != nil {
		t.Fatalf("start s2: %v", err)
	}
	if queued, _, _, _, _, err := rm.enqueueOrStart("s2", QueuedMessage{ID: "q2", Text: "later"}); err != nil || !queued {
		t.Fatalf("enqueue q2: queued=%v err=%v", queued, err)
	}
	rm.finish("s2", run2)
	idleCh := rm.idleSignal()
	rm.clearQueue("s2")
	select {
	case <-idleCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("idleSignal did not close after clearQueue")
	}
}

func TestHealthReportsActiveTurnsAndReloadPending(t *testing.T) {
	srv, _, _, _, _ := newTestServer(t, "agy", "codex")
	h := srv.handler()

	readHealth := func() struct {
		OK            bool `json:"ok"`
		ActiveTurns   int  `json:"active_turns"`
		ReloadPending bool `json:"reload_pending"`
	} {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/health status = %d, want 200", rec.Code)
		}
		var out struct {
			OK            bool `json:"ok"`
			ActiveTurns   int  `json:"active_turns"`
			ReloadPending bool `json:"reload_pending"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode health: %v", err)
		}
		return out
	}

	h0 := readHealth()
	if !h0.OK || h0.ActiveTurns != 0 || h0.ReloadPending {
		t.Fatalf("unexpected initial health: %+v", h0)
	}

	run, err := srv.runs.start("s-health", func() {})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	srv.reloadPending.Store(true)

	h1 := readHealth()
	if !h1.OK || h1.ActiveTurns != 1 || !h1.ReloadPending {
		t.Fatalf("unexpected busy/reloading health: %+v", h1)
	}

	srv.runs.finish("s-health", run)
	h2 := readHealth()
	if !h2.OK || h2.ActiveTurns != 0 || !h2.ReloadPending {
		t.Fatalf("unexpected drained/pending health: %+v", h2)
	}
}

func TestDrainForReloadLoopsWhenTurnStartsInGraceAndAbortsOnSignal(t *testing.T) {
	// 1. A turn starting during the grace window delays reload until it completes.
	rm := newRunManager()
	sigCh := make(chan os.Signal, 1)
	var logs []string
	done := make(chan bool, 1)
	go func() {
		_, ready := drainForReload(rm, sigCh, 80*time.Millisecond, func(format string, _ ...any) {
			logs = append(logs, format)
		})
		done <- ready
	}()

	time.Sleep(25 * time.Millisecond)
	run, err := rm.start("grace-turn", func() {})
	if err != nil {
		t.Fatalf("start grace-turn: %v", err)
	}
	// Reload must NOT complete while grace-turn is active.
	select {
	case ready := <-done:
		t.Fatalf("drainForReload returned early during grace-window turn: ready=%v", ready)
	case <-time.After(110 * time.Millisecond):
	}

	rm.finish("grace-turn", run)
	select {
	case ready := <-done:
		if !ready {
			t.Fatal("expected ready=true after grace-window turn finished")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("drainForReload did not finish after grace-window turn completed")
	}
	if len(logs) == 0 || !strings.Contains(logs[0], "idle") {
		t.Fatalf("expected idle reload log, got %v", logs)
	}

	// 2. SIGTERM while waiting aborts reload cleanly.
	run2, err := rm.start("abort-turn", func() {})
	if err != nil {
		t.Fatalf("start abort-turn: %v", err)
	}
	defer rm.finish("abort-turn", run2)

	abortDone := make(chan struct {
		sig   os.Signal
		ready bool
	}, 1)
	go func() {
		sig, ready := drainForReload(rm, sigCh, 50*time.Millisecond, func(string, ...any) {})
		abortDone <- struct {
			sig   os.Signal
			ready bool
		}{sig: sig, ready: ready}
	}()
	time.Sleep(20 * time.Millisecond)
	sigCh <- syscall.SIGTERM
	select {
	case res := <-abortDone:
		if res.ready || res.sig != syscall.SIGTERM {
			t.Fatalf("expected abort with SIGTERM, got %+v", res)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("drainForReload did not abort on SIGTERM")
	}
}
