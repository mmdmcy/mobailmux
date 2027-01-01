package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGzipMiddlewareAndStaticETag(t *testing.T) {
	srv, _, tok, _, _ := newTestServer(t, "agy", "codex")
	h := srv.handler()

	// 1. Versioned static asset gets gzip + distinct gzip ETag + immutable Cache-Control.
	req := httptest.NewRequest(http.MethodGet, "/app.js?v=17", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js?v=17 status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Fatalf("Cache-Control = %q, want immutable", got)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" || !strings.Contains(etag, "-gz") {
		t.Fatalf("expected distinct -gz ETag on gzipped /app.js?v=17, got %q", etag)
	}

	// Uncompressed representation gets a distinct ETag.
	reqRaw := httptest.NewRequest(http.MethodGet, "/app.js?v=17", nil)
	recRaw := httptest.NewRecorder()
	h.ServeHTTP(recRaw, reqRaw)
	rawETag := recRaw.Header().Get("ETag")
	if rawETag == "" || rawETag == etag {
		t.Fatalf("expected distinct uncompressed ETag, got raw=%q gz=%q", rawETag, etag)
	}
	gzSize := rec.Body.Len()
	gr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader failed: %v", err)
	}
	raw, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil {
		t.Fatalf("gunzip /app.js failed: %v", err)
	}
	if len(raw) < 100000 || gzSize >= len(raw)/2 {
		t.Fatalf("unexpected compression ratio: raw=%dB gzip=%dB", len(raw), gzSize)
	}

	// 2. Conditional GET with matching ETag returns 304 Not Modified and empty body.
	req304 := httptest.NewRequest(http.MethodGet, "/app.js?v=17", nil)
	req304.Header.Set("If-None-Match", etag)
	req304.Header.Set("Accept-Encoding", "gzip")
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", rec304.Code)
	}
	if rec304.Body.Len() != 0 {
		t.Fatalf("304 body len = %d, want 0", rec304.Body.Len())
	}
	if got := rec304.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("304 should not set Content-Encoding, got %q", got)
	}

	// 3. Unversioned /sw.js and /boot.js keep no-cache; versioned /boot.js is immutable.
	reqSW := httptest.NewRequest(http.MethodGet, "/sw.js", nil)
	recSW := httptest.NewRecorder()
	h.ServeHTTP(recSW, reqSW)
	if got := recSW.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("/sw.js Cache-Control = %q, want no-cache", got)
	}
	if recSW.Header().Get("ETag") == "" {
		t.Fatal("missing ETag on /sw.js")
	}
	reqBootVer := httptest.NewRequest(http.MethodGet, "/boot.js?v=17", nil)
	recBootVer := httptest.NewRecorder()
	h.ServeHTTP(recBootVer, reqBootVer)
	if recBootVer.Code != http.StatusOK || !strings.Contains(recBootVer.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("GET /boot.js?v=17 status=%d cache-control=%q", recBootVer.Code, recBootVer.Header().Get("Cache-Control"))
	}

	// 4. PNG icons bypass gzip and always send Content-Type: image/png (required under nosniff for iOS apple-touch-icon).
	for _, p := range []string{"/icon-180.png", "/icon-192.png", "/icon-512.png", "/icon-maskable-512.png", "/apple-touch-icon.png", "/apple-touch-icon-precomposed.png"} {
		reqPNG := httptest.NewRequest(http.MethodGet, p, nil)
		reqPNG.Header.Set("Accept-Encoding", "gzip")
		recPNG := httptest.NewRecorder()
		h.ServeHTTP(recPNG, reqPNG)
		if recPNG.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", p, recPNG.Code)
		}
		if got := recPNG.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("GET %s should bypass gzip, got Content-Encoding=%q", p, got)
		}
		if got := recPNG.Header().Get("Content-Type"); got != "image/png" {
			t.Fatalf("GET %s Content-Type = %q, want image/png", p, got)
		}
	}

	// 5. JSON API compresses cleanly and respects gzip;q=0 opt-out.
	reqAPI := httptest.NewRequest(http.MethodGet, "/api/meta", nil)
	reqAPI.Header.Set("Authorization", "Bearer "+tok)
	reqAPI.Header.Set("Accept-Encoding", "gzip")
	recAPI := httptest.NewRecorder()
	h.ServeHTTP(recAPI, reqAPI)
	if recAPI.Code != http.StatusOK || recAPI.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("/api/meta gzip failed: code=%d enc=%q", recAPI.Code, recAPI.Header().Get("Content-Encoding"))
	}
	gr2, err := gzip.NewReader(recAPI.Body)
	if err != nil {
		t.Fatalf("gunzip /api/meta failed: %v", err)
	}
	var meta map[string]any
	if err := json.NewDecoder(gr2).Decode(&meta); err != nil {
		t.Fatalf("decode gunzipped /api/meta: %v", err)
	}
	_ = gr2.Close()

	reqQ0 := httptest.NewRequest(http.MethodGet, "/api/meta", nil)
	reqQ0.Header.Set("Authorization", "Bearer "+tok)
	reqQ0.Header.Set("Accept-Encoding", "gzip;q=0")
	recQ0 := httptest.NewRecorder()
	h.ServeHTTP(recQ0, reqQ0)
	if recQ0.Header().Get("Content-Encoding") != "" {
		t.Fatalf("gzip;q=0 should disable gzip, got %q", recQ0.Header().Get("Content-Encoding"))
	}
}

func TestSessionStoreIncrementalHistoryIndex(t *testing.T) {
	dir := t.TempDir()
	root := t.TempDir()
	store, err := newSessionStore(dir, []string{root})
	if err != nil {
		t.Fatalf("newSessionStore: %v", err)
	}
	sess, err := store.create("agy", root, "", "", "Index test", "")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	for i := 0; i < 30; i++ {
		msg := Message{Role: "user", Text: "prompt"}
		if i == 10 {
			msg = Message{
				Role: "assistant",
				Text: "launching subagent 1",
				Tools: []ToolEntry{{
					Name:   "invoke_subagent",
					Status: "done",
					Input:  `{"Role":"Researcher"}`,
					Output: `{"conversationId":"child-1"}`,
				}},
			}
		}
		if err := store.appendMessage(sess.ID, msg); err != nil {
			t.Fatalf("appendMessage %d: %v", i, err)
		}
	}

	win1, err := store.readHistoryWindow(sess.ID, 10, false, 0)
	if err != nil {
		t.Fatalf("readHistoryWindow 1: %v", err)
	}
	if win1.Total != 30 || len(win1.Messages) != 10 {
		t.Fatalf("win1 total=%d len=%d, want 30/10", win1.Total, len(win1.Messages))
	}
	tools1 := store.readSubagentTools(sess.ID)
	if len(tools1) != 1 || !strings.Contains(tools1[0].Output, "child-1") {
		t.Fatalf("tools1 = %+v, want 1 child-1 tool", tools1)
	}

	// Append more messages including a second subagent tool call (tests incremental tail scan).
	if err := store.appendMessage(sess.ID, Message{
		Role: "assistant",
		Text: "launching subagent 2",
		Tools: []ToolEntry{{
			Name:   "invoke_subagent",
			Status: "done",
			Input:  `{"Role":"Verifier"}`,
			Output: `{"conversationId":"child-2"}`,
		}},
	}); err != nil {
		t.Fatalf("appendMessage 31: %v", err)
	}

	win2, err := store.readHistoryWindow(sess.ID, 5, false, 0)
	if err != nil {
		t.Fatalf("readHistoryWindow 2: %v", err)
	}
	if win2.Total != 31 || len(win2.Messages) != 5 {
		t.Fatalf("win2 total=%d len=%d, want 31/5", win2.Total, len(win2.Messages))
	}
	tools2 := store.readSubagentTools(sess.ID)
	if len(tools2) != 2 || !strings.Contains(tools2[1].Output, "child-2") {
		t.Fatalf("tools2 = %+v, want 2 tools ending with child-2", tools2)
	}

	if err := store.delete(sess.ID); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	if got := store.readSubagentTools(sess.ID); len(got) != 0 {
		t.Fatalf("deleted session still returned tools: %+v", got)
	}
}

func TestIncrementalChildTranscriptSummary(t *testing.T) {
	base := t.TempDir()
	childID := "child-inc-test-1"
	logDir := filepath.Join(base, "brain", childID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(logDir, "transcript.jsonl")

	line1 := `{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-27T09:00:00Z","content":"check files"}` + "\n"
	line2 := `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-27T09:00:02Z","model":"gemini-test","tool_calls":[{"name":"read_file","args":{"Path":"a.go"}}]}` + "\n"
	if err := os.WriteFile(path, []byte(line1+line2), 0o600); err != nil {
		t.Fatalf("write initial transcript: %v", err)
	}

	sum1, ok := readChildTranscriptSummary(base, childID)
	if !ok {
		t.Fatal("readChildTranscriptSummary initial returned false")
	}
	if sum1.StepCount != 2 || !sum1.PendingTool || len(sum1.Tools) != 1 || sum1.Tools[0].Status != "running" {
		t.Fatalf("sum1 unexpected: %+v", sum1)
	}

	// Append tool result + final planner response (tests incremental seek+parse).
	line3 := `{"step_index":2,"type":"GENERIC","created_at":"2026-12-27T09:00:04Z","content":"file contents ok"}` + "\n"
	line4 := `{"step_index":3,"type":"PLANNER_RESPONSE","created_at":"2026-12-27T09:00:06Z","content":"All checks passed."}` + "\n"
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	if _, err := f.WriteString(line3 + line4); err != nil {
		_ = f.Close()
		t.Fatalf("append transcript: %v", err)
	}
	_ = f.Close()

	sum2, ok := readChildTranscriptSummary(base, childID)
	if !ok {
		t.Fatal("readChildTranscriptSummary incremental returned false")
	}
	if sum2.StepCount != 4 || sum2.PendingTool || sum2.LatestOutput != "All checks passed." || len(sum2.Tools) != 1 || sum2.Tools[0].Status != "done" {
		t.Fatalf("sum2 unexpected: %+v", sum2)
	}
}

func TestSQLiteDBStatKeyTracksWAL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "conversation_summaries.db")
	if err := os.WriteFile(dbPath, []byte("db"), 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}
	k1, ok := sqliteDBStatKey(dbPath)
	if !ok || k1 == "" {
		t.Fatal("expected valid stat key")
	}
	walPath := dbPath + "-wal"
	if err := os.WriteFile(walPath, []byte("wal-frame-1"), 0o600); err != nil {
		t.Fatalf("write wal: %v", err)
	}
	k2, ok := sqliteDBStatKey(dbPath)
	if !ok || k2 == k1 {
		t.Fatalf("expected stat key to change on WAL write: k1=%q k2=%q", k1, k2)
	}
}

func TestGetSessionLiteModeOmitsLargeBuffers(t *testing.T) {
	srv, _, tok, _, _ := newTestServer(t, "agy", "codex")
	h := srv.handler()

	sess, err := srv.sessions.create("agy", srv.sessions.roots()[0], "", "", "Lite test", "")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	run, err := srv.runs.start(sess.ID, func() {})
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	defer srv.runs.finish(sess.ID, run)

	run.recordEvent(StreamEvent{Type: "thinking", Text: strings.Repeat("thought ", 500)})
	run.recordEvent(StreamEvent{Type: "delta", Text: strings.Repeat("answer ", 500)})

	// Full snapshot includes text & thinking.
	reqFull := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID+"?limit=1", nil)
	reqFull.Header.Set("Authorization", "Bearer "+tok)
	recFull := httptest.NewRecorder()
	h.ServeHTTP(recFull, reqFull)
	var fullResp struct {
		Active    bool               `json:"active"`
		ActiveRun *ActiveRunSnapshot `json:"active_run"`
	}
	if err := json.Unmarshal(recFull.Body.Bytes(), &fullResp); err != nil {
		t.Fatalf("decode full: %v", err)
	}
	if !fullResp.Active || fullResp.ActiveRun == nil || len(fullResp.ActiveRun.Text) < 1000 {
		t.Fatalf("full snapshot missing text: %+v", fullResp)
	}

	// Lite snapshot omits text & thinking while preserving phase/active state.
	reqLite := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID+"?limit=1&lite=1", nil)
	reqLite.Header.Set("Authorization", "Bearer "+tok)
	recLite := httptest.NewRecorder()
	h.ServeHTTP(recLite, reqLite)
	var liteResp struct {
		Active    bool               `json:"active"`
		ActiveRun *ActiveRunSnapshot `json:"active_run"`
	}
	if err := json.Unmarshal(recLite.Body.Bytes(), &liteResp); err != nil {
		t.Fatalf("decode lite: %v", err)
	}
	if !liteResp.Active || liteResp.ActiveRun == nil || liteResp.ActiveRun.Phase != "streaming" {
		t.Fatalf("lite snapshot missing status: %+v", liteResp)
	}
	if liteResp.ActiveRun.Text != "" || liteResp.ActiveRun.Thinking != "" {
		t.Fatalf("lite snapshot should omit text/thinking, got len=%d/%d", len(liteResp.ActiveRun.Text), len(liteResp.ActiveRun.Thinking))
	}
}

func TestOIDCDiscoveryCaching(t *testing.T) {
	var discoveryHits atomic.Int32
	var jwksHits atomic.Int32
	var issuer string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			discoveryHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                                issuer,
				"authorization_endpoint":                issuer + "/authorize",
				"token_endpoint":                        issuer + "/token",
				"jwks_uri":                              issuer + "/jwks",
				"response_types_supported":              []string{"code"},
				"subject_types_supported":               []string{"public"},
				"id_token_signing_alg_values_supported": []string{"EdDSA"},
			})
		case "/jwks":
			jwksHits.Add(1)
			_, _ = w.Write([]byte(`{"keys":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	issuer = ts.URL

	mgr := newOIDCManager(&OIDCConfig{
		Issuer:       issuer,
		ClientID:     "mbx-test",
		ClientSecret: "secret",
		RedirectURL:  "http://127.0.0.1:7348/auth/oidc/callback",
	}, []byte("0123456789abcdef0123456789abcdef"))

	if _, err := mgr.discover(); err != nil {
		t.Fatalf("discover 1: %v", err)
	}
	if _, err := mgr.discover(); err != nil {
		t.Fatalf("discover 2: %v", err)
	}
	if discoveryHits.Load() != 1 || jwksHits.Load() != 1 {
		t.Fatalf("expected 1 cached discovery/jwks hit, got %d/%d", discoveryHits.Load(), jwksHits.Load())
	}
	if _, err := mgr.discoverCached(true); err != nil {
		t.Fatalf("discover force refresh: %v", err)
	}
	if discoveryHits.Load() != 2 || jwksHits.Load() != 2 {
		t.Fatalf("expected 2 hits after forced refresh, got %d/%d", discoveryHits.Load(), jwksHits.Load())
	}
}

func BenchmarkReadHistoryWindowCached(b *testing.B) {
	dir := b.TempDir()
	root := b.TempDir()
	store, err := newSessionStore(dir, []string{root})
	if err != nil {
		b.Fatalf("newSessionStore: %v", err)
	}
	sess, err := store.create("agy", root, "", "", "Bench", "")
	if err != nil {
		b.Fatalf("create: %v", err)
	}
	payload := strings.Repeat("markdown paragraph with code and tables ", 20)
	for i := 0; i < 150; i++ {
		_ = store.appendMessage(sess.ID, Message{
			Role:      "assistant",
			Text:      payload,
			CreatedAt: time.Now().UTC(),
		})
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := store.readHistoryWindow(sess.ID, 40, false, 0); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReadSubagentToolsCached(b *testing.B) {
	dir := b.TempDir()
	root := b.TempDir()
	store, err := newSessionStore(dir, []string{root})
	if err != nil {
		b.Fatalf("newSessionStore: %v", err)
	}
	sess, err := store.create("agy", root, "", "", "Bench", "")
	if err != nil {
		b.Fatalf("create: %v", err)
	}
	payload := strings.Repeat("assistant message content ", 30)
	for i := 0; i < 150; i++ {
		msg := Message{Role: "assistant", Text: payload}
		if i == 75 {
			msg.Tools = []ToolEntry{{Name: "invoke_subagent", Status: "done", Output: `{"conversationId":"sub-1"}`}}
		}
		_ = store.appendMessage(sess.ID, msg)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := store.readSubagentTools(sess.ID); len(got) != 1 {
			b.Fatalf("got %d tools", len(got))
		}
	}
}

func BenchmarkGzipAppJS(b *testing.B) {
	tmp := b.TempDir()
	auth, err := newTokenAuth("benchmark-token-0123456789abcdef")
	if err != nil {
		b.Fatal(err)
	}
	sessions, err := newSessionStore(tmp, []string{tmp})
	if err != nil {
		b.Fatal(err)
	}
	uploads, err := newUploadStore(tmp)
	if err != nil {
		b.Fatal(err)
	}
	srv := &server{
		auth:     auth,
		sessions: sessions,
		uploads:  uploads,
		runs:     newRunManager(),
	}
	h := srv.handler()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/app.js?v=17", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}

func TestParseAgyModelsOutput(t *testing.T) {
	raw := "\r⠋ Fetching available models...\r⠙ Fetching available models...\rgemini-4-neon-high            Gemini Neon (High)\n" +
		"gemini-helium-high            Gemini Helium (High)\n" +
		"claude-sonnet-5-5-high\tClaude Sonnet 5.5 (High)\n" +
		"gemini-4-neon-high            Duplicate Ignored\n"
	models := parseAgyModelsOutput(raw)
	if len(models) != 3 {
		t.Fatalf("expected 3 parsed models, got %d: %+v", len(models), models)
	}
	if models[0].ID != "gemini-4-neon-high" || models[0].Label != "Gemini Neon (High)" {
		t.Fatalf("unexpected model[0]: %+v", models[0])
	}
	if models[1].ID != "gemini-helium-high" || models[1].Label != "Gemini Helium (High)" {
		t.Fatalf("unexpected model[1]: %+v", models[1])
	}
	if models[2].ID != "claude-sonnet-5-5-high" || models[2].Label != "Claude Sonnet 5.5 (High)" {
		t.Fatalf("unexpected model[2]: %+v", models[2])
	}
}

func TestActiveRunEmitPreservesTerminalEvent(t *testing.T) {
	run := newActiveRun(func() {})
	ch, unsub := run.subscribe()
	defer unsub()

	// Saturate the 128-slot subscriber buffer.
	for i := 0; i < 140; i++ {
		run.emit(StreamEvent{Type: "delta", Text: "x"})
	}
	run.emit(StreamEvent{Type: "done"})

	sawDone := false
	for len(ch) > 0 {
		ev := <-ch
		if ev.Type == "done" {
			sawDone = true
		}
	}
	if !sawDone {
		t.Fatal("expected terminal done event to be preserved when subscriber buffer was full")
	}
}

func TestParseAgyResultEmitsResponseWhenStatusEmpty(t *testing.T) {
	line := `{"event":"result","result":{"conversation_id":"conv-1","response":"Final fallback answer"}}`
	evs := parseAgyLine(line)
	sawDelta := false
	for _, ev := range evs {
		if ev.Type == "delta" && ev.Text == "Final fallback answer" {
			sawDelta = true
		}
	}
	if !sawDelta {
		t.Fatalf("expected fallback delta from result with empty status, got %+v", evs)
	}
}

func TestShutdownCancellationFlag(t *testing.T) {
	rm := newRunManager()
	run, err := rm.start("sess-shutdown", func() {})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer rm.finish("sess-shutdown", run)

	if n := rm.cancelAllForShutdown(); n != 1 {
		t.Fatalf("cancelAllForShutdown = %d, want 1", n)
	}
	if !run.wasKilled() || !run.wasShutdownKilled() {
		t.Fatalf("expected killed=true and shutdownKilled=true, got %v/%v", run.wasKilled(), run.wasShutdownKilled())
	}
}

func TestExecuteTurnPreservesAgyCancelledStatus(t *testing.T) {
	dir := t.TempDir()
	fakeAgy := filepath.Join(dir, "fake-agy")
	script := `#!/bin/sh
echo '{"event":"init","conversation_id":"conv-int-1"}'
echo '{"event":"step_update","step_update":{"step_index":0,"state":"DONE","step_type":"PLANNER_RESPONSE","text_delta":"partial"}}'
echo '{"event":"result","result":{"conversation_id":"conv-int-1","status":"INTERRUPTED"}}'
`
	if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := newActiveRun(cancel)
	var doneEvents []StreamEvent
	executeTurn(ctx, run, RunRequest{
		SessionID: "sess-int-1",
		Harness:   "agy",
		Binary:    fakeAgy,
		Cwd:       dir,
		Prompt:    "hi",
	}, func(ev StreamEvent) {
		if ev.Type == "done" {
			doneEvents = append(doneEvents, ev)
		}
	})
	if len(doneEvents) != 1 || !doneEvents[0].Cancelled {
		t.Fatalf("expected single cancelled done event, got %+v", doneEvents)
	}
}

func TestReadAgyTranscriptPrefersFullUntruncatedAndIncrementalAppend(t *testing.T) {
	base := t.TempDir()
	convID := "conv-full-untrunc-1"
	logDir := filepath.Join(base, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Compact transcript has Antigravity's <truncated N bytes> placeholder.
	compact := `{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-27T10:00:00Z","content":"Explain everything"}` + "\n" +
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-27T10:00:02Z","content":"Start\n<truncated 2650 bytes>\nEnd","truncated_fields":["content"]}` + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(compact), 0o600); err != nil {
		t.Fatalf("write compact: %v", err)
	}

	// Full transcript has complete untruncated content.
	longBody := "Start " + strings.Repeat("untruncated-detail-", 200) + " End"
	full := `{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-27T10:00:00Z","content":"Explain everything"}` + "\n" +
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-27T10:00:02Z","content":"` + longBody + `"}` + "\n"
	fullPath := filepath.Join(logDir, "transcript_full.jsonl")
	if err := os.WriteFile(fullPath, []byte(full), 0o600); err != nil {
		t.Fatalf("write full: %v", err)
	}

	win1, err := readAgyTranscriptWindowFromBase(base, convID, 40, false, 0)
	if err != nil {
		t.Fatalf("readAgyTranscriptWindowFromBase 1: %v", err)
	}
	if win1.Total != 2 || len(win1.Messages) != 2 {
		t.Fatalf("win1 total=%d len=%d, want 2/2", win1.Total, len(win1.Messages))
	}
	if strings.Contains(win1.Messages[1].Text, "<truncated") || win1.Messages[1].Text != longBody {
		t.Fatalf("expected full untruncated content, got len=%d containsTrunc=%v", len(win1.Messages[1].Text), strings.Contains(win1.Messages[1].Text, "<truncated"))
	}

	// Append another turn to transcript_full.jsonl (tests incremental tail indexing).
	f, err := os.OpenFile(fullPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open append: %v", err)
	}
	appendLines := `{"step_index":2,"type":"USER_INPUT","created_at":"2026-12-27T10:01:00Z","content":"Follow up"}` + "\n" +
		`{"step_index":3,"type":"PLANNER_RESPONSE","created_at":"2026-12-27T10:01:02Z","content":"Follow up complete"}` + "\n"
	if _, err := f.WriteString(appendLines); err != nil {
		_ = f.Close()
		t.Fatalf("append full: %v", err)
	}
	_ = f.Close()

	win2, err := readAgyTranscriptWindowFromBase(base, convID, 40, false, 0)
	if err != nil {
		t.Fatalf("readAgyTranscriptWindowFromBase 2: %v", err)
	}
	if win2.Total != 4 || len(win2.Messages) != 4 || win2.Messages[3].Text != "Follow up complete" {
		t.Fatalf("incremental append failed: total=%d len=%d last=%q", win2.Total, len(win2.Messages), win2.Messages[len(win2.Messages)-1].Text)
	}

	// Fallback to compact transcript.jsonl when transcript_full.jsonl is absent.
	convCompactOnly := "conv-compact-only-1"
	compactDir := filepath.Join(base, "brain", convCompactOnly, ".system_generated", "logs")
	if err := os.MkdirAll(compactDir, 0o700); err != nil {
		t.Fatalf("mkdir compact only: %v", err)
	}
	if err := os.WriteFile(filepath.Join(compactDir, "transcript.jsonl"), []byte(compact), 0o600); err != nil {
		t.Fatalf("write compact only: %v", err)
	}
	winFallback, err := readAgyTranscriptWindowFromBase(base, convCompactOnly, 40, false, 0)
	if err != nil || winFallback.Total != 2 {
		t.Fatalf("fallback to transcript.jsonl failed: err=%v total=%d", err, winFallback.Total)
	}
}

func TestDiscoverAgyModelsAsyncCache(t *testing.T) {
	binDir := t.TempDir()
	mockAgy := writeScript(t, binDir, "mock-agy-models", `
if [ "$1" = "models" ]; then
  sleep 0.1
  printf '\r⠋ Fetching available models...\rgemini-4-neon-high            Gemini Neon (High)\ngemini-helium-high            Gemini Helium (High)\n'
fi
`)
	srv, _, _, _, _ := newTestServer(t, mockAgy, "codex")
	models := srv.discoverAgyModels(t.Context(), mockAgy)
	if len(models) != 2 || models[0].ID != "gemini-4-neon-high" {
		t.Fatalf("expected 2 models, got %+v", models)
	}
	// Second call must hit warm cache immediately (<10ms).
	start := time.Now()
	models2 := srv.discoverAgyModels(t.Context(), mockAgy)
	if len(models2) != 2 || time.Since(start) > 50*time.Millisecond {
		t.Fatalf("cached discoverAgyModels slow or empty: len=%d dur=%v", len(models2), time.Since(start))
	}
}

func TestParseAgyCheckpointUsageIgnoredAndCanceledStatus(t *testing.T) {
	cpLine := `{"event":"step_update","step_update":{"step_index":3,"step_type":"checkpoint","state":"DONE","usage":{"input_tokens":120,"output_tokens":3,"total_tokens":123}}}`
	for _, ev := range parseAgyLine(cpLine) {
		if ev.Type == "usage" {
			t.Fatalf("checkpoint step_update should not overwrite live usage: %+v", ev)
		}
	}
	cancelLine := `{"event":"result","result":{"conversation_id":"conv-c","status":"CANCELED"}}`
	evs := parseAgyLine(cancelLine)
	sawCancelled := false
	for _, ev := range evs {
		if ev.Type == "error" {
			t.Fatalf("CANCELED result should not emit error: %+v", ev)
		}
		if ev.Type == "done" && ev.Cancelled {
			sawCancelled = true
		}
	}
	if !sawCancelled {
		t.Fatalf("expected done{Cancelled:true} for CANCELED result, got %+v", evs)
	}
}

func TestCodexOutputLastMessageFallback(t *testing.T) {
	binDir := t.TempDir()
	mockCodex := writeScript(t, binDir, "mock-codex-fallback", `
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--output-last-message" ]; then out="$2"; shift 2; else shift; fi
done
echo '{"type":"thread.started","thread_id":"codex-fb-1"}'
if [ -n "$out" ]; then
  printf 'Recovered final answer from output-last-message\n' > "$out"
fi
echo '{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}'
`)
	run := newActiveRun(func() {})
	var gotText string
	var sawDone bool
	executeTurn(t.Context(), run, RunRequest{
		SessionID: "s1",
		Harness:   "codex",
		Binary:    mockCodex,
		Cwd:       binDir,
		Prompt:    "hi",
	}, func(ev StreamEvent) {
		if ev.Type == "delta" {
			gotText += ev.Text
		}
		if ev.Type == "done" {
			sawDone = true
		}
	})
	if !sawDone || gotText != "Recovered final answer from output-last-message" {
		t.Fatalf("expected fallback text and done, got done=%v text=%q", sawDone, gotText)
	}
}

func TestActiveRunInsertsParagraphBreakAcrossToolSteps(t *testing.T) {
	run := newActiveRun(func() {})
	run.recordEvent(StreamEvent{Type: "delta", Text: "Checking logs now."})
	run.recordEvent(StreamEvent{Type: "tool", Tool: &ToolEntry{ID: "t1", Name: "run_command", Status: "running"}})
	run.recordEvent(StreamEvent{Type: "tool", Tool: &ToolEntry{ID: "t1", Name: "run_command", Status: "done"}})
	run.recordEvent(StreamEvent{Type: "delta", Text: "Logs look clean."})

	snap := run.snapshot()
	want := "Checking logs now.\n\nLogs look clean."
	if snap.Text != want {
		t.Fatalf("snap.Text = %q, want %q", snap.Text, want)
	}
}

func TestListAgySubagentsSortsActiveFirst(t *testing.T) {
	base := t.TempDir()
	// Create a finished older subagent and a newer running subagent.
	doneID := "sub-done-old"
	runID := "sub-running-new"
	doneDir := filepath.Join(base, "brain", doneID, ".system_generated", "logs")
	runDir := filepath.Join(base, "brain", runID, ".system_generated", "logs")
	if err := os.MkdirAll(doneDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	doneTr := `{"step_index":0,"type":"PLANNER_RESPONSE","created_at":"2026-12-27T10:00:00Z","content":"Old finished work"}` + "\n"
	runTr := `{"step_index":0,"type":"PLANNER_RESPONSE","created_at":"2026-12-27T10:05:00Z","tool_calls":[{"name":"read_file","args":{"Path":"a.go"}}]}` + "\n"
	if err := os.WriteFile(filepath.Join(doneDir, "transcript.jsonl"), []byte(doneTr), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "transcript.jsonl"), []byte(runTr), 0o600); err != nil {
		t.Fatal(err)
	}
	tools := []ToolEntry{
		{Name: "invoke_subagent", Status: "done", Input: `{"Role":"Old Done"}`, Output: `{"conversationId":"` + doneID + `"}`},
		{Name: "invoke_subagent", Status: "done", Input: `{"Role":"Active Running"}`, Output: `{"conversationId":"` + runID + `"}`},
	}
	subs := listAgySubagents(t.Context(), base, "", tools, time.Now().UTC(), nil)
	if len(subs) != 2 {
		t.Fatalf("expected 2 subagents, got %d", len(subs))
	}
	if subs[0].ID != runID || subs[0].Status != "running" {
		t.Fatalf("expected running subagent first, got %+v", subs)
	}
	if subs[1].ID != doneID || subs[1].Status != "done" {
		t.Fatalf("expected done subagent second, got %+v", subs)
	}
}
