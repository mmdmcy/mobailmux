package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOIDCPermitsRequiresVerifiedEmail(t *testing.T) {
	cfg := &OIDCConfig{
		AllowedSubjects: []string{"subj-ok"},
		AllowedEmails:   []string{"alice@example.com"},
	}
	email := "Alice@Example.com"
	f := false
	tr := true

	if cfg.permits("other", &email, nil) {
		t.Fatal("expected nil email_verified to be rejected")
	}
	if cfg.permits("other", &email, &f) {
		t.Fatal("expected email_verified=false to be rejected")
	}
	if !cfg.permits("other", &email, &tr) {
		t.Fatal("expected email_verified=true to be allowed")
	}
	if !cfg.permits("subj-ok", &email, &f) {
		t.Fatal("expected allowed subject to bypass email_verified check")
	}
}

func TestAppendMessageRejectsDeletedSession(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := newSessionStore(filepath.Join(tmp, "data"), []string{ws})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.create("codex", ws, "", "", "Temp", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.delete(sess.ID); err != nil {
		t.Fatal(err)
	}
	err = store.appendMessage(sess.ID, Message{Role: "assistant", Text: "late"})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("appendMessage after delete err = %v, want os.ErrNotExist", err)
	}
	histPath, _ := store.historyPath(sess.ID)
	if _, statErr := os.Stat(histPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("history file recreated after delete: statErr=%v", statErr)
	}
}

func TestPrepareTurnAndQueueRevalidateCwd(t *testing.T) {
	tmp := t.TempDir()
	allowed := filepath.Join(tmp, "allowed")
	removed := filepath.Join(tmp, "removed")
	for _, d := range []string{allowed, removed} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dataDir := filepath.Join(tmp, "data")
	oldStore, err := newSessionStore(dataDir, []string{allowed, removed})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := oldStore.create("codex", removed, "", "", "Old", "")
	if err != nil {
		t.Fatal(err)
	}

	// Narrow roots so the persisted session's CWD is no longer allowed.
	store, err := newSessionStore(dataDir, []string{allowed})
	if err != nil {
		t.Fatal(err)
	}
	srv := &server{
		sessions: store,
		runs:     newRunManager(),
	}
	req := httptest.NewRequest("POST", "/api/sessions/"+sess.ID+"/send", nil)
	_, status, msg := srv.prepareTurn(req, sess.ID, "hi", nil, "", nil)
	if status != 403 || !strings.Contains(msg, "allowed roots") {
		t.Fatalf("prepareTurn status=%d msg=%q, want 403 outside allowed roots", status, msg)
	}

	ctx, cancel := context.WithCancel(context.Background())
	run := newActiveRun(cancel)
	srv.runs.mu.Lock()
	srv.runs.runs[sess.ID] = run
	srv.runs.mu.Unlock()
	srv.startQueuedTurn(ctx, cancel, run, sess.ID, QueuedMessage{ID: "q1", Text: "queued"})
	if srv.runs.isActive(sess.ID) {
		t.Fatal("expected startQueuedTurn to refuse session outside allowed roots")
	}
}

func TestFilteredCommandStripsSecrets(t *testing.T) {
	t.Setenv("MBX_WEB_TOKEN", "top-secret-token")
	t.Setenv("MBX_WEB_OIDC_CLIENT_SECRET", "top-secret-oidc")
	cmd := filteredCommand(context.Background(), "true")
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "MBX_WEB_TOKEN=") || strings.HasPrefix(kv, "MBX_WEB_OIDC_CLIENT_SECRET=") {
			t.Fatalf("filteredCommand leaked secret env var: %s", kv)
		}
	}
}

func TestConsultMaxDepthPropagationAndStdinCap(t *testing.T) {
	tmp := t.TempDir()
	// Propagates MBX_CONSULT_MAX_DEPTH in built request.
	cfg := consultConfig{
		Cwd:      tmp,
		Mode:     "read-only",
		Prompt:   "review",
		Depth:    0,
		MaxDepth: 1,
	}
	req, _, err := buildConsultRequest(cfg, "agy", "agy")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(req.ExtraEnv, "MBX_CONSULT_MAX_DEPTH=1") {
		t.Fatalf("expected MBX_CONSULT_MAX_DEPTH=1 in ExtraEnv, got %v", req.ExtraEnv)
	}

	// Child cannot raise inherited MBX_CONSULT_MAX_DEPTH.
	t.Setenv("MBX_CONSULT_DEPTH", "1")
	t.Setenv("MBX_CONSULT_MAX_DEPTH", "1")
	var out, errBuf bytes.Buffer
	code := runConsultCLIWithIO([]string{"--dry-run", "--max-depth", "5", "--cwd", tmp, "agy", "nested"}, nil, &out, &errBuf)
	if code == 0 || !strings.Contains(errBuf.String(), "depth limit reached") {
		t.Fatalf("expected depth limit error, code=%d stderr=%q", code, errBuf.String())
	}

	// Stdin over 2 MiB is rejected instead of silently truncated.
	t.Setenv("MBX_CONSULT_DEPTH", "")
	t.Setenv("MBX_CONSULT_MAX_DEPTH", "")
	out.Reset()
	errBuf.Reset()
	big := strings.NewReader(strings.Repeat("a", (2<<20)+1))
	code = runConsultCLIWithIO([]string{"--dry-run", "--cwd", tmp, "agy"}, big, &out, &errBuf)
	if code == 0 || !strings.Contains(errBuf.String(), "exceeds") {
		t.Fatalf("expected stdin limit error, code=%d stderr=%q", code, errBuf.String())
	}
}

func TestFinishAndPopNextPausesQueueOnError(t *testing.T) {
	rm := newRunManager()
	_, cancel := context.WithCancel(context.Background())
	run, err := rm.start("s1", cancel)
	if err != nil {
		t.Fatal(err)
	}
	rm.mu.Lock()
	rm.queues["s1"] = []QueuedMessage{{ID: "q1", Text: "follow up"}}
	rm.mu.Unlock()

	next, _, _, _ := rm.finishAndPopNext("s1", run, false, &StreamEvent{Type: "done"})
	if next != nil {
		t.Fatal("expected queued turn NOT to auto-pop when allowDrain=false")
	}
	rm.mu.Lock()
	paused := rm.paused["s1"]
	qLen := len(rm.queues["s1"])
	rm.mu.Unlock()
	if !paused || qLen != 1 {
		t.Fatalf("expected queue paused with 1 item remaining, paused=%v qLen=%d", paused, qLen)
	}
}

func TestReadBoundedLineAndPartialHistoryIndex(t *testing.T) {
	big := strings.Repeat("x", 2048) + "\n" + `{"role":"user","text":"after"}` + "\n"
	r := bufio.NewReaderSize(strings.NewReader(big), 64)
	_, totalLen, endedNL, tooLong, err := readBoundedLine(r, 256)
	if err != nil || !endedNL || !tooLong || totalLen != 2049 {
		t.Fatalf("oversized line: totalLen=%d endedNL=%v tooLong=%v err=%v", totalLen, endedNL, tooLong, err)
	}
	line, lineLen, endedNL, tooLong, err := readBoundedLine(r, 256)
	if err != nil || !endedNL || tooLong || lineLen != 31 || !strings.Contains(string(line), "after") {
		t.Fatalf("line after oversized: line=%q len=%d endedNL=%v tooLong=%v err=%v", line, lineLen, endedNL, tooLong, err)
	}

	// Partial trailing line in history index must not be permanently skipped once completed.
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(ws, 0o755)
	store, err := newSessionStore(filepath.Join(tmp, "data"), []string{ws})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.create("codex", ws, "", "", "Partial", "")
	if err != nil {
		t.Fatal(err)
	}
	hp, _ := store.historyPath(sess.ID)
	line1 := `{"id":"1","role":"user","text":"first"}` + "\n"
	part1 := `{"id":"2","role":"assistant",`
	part2 := `"text":"second"}` + "\n"
	if err := os.WriteFile(hp, []byte(line1+part1), 0o600); err != nil {
		t.Fatal(err)
	}
	_, spans, _, err := store.getOrBuildHistoryIndex(sess.ID)
	if err != nil || len(spans) != 1 {
		t.Fatalf("initial partial index len=%d err=%v, want 1", len(spans), err)
	}
	// Ensure mtime advances or differs on append.
	f, err := os.OpenFile(hp, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(part2)
	_ = f.Close()
	future := time.Now().Add(time.Second)
	_ = os.Chtimes(hp, future, future)

	_, spans, _, err = store.getOrBuildHistoryIndex(sess.ID)
	if err != nil || len(spans) != 2 {
		t.Fatalf("completed index len=%d err=%v, want 2", len(spans), err)
	}
}

func TestStructuredAgyErrorMessageParsed(t *testing.T) {
	base := t.TempDir()
	convID := "conv-err-1"
	logDir := filepath.Join(base, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rec := map[string]any{
		"step_index": 1,
		"type":       "ERROR_MESSAGE",
		"created_at": time.Now().UTC().Format(time.RFC3339Nano),
		"error": map[string]any{
			"type":    "rate_limit",
			"message": "quota exceeded",
		},
	}
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	sum, ok := readChildTranscriptSummary(base, convID)
	if !ok || !strings.Contains(sum.Error, "rate_limit: quota exceeded") {
		t.Fatalf("readChildTranscriptSummary ok=%v error=%q", ok, sum.Error)
	}

	win, err := readAgyTranscriptWindowFromBase(base, convID, 10, false, 0)
	if err != nil || len(win.Messages) != 1 || !strings.Contains(win.Messages[0].Text, "rate_limit: quota exceeded") {
		t.Fatalf("readAgyTranscriptWindowFromBase err=%v msgs=%+v", err, win.Messages)
	}
}

func TestHandleDeleteSessionWaitsForActiveRun(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(ws, 0o755)
	store, err := newSessionStore(filepath.Join(tmp, "data"), []string{ws})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.create("codex", ws, "", "", "Running", "")
	if err != nil {
		t.Fatal(err)
	}
	srv := &server{sessions: store, runs: newRunManager()}
	_, cancel := context.WithCancel(context.Background())
	run, err := srv.runs.start(sess.ID, cancel)
	if err != nil {
		t.Fatal(err)
	}

	finished := make(chan struct{})
	go func() {
		time.Sleep(40 * time.Millisecond)
		// Simulate delayed completion trying to append a cancelled message before closing run.done.
		_ = srv.sessions.appendMessage(sess.ID, Message{Role: "assistant", StopReason: "cancelled"})
		srv.runs.finish(sess.ID, run)
		close(finished)
	}()

	req := httptest.NewRequest("DELETE", "/api/sessions/"+sess.ID, nil)
	req.SetPathValue("id", sess.ID)
	rec := httptest.NewRecorder()
	srv.handleDeleteSession(rec, req)
	if rec.Code != 200 {
		t.Fatalf("handleDeleteSession status=%d body=%s", rec.Code, rec.Body.String())
	}
	<-finished

	if _, ok := store.get(sess.ID); ok {
		t.Fatal("expected session removed from store")
	}
	hp, _ := store.historyPath(sess.ID)
	if _, err := os.Stat(hp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("history file still exists after delete: %v", err)
	}
}

func TestEnsureManagedSessionLookupFallbackAndRejectsUnresolved(t *testing.T) {
	tmp := t.TempDir()
	ws1 := filepath.Join(tmp, "ws1")
	ws2 := filepath.Join(tmp, "ws2")
	_ = os.MkdirAll(ws1, 0o755)
	_ = os.MkdirAll(ws2, 0o755)
	store, err := newSessionStore(filepath.Join(tmp, "data"), []string{ws1, ws2})
	if err != nil {
		t.Fatal(err)
	}
	agyDir := filepath.Join(tmp, "agy")
	_ = os.MkdirAll(agyDir, 0o755)
	srv := &server{
		sessions: store,
		runs:     newRunManager(),
		agyBase:  agyDir,
	}
	req := httptest.NewRequest("GET", "/api/sessions/agy:missing-id", nil)
	if _, err := srv.ensureManagedSession(req, agySessionPrefix+"missing-id"); err == nil {
		t.Fatal("expected error for unresolved workspace instead of falling back to roots[0]")
	}

	// Build a SQLite DB with 52 rows so the target conversation falls outside LIMIT 50.
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not installed")
	}
	dbPath := filepath.Join(agyDir, "conversation_summaries.db")
	var sql strings.Builder
	sql.WriteString(`CREATE TABLE conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		title TEXT,
		preview TEXT,
		workspace_uris TEXT,
		last_modified_time TEXT,
		non_top_level INTEGER,
		nesting_depth INTEGER,
		parent_conversation_id TEXT,
		spawner_conversation_id TEXT,
		killed INTEGER
	);`)
	// Target row is oldest and uses ws2 (not roots[0]).
	sql.WriteString("INSERT INTO conversation_summaries VALUES ('older-target','Older Target','','[\"file://" + ws2 + "\"]','2026-01-01T00:00:00Z',0,0,'','',0);")
	for i := 1; i <= 51; i++ {
		ts := time.Date(2026, 2, 1, 0, i, 0, 0, time.UTC).Format(time.RFC3339)
		sql.WriteString("INSERT INTO conversation_summaries VALUES ('recent-" + itoa(i) + "','Recent','','[\"file://" + ws1 + "\"]','" + ts + "',0,0,'','',0);")
	}
	cmd := filteredCommand(context.Background(), sqliteBin, dbPath, sql.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 setup failed: %v: %s", err, out)
	}

	sess, err := srv.ensureManagedSession(req, agySessionPrefix+"older-target")
	if err != nil {
		t.Fatalf("ensureManagedSession older target failed: %v", err)
	}
	realWS2, _ := filepath.EvalSymlinks(ws2)
	if sess.Cwd != realWS2 {
		t.Fatalf("ensureManagedSession picked cwd=%q, want %q", sess.Cwd, realWS2)
	}
}

func TestListAgySubagentsNewestFailedChildNotSkipped(t *testing.T) {
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not installed")
	}
	base := t.TempDir()
	dbPath := filepath.Join(base, "conversation_summaries.db")
	sql := `CREATE TABLE conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		title TEXT,
		preview TEXT,
		agent_name TEXT,
		status TEXT,
		step_count INTEGER,
		last_modified_time TEXT,
		not_fully_idle INTEGER,
		killed INTEGER,
		has_waiting_steps INTEGER,
		parent_conversation_id TEXT,
		spawner_conversation_id TEXT
	);
	INSERT INTO conversation_summaries VALUES ('child-1','C1','','research','CASCADE_RUN_STATUS_IDLE',1,'2026-12-30T10:01:00Z',0,0,0,'parent-1','');
	INSERT INTO conversation_summaries VALUES ('child-2','C2','','research','CASCADE_RUN_STATUS_IDLE',1,'2026-12-30T10:02:00Z',0,0,0,'parent-1','');
	INSERT INTO conversation_summaries VALUES ('child-3','C3','','research','CASCADE_RUN_STATUS_IDLE',1,'2026-12-30T10:03:00Z',0,0,0,'parent-1','');
	INSERT INTO conversation_summaries VALUES ('child-4','C4','','research','CASCADE_RUN_STATUS_IDLE',1,'2026-12-30T10:04:00Z',0,0,0,'parent-1','');`
	cmd := filteredCommand(context.Background(), sqliteBin, dbPath, sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 setup failed: %v: %s", err, out)
	}

	logDir := filepath.Join(base, "brain", "child-4", ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	errRec := `{"step_index":0,"type":"ERROR_MESSAGE","created_at":"2026-12-30T10:04:00Z","error":{"type":"crash","message":"boom"}}` + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(errRec), 0o600); err != nil {
		t.Fatal(err)
	}

	subs := listAgySubagents(context.Background(), base, "parent-1", nil, time.Time{}, nil)
	found := false
	for _, s := range subs {
		if s.ID == "child-4" {
			found = true
			if s.Status != "error" || !strings.Contains(s.Error, "boom") {
				t.Fatalf("newest child-4 status=%q error=%q, want error containing boom", s.Status, s.Error)
			}
		}
	}
	if !found {
		t.Fatalf("child-4 not returned in %+v", subs)
	}
}

func TestDeleteSessionRejectsQueuedWhileStopping(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := newSessionStore(filepath.Join(tmp, "data"), []string{ws})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.create("codex", ws, "", "", "Del Race", "")
	if err != nil {
		t.Fatal(err)
	}
	srv := &server{sessions: store, runs: newRunManager()}
	ctx, cancel := context.WithCancel(context.Background())
	run, err := srv.runs.start(sess.ID, cancel)
	if err != nil {
		t.Fatal(err)
	}

	delDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodDelete, "/api/sessions/"+sess.ID, nil)
		req.SetPathValue("id", sess.ID)
		rec := httptest.NewRecorder()
		srv.handleDeleteSession(rec, req)
		delDone <- rec.Code
	}()

	// Wait until handleDeleteSession has cancelled the active turn.
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("handleDeleteSession did not cancel active turn")
	}

	// Enqueue while delete waits for run.done must be rejected.
	if _, _, _, _, _, enqErr := srv.runs.enqueueOrStart(sess.ID, QueuedMessage{ID: "q-late", Text: "late"}); enqErr == nil {
		t.Fatal("expected enqueueOrStart to fail while session is being deleted")
	}

	srv.runs.finish(sess.ID, run)

	select {
	case code := <-delDone:
		if code != http.StatusOK {
			t.Fatalf("handleDeleteSession status=%d, want 200", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handleDeleteSession did not finish")
	}
	if q := srv.runs.listQueue(sess.ID); len(q) != 0 {
		t.Fatalf("expected empty queue after delete, got %+v", q)
	}
	if !srv.runs.isIdle() {
		t.Fatal("expected RunManager idle after delete")
	}
}

func TestDrainAndStartQueuedTurnPreservePromptOnBadCwd(t *testing.T) {
	tmp := t.TempDir()
	allowed := filepath.Join(tmp, "allowed")
	removed := filepath.Join(tmp, "removed")
	for _, d := range []string{allowed, removed} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dataDir := filepath.Join(tmp, "data")
	oldStore, err := newSessionStore(dataDir, []string{allowed, removed})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := oldStore.create("codex", removed, "", "", "Bad CWD", "")
	if err != nil {
		t.Fatal(err)
	}
	store, err := newSessionStore(dataDir, []string{allowed})
	if err != nil {
		t.Fatal(err)
	}
	srv := &server{sessions: store, runs: newRunManager()}
	srv.runs.mu.Lock()
	srv.runs.queues[sess.ID] = []QueuedMessage{{ID: "q1", Text: "keep-me"}}
	srv.runs.mu.Unlock()

	req := httptest.NewRequest(http.MethodPost, "/api/sessions/"+sess.ID+"/queue/drain", nil)
	req.SetPathValue("id", sess.ID)
	rec := httptest.NewRecorder()
	srv.handleDrainQueue(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("handleDrainQueue status=%d body=%s, want 403", rec.Code, rec.Body.String())
	}
	var resp struct {
		Started bool            `json:"started"`
		Queued  []QueuedMessage `json:"queued_messages"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode drain response: %v", err)
	}
	if resp.Started {
		t.Fatal("expected started=false when workspace validation fails")
	}
	if len(resp.Queued) != 1 || resp.Queued[0].Text != "keep-me" {
		t.Fatalf("expected queued prompt preserved, got %+v", resp.Queued)
	}

	// Direct startQueuedTurn race must also preserve the item at front and pause the queue.
	ctx, cancel := context.WithCancel(context.Background())
	run := newActiveRun(cancel)
	srv.runs.mu.Lock()
	delete(srv.runs.queues, sess.ID)
	srv.runs.runs[sess.ID] = run
	srv.runs.mu.Unlock()
	if err := srv.startQueuedTurn(ctx, cancel, run, sess.ID, QueuedMessage{ID: "q2", Text: "keep-race"}); err == nil {
		t.Fatal("expected startQueuedTurn error for invalid cwd")
	}
	if srv.runs.isActive(sess.ID) {
		t.Fatal("expected session inactive after startQueuedTurn failure")
	}
	if q := srv.runs.listQueue(sess.ID); len(q) != 1 || q[0].Text != "keep-race" {
		t.Fatalf("expected requeued prompt, got %+v", q)
	}
	if !srv.runs.queuePaused(sess.ID) {
		t.Fatal("expected queue paused after startQueuedTurn cwd failure")
	}
}

func TestHistoryIndexHandlesLargeAndOversizedRecords(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := newSessionStore(filepath.Join(tmp, "data"), []string{ws})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := store.create("codex", ws, "", "", "Large", "")
	if err != nil {
		t.Fatal(err)
	}
	bigText := strings.Repeat("x", 5*1024*1024)
	if err := store.appendMessage(sess.ID, Message{ID: "m1", Role: "user", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if err := store.appendMessage(sess.ID, Message{ID: "m2", Role: "assistant", Text: bigText}); err != nil {
		t.Fatal(err)
	}
	win, err := store.readHistoryWindow(sess.ID, 10, false, 0)
	if err != nil {
		t.Fatalf("readHistoryWindow: %v", err)
	}
	if win.Total != 2 || len(win.Messages) != 2 || len(win.Messages[1].Text) != len(bigText) {
		t.Fatalf("expected full 5 MiB assistant reply, got total=%d len=%d textLen=%d", win.Total, len(win.Messages), func() int {
			if len(win.Messages) > 1 {
				return len(win.Messages[1].Text)
			}
			return -1
		}())
	}
	all, err := store.readHistory(sess.ID)
	if err != nil {
		t.Fatalf("readHistory: %v", err)
	}
	if len(all) != 2 || len(all[1].Text) != len(bigText) {
		t.Fatalf("readHistory lost 5 MiB assistant reply: len=%d", len(all))
	}

	// Oversized span emits placeholder preserving role/id without loading full line.
	path, err := store.historyPath(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	pwin, err := readLocalWindowWithProse(path, []historySpan{{
		byteSpan:        byteSpan{off: 0, length: 0},
		hasText:         true,
		isAssistantText: false,
		oversized:       true,
	}}, 10, false, 0, 0)
	if err != nil || len(pwin.Messages) != 1 {
		t.Fatalf("placeholder window err=%v len=%d", err, len(pwin.Messages))
	}
	if pwin.Messages[0].ID != "m1" || pwin.Messages[0].Role != "user" || !strings.Contains(pwin.Messages[0].Text, "omitted") {
		t.Fatalf("unexpected oversized placeholder: %+v", pwin.Messages[0])
	}
}

func TestOversizedGenericKeepsToolOutputsAligned(t *testing.T) {
	base := t.TempDir()
	convID := "conv-align"
	logDir := filepath.Join(base, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	huge := strings.Repeat("z", maxJSONLLineBytes+1024)
	lines := []string{
		`{"step_index":0,"type":"PLANNER_RESPONSE","created_at":"2026-12-30T10:00:00Z","content":"running","tool_calls":[{"name":"t1","args":{}},{"name":"t2","args":{}},{"name":"t3","args":{}}]}`,
		`{"step_index":1,"type":"GENERIC","created_at":"2026-12-30T10:00:01Z","content":"out1"}`,
		`{"step_index":2,"type":"GENERIC","created_at":"2026-12-30T10:00:02Z","content":"` + huge + `"}`,
		`{"step_index":3,"type":"GENERIC","created_at":"2026-12-30T10:00:03Z","content":"out3"}`,
	}
	path := filepath.Join(logDir, "transcript.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	win, err := readAgyTranscriptWindowWithProse(base, convID, 10, false, 0, 0)
	if err != nil {
		t.Fatalf("readAgyTranscriptWindowWithProse: %v", err)
	}
	if len(win.Messages) != 1 || len(win.Messages[0].Tools) != 3 {
		t.Fatalf("unexpected transcript messages: %+v", win.Messages)
	}
	tools := win.Messages[0].Tools
	if tools[0].Output != "out1" || !strings.Contains(tools[1].Output, "omitted") || tools[2].Output != "out3" {
		t.Fatalf("transcript tool outputs shifted: t1=%q t2=%q t3=%q", tools[0].Output, tools[1].Output, tools[2].Output)
	}

	sum, ok := readChildTranscriptSummary(base, convID)
	if !ok {
		t.Fatal("readChildTranscriptSummary returned ok=false")
	}
	if len(sum.Tools) != 3 {
		t.Fatalf("expected 3 subagent tools, got %+v", sum.Tools)
	}
	if sum.Tools[0].Output != "out1" || !strings.Contains(sum.Tools[1].Output, "omitted") || sum.Tools[2].Output != "out3" {
		t.Fatalf("subagent tool outputs shifted: t1=%q t2=%q t3=%q", sum.Tools[0].Output, sum.Tools[1].Output, sum.Tools[2].Output)
	}
	if sum.PendingTool {
		t.Fatal("expected PendingTool=false after all 3 results including oversized middle result")
	}
}

func TestIndexHTMLScriptsDoNotBlockEachOther(t *testing.T) {
	raw, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(raw)
	appTag := `<script id="mbx-app-script" src="/app.js?v=__MBX_SHELL__" defer></script>`
	bootTag := `<script id="mbx-boot">__MBX_BOOT_SCRIPT__</script>`
	appIdx := strings.Index(html, appTag)
	bootIdx := strings.Index(html, bootTag)
	if appIdx < 0 {
		t.Fatalf("expected deferred #mbx-app-script tag in index.html")
	}
	if bootIdx < 0 {
		t.Fatalf("expected inline #mbx-boot watchdog tag in index.html")
	}
	if bootIdx < appIdx {
		t.Fatalf("expected #mbx-boot after #mbx-app-script so error listener attaches immediately")
	}
}

func TestDraftClearAndRetryPreSendTotalInvariants(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	const script = `
const fs = require("node:fs");
const assert = require("node:assert/strict");
const src = fs.readFileSync("static/app.js", "utf8");

// 1. Draft save tracks userEdited separately from pendingSubmissions.
const fnStart = src.indexOf("function saveCurrentDraft(");
const fnEnd = src.indexOf("function restoreDraft(");
assert.ok(fnStart >= 0 && fnEnd > fnStart, "saveCurrentDraft found");
const saveFnSrc = src.slice(fnStart, fnEnd);
assert.ok(saveFnSrc.includes("pending.userEdited"), "saveCurrentDraft checks pending.userEdited");
assert.ok(saveFnSrc.includes("state.drafts.get(sessionId) === pending.draftRef"), "saveCurrentDraft checks draftRef");

// Evaluate saveCurrentDraft in isolation to exercise typing then clearing follow-up.
const el = { promptInput: { value: "" } };
const state = {
  activeId: "s1",
  pendingImages: [],
  pendingSubmissions: new Map(),
  drafts: new Map(),
};
const persistStoredDrafts = () => {};
const saveCurrentDraft = new Function("el", "state", "persistStoredDrafts", saveFnSrc + "\nreturn saveCurrentDraft;")(el, state, persistStoredDrafts);

const submittedDraft = { text: "orig", images: [] };
state.drafts.set("s1", submittedDraft);
state.pendingSubmissions.set("s1", { text: "orig", images: [], draftRef: submittedDraft, userEdited: false });

// Empty save before user types preserves submitted draft.
saveCurrentDraft("s1", true);
assert.equal(state.drafts.get("s1"), submittedDraft);

// User types follow-up, then clears it -> draft must be deleted (not stuck on follow-up).
el.promptInput.value = "follow-up";
saveCurrentDraft("s1", true);
assert.equal(state.drafts.get("s1").text, "follow-up");
el.promptInput.value = "";
saveCurrentDraft("s1", true);
assert.equal(state.drafts.has("s1"), false);

// 2. preSendTotal excludes localOnly/live messages and rejection bubbles are marked localOnly.
assert.ok(src.includes("confirmedLocalCount"), "preSendTotal uses confirmedLocalCount");
assert.ok(src.includes("!m.localOnly && !m.live"), "confirmedLocalCount excludes localOnly and live messages");
assert.ok(src.includes("localOnly: true,\n      created_at"), "optimistic user/assistant messages marked localOnly");
assert.ok(src.includes("Request failed (${res.status})\x60, localOnly: true"), "HTTP rejection error bubble marked localOnly");
`
	cmd := exec.Command(nodeBin, "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node invariant check failed: %v\n%s", err, out)
	}
}
