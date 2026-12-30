package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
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
	cmd := filteredCommand(context.Background(), "sqlite3", dbPath, sql.String())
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
	cmd := filteredCommand(context.Background(), "sqlite3", dbPath, sql)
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
