package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

var tinyPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func newTestServer(t *testing.T, agyBin, codexBin string) (*server, *httptest.Server, string, string, string) {
	t.Helper()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	rootDir := filepath.Join(tmp, "workspace")
	outsideDir := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokFile := filepath.Join(tmp, "web.token")
	tok, created, err := loadOrCreateToken(tokFile, true)
	if err != nil || !created {
		t.Fatalf("loadOrCreateToken: created=%v err=%v", created, err)
	}
	auth, err := newTokenAuth(tok)
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := newSessionStore(dataDir, []string{rootDir})
	if err != nil {
		t.Fatal(err)
	}
	uploads, err := newUploadStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	srv := &server{
		auth:     auth,
		sessions: sessions,
		uploads:  uploads,
		runs:     newRunManager(),
		agyBin:   agyBin,
		codexBin: codexBin,
		grokBin:  filepath.Join(tmp, "missing-grok"),
		agyBase:  filepath.Join(tmp, "agy-base"),
		grokHome: filepath.Join(tmp, "grok-home"),
	}
	ts := httptest.NewServer(srv.handler())
	t.Cleanup(ts.Close)
	return srv, ts, tok, rootDir, outsideDir
}

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func readSSEEvents(t *testing.T, r io.Reader) []struct {
	Event string
	Data  map[string]any
} {
	t.Helper()
	var out []struct {
		Event string
		Data  map[string]any
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	var evName string
	var dataLine string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			evName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			dataLine = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		} else if line == "" && dataLine != "" {
			var m map[string]any
			if err := json.Unmarshal([]byte(dataLine), &m); err == nil {
				out = append(out, struct {
					Event string
					Data  map[string]any
				}{Event: evName, Data: m})
			}
			evName = ""
			dataLine = ""
		}
	}
	return out
}

func TestAuthAndSecurityHeaders(t *testing.T) {
	_, ts, tok, _, _ := newTestServer(t, "nonexistent-agy", "nonexistent-codex")

	// Health succeeds without auth and sets security headers.
	res, err := http.Get(ts.URL + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("health status=%d want 200", res.StatusCode)
	}
	if res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing nosniff header")
	}
	if res.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing referrer policy header")
	}
	if res.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing frame options header")
	}

	// Protected routes fail closed without token.
	for _, path := range []string{"/api/meta", "/api/sessions"} {
		r, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s without auth got %d want 401", path, r.StatusCode)
		}
	}

	// Bad login rejected.
	badRes, err := http.Post(ts.URL+"/api/auth/login", "application/json", strings.NewReader(`{"token":"wrong-token-value"}`))
	if err != nil {
		t.Fatal(err)
	}
	badRes.Body.Close()
	if badRes.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad login got %d want 401", badRes.StatusCode)
	}

	// Good login over simulated HTTPS sets HttpOnly, SameSite=Strict, Secure cookie.
	req, _ := http.NewRequest("POST", ts.URL+"/api/auth/login", strings.NewReader(`{"token":"`+tok+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Proto", "https")
	goodRes, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	goodRes.Body.Close()
	if goodRes.StatusCode != http.StatusOK {
		t.Fatalf("good login got %d want 200", goodRes.StatusCode)
	}
	cookies := goodRes.Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie")
	}
	sc := cookies[0]
	if !sc.HttpOnly || !sc.Secure || sc.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie flags wrong: HttpOnly=%v Secure=%v SameSite=%v", sc.HttpOnly, sc.Secure, sc.SameSite)
	}

	// Cookie grants access to /api/meta.
	metaReq, _ := http.NewRequest("GET", ts.URL+"/api/meta", nil)
	metaReq.AddCookie(sc)
	metaRes, err := http.DefaultClient.Do(metaReq)
	if err != nil {
		t.Fatal(err)
	}
	metaRes.Body.Close()
	if metaRes.StatusCode != http.StatusOK {
		t.Fatalf("meta with cookie got %d want 200", metaRes.StatusCode)
	}

	// Logout clears cookie.
	outReq, _ := http.NewRequest("POST", ts.URL+"/api/auth/logout", nil)
	outRes, err := http.DefaultClient.Do(outReq)
	if err != nil {
		t.Fatal(err)
	}
	outRes.Body.Close()
	if len(outRes.Cookies()) == 0 || outRes.Cookies()[0].MaxAge >= 0 {
		t.Fatal("expected expired cookie on logout")
	}
}

func TestCwdValidationAndSymlinkEscape(t *testing.T) {
	_, ts, tok, rootDir, outsideDir := newTestServer(t, "agy", "codex")

	// Symlink inside root pointing outside root must be rejected.
	linkPath := filepath.Join(rootDir, "escape")
	if err := os.Symlink(outsideDir, linkPath); err != nil {
		t.Fatal(err)
	}

	doCreate := func(cwd string) int {
		body, _ := json.Marshal(map[string]string{"harness": "agy", "cwd": cwd})
		req, _ := http.NewRequest("POST", ts.URL+"/api/sessions", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	if code := doCreate(rootDir); code != http.StatusCreated {
		t.Fatalf("valid cwd got %d want 201", code)
	}
	if code := doCreate(outsideDir); code != http.StatusBadRequest {
		t.Fatalf("outside cwd got %d want 400", code)
	}
	if code := doCreate(linkPath); code != http.StatusBadRequest {
		t.Fatalf("symlink escape got %d want 400", code)
	}
}

func TestImageUploadAndTraversal(t *testing.T) {
	_, ts, tok, _, _ := newTestServer(t, "agy", "codex")

	// Multipart PNG upload succeeds.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "shot.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(tinyPNG)
	_ = mw.Close()

	req, _ := http.NewRequest("POST", ts.URL+"/api/upload", &buf)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("upload png got %d want 200", res.StatusCode)
	}
	var up uploadResult
	if err := json.NewDecoder(res.Body).Decode(&up); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(up.ID, ".png") || up.Mime != "image/png" {
		t.Fatalf("unexpected upload result: %+v", up)
	}

	// Serve uploaded PNG behind auth with nosniff.
	getReq, _ := http.NewRequest("GET", ts.URL+up.URL, nil)
	getReq.Header.Set("Authorization", "Bearer "+tok)
	getRes, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	getBytes, _ := io.ReadAll(getRes.Body)
	getRes.Body.Close()
	if getRes.StatusCode != http.StatusOK || getRes.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("get upload status=%d nosniff=%q", getRes.StatusCode, getRes.Header.Get("X-Content-Type-Options"))
	}
	if !bytes.Equal(getBytes, tinyPNG) {
		t.Fatal("served image bytes mismatch")
	}

	// Non-image upload rejected (415).
	badReq, _ := http.NewRequest("POST", ts.URL+"/api/upload", strings.NewReader("<html><script>alert(1)</script></html>"))
	badReq.Header.Set("Authorization", "Bearer "+tok)
	badReq.Header.Set("Content-Type", "application/octet-stream")
	badRes, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badRes.Body.Close()
	if badRes.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("html upload got %d want 415", badRes.StatusCode)
	}

	// Path traversal rejected.
	travReq, _ := http.NewRequest("GET", ts.URL+"/api/uploads/..%2Fsessions.json", nil)
	travReq.Header.Set("Authorization", "Bearer "+tok)
	travRes, err := http.DefaultClient.Do(travReq)
	if err != nil {
		t.Fatal(err)
	}
	travRes.Body.Close()
	if travRes.StatusCode != http.StatusBadRequest && travRes.StatusCode != http.StatusNotFound {
		t.Fatalf("traversal got %d want 400/404", travRes.StatusCode)
	}
}

func TestMockAgyStreamResumeAndHistory(t *testing.T) {
	binDir := t.TempDir()
	argsLog := filepath.Join(binDir, "agy.args")
	mockAgy := writeScript(t, binDir, "mock-agy", `
printf '%s\n' "$@" >> "`+argsLog+`"
echo '---' >> "`+argsLog+`"
if echo "$*" | grep -q -- '--resume agy-conv-1'; then
  echo '{"event":"init","conversation_id":"agy-conv-1","init":{"permission_mode":"request-review"}}'
  echo '{"event":"step_update","step_update":{"conversation_id":"agy-conv-1","step_index":4,"state":"DONE","step_type":"agent_response","text_delta":"RESUMED_OK","usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}'
  echo '{"event":"result","result":{"conversation_id":"agy-conv-1","status":"SUCCESS","response":"RESUMED_OK","usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}'
else
  echo '{"event":"init","conversation_id":"agy-conv-1","init":{"permission_mode":"request-review"}}'
  echo '{"event":"step_update","step_update":{"conversation_id":"agy-conv-1","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"Hello "}}'
  echo '{"event":"step_update","step_update":{"conversation_id":"agy-conv-1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"world","usage":{"input_tokens":100,"output_tokens":5,"thinking_tokens":2,"total_tokens":105}}}'
  echo '{"event":"result","result":{"conversation_id":"agy-conv-1","status":"SUCCESS","response":"Hello world","usage":{"input_tokens":100,"output_tokens":5,"thinking_tokens":2,"total_tokens":105}}}'
fi
`)

	_, ts, tok, rootDir, _ := newTestServer(t, mockAgy, "codex")

	// Upload image to attach.
	upReq, _ := http.NewRequest("POST", ts.URL+"/api/upload", bytes.NewReader(tinyPNG))
	upReq.Header.Set("Authorization", "Bearer "+tok)
	upRes, err := http.DefaultClient.Do(upReq)
	if err != nil {
		t.Fatal(err)
	}
	var up uploadResult
	_ = json.NewDecoder(upRes.Body).Decode(&up)
	upRes.Body.Close()

	// Create session.
	createBody, _ := json.Marshal(map[string]string{"harness": "agy", "cwd": rootDir, "model": "test-model"})
	cReq, _ := http.NewRequest("POST", ts.URL+"/api/sessions", bytes.NewReader(createBody))
	cReq.Header.Set("Authorization", "Bearer "+tok)
	cReq.Header.Set("Content-Type", "application/json")
	cRes, err := http.DefaultClient.Do(cReq)
	if err != nil {
		t.Fatal(err)
	}
	var sess Session
	_ = json.NewDecoder(cRes.Body).Decode(&sess)
	cRes.Body.Close()

	// Turn 1 with image.
	send1Body, _ := json.Marshal(map[string]any{"text": "First prompt", "image_ids": []string{up.ID}})
	s1Req, _ := http.NewRequest("POST", ts.URL+"/api/sessions/"+sess.ID+"/send", bytes.NewReader(send1Body))
	s1Req.Header.Set("Authorization", "Bearer "+tok)
	s1Res, err := http.DefaultClient.Do(s1Req)
	if err != nil {
		t.Fatal(err)
	}
	evs1 := readSSEEvents(t, s1Res.Body)
	s1Res.Body.Close()

	var text1 string
	var gotExtID string
	for _, ev := range evs1 {
		if ev.Event == "delta" {
			text1 += ev.Data["text"].(string)
		}
		if ev.Event == "meta" {
			if id, ok := ev.Data["external_id"].(string); ok && id != "" {
				gotExtID = id
			}
		}
	}
	if text1 != "Hello world" || gotExtID != "agy-conv-1" {
		t.Fatalf("turn 1 got text=%q extID=%q", text1, gotExtID)
	}

	// Turn 2 resumes with --resume agy-conv-1.
	send2Body, _ := json.Marshal(map[string]any{"text": "Second prompt"})
	s2Req, _ := http.NewRequest("POST", ts.URL+"/api/sessions/"+sess.ID+"/send", bytes.NewReader(send2Body))
	s2Req.Header.Set("Authorization", "Bearer "+tok)
	s2Res, err := http.DefaultClient.Do(s2Req)
	if err != nil {
		t.Fatal(err)
	}
	evs2 := readSSEEvents(t, s2Res.Body)
	s2Res.Body.Close()

	var text2 string
	for _, ev := range evs2 {
		if ev.Event == "delta" {
			text2 += ev.Data["text"].(string)
		}
	}
	if text2 != "RESUMED_OK" {
		t.Fatalf("turn 2 got text=%q want RESUMED_OK", text2)
	}

	rawArgs, _ := os.ReadFile(argsLog)
	if !strings.Contains(string(rawArgs), up.ID) {
		t.Fatalf("expected image path in agy prompt args: %s", string(rawArgs))
	}
	if !strings.Contains(string(rawArgs), "--resume\nagy-conv-1") {
		t.Fatalf("expected --resume agy-conv-1 in args: %s", string(rawArgs))
	}

	// History persisted across GET.
	hReq, _ := http.NewRequest("GET", ts.URL+"/api/sessions/"+sess.ID, nil)
	hReq.Header.Set("Authorization", "Bearer "+tok)
	hRes, err := http.DefaultClient.Do(hReq)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Session  Session   `json:"session"`
		Messages []Message `json:"messages"`
	}
	_ = json.NewDecoder(hRes.Body).Decode(&payload)
	hRes.Body.Close()
	if len(payload.Messages) != 4 {
		t.Fatalf("got %d persisted messages want 4", len(payload.Messages))
	}
	if payload.Session.ExternalID != "agy-conv-1" {
		t.Fatalf("session external_id=%q want agy-conv-1", payload.Session.ExternalID)
	}
}

func TestMockCodexResumeOmitsCDFlag(t *testing.T) {
	binDir := t.TempDir()
	argsLog := filepath.Join(binDir, "codex.args")
	mockCodex := writeScript(t, binDir, "mock-codex", mockCatalog+`
printf 'CALL:' >> "`+argsLog+`"
printf ' %s' "$@" >> "`+argsLog+`"
printf '\n' >> "`+argsLog+`"
cat > /dev/null
if [ "$2" = "resume" ]; then
  echo '{"type":"thread.started","thread_id":"codex-thread-9"}'
  echo '{"type":"turn.started"}'
  echo '{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"CODEX_RESUMED"}}'
  echo '{"type":"turn.completed","usage":{"input_tokens":20,"cached_input_tokens":10,"output_tokens":4}}'
else
  echo '{"type":"thread.started","thread_id":"codex-thread-9"}'
  echo '{"type":"turn.started"}'
  echo '{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"CODEX_FIRST"}}'
  echo '{"type":"turn.completed","usage":{"input_tokens":15,"cached_input_tokens":0,"output_tokens":3}}'
fi
`)

	_, ts, tok, rootDir, _ := newTestServer(t, "agy", mockCodex)

	createBody, _ := json.Marshal(map[string]string{"harness": "codex", "cwd": rootDir})
	cReq, _ := http.NewRequest("POST", ts.URL+"/api/sessions", bytes.NewReader(createBody))
	cReq.Header.Set("Authorization", "Bearer "+tok)
	cReq.Header.Set("Content-Type", "application/json")
	cRes, _ := http.DefaultClient.Do(cReq)
	var sess Session
	_ = json.NewDecoder(cRes.Body).Decode(&sess)
	cRes.Body.Close()

	// Turn 1.
	s1Req, _ := http.NewRequest("POST", ts.URL+"/api/sessions/"+sess.ID+"/send", strings.NewReader(`{"text":"Hi"}`))
	s1Req.Header.Set("Authorization", "Bearer "+tok)
	s1Res, err := http.DefaultClient.Do(s1Req)
	if err != nil {
		t.Fatal(err)
	}
	evs1 := readSSEEvents(t, s1Res.Body)
	s1Res.Body.Close()
	if len(evs1) == 0 {
		t.Fatal("expected SSE events from mock codex turn 1")
	}

	// Turn 2 (resume).
	s2Req, _ := http.NewRequest("POST", ts.URL+"/api/sessions/"+sess.ID+"/send", strings.NewReader(`{"text":"Again"}`))
	s2Req.Header.Set("Authorization", "Bearer "+tok)
	s2Res, err := http.DefaultClient.Do(s2Req)
	if err != nil {
		t.Fatal(err)
	}
	evs2 := readSSEEvents(t, s2Res.Body)
	s2Res.Body.Close()

	var text2 string
	for _, ev := range evs2 {
		if ev.Event == "delta" {
			text2 += ev.Data["text"].(string)
		}
	}
	if text2 != "CODEX_RESUMED" {
		t.Fatalf("got %q want CODEX_RESUMED", text2)
	}

	lines := strings.Split(strings.TrimSpace(mustReadFile(t, argsLog)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 codex invocations, got %d: %v", len(lines), lines)
	}
	if !strings.Contains(lines[0], " -C ") {
		t.Fatalf("first codex exec call should include -C: %s", lines[0])
	}
	if strings.Contains(lines[1], " -C ") || strings.Contains(lines[1], " -s ") || !strings.Contains(lines[1], "codex-thread-9") {
		t.Fatalf("codex exec resume must omit -C/-s and include thread id: %s", lines[1])
	}
}

func TestCancelActiveTurn(t *testing.T) {
	binDir := t.TempDir()
	mockSlow := writeScript(t, binDir, "mock-slow", `
trap 'exit 143' TERM
echo '{"event":"init","conversation_id":"slow-1"}'
sleep 30
`)

	_, ts, tok, rootDir, _ := newTestServer(t, mockSlow, "codex")

	createBody, _ := json.Marshal(map[string]string{"harness": "agy", "cwd": rootDir})
	cReq, _ := http.NewRequest("POST", ts.URL+"/api/sessions", bytes.NewReader(createBody))
	cReq.Header.Set("Authorization", "Bearer "+tok)
	cReq.Header.Set("Content-Type", "application/json")
	cRes, _ := http.DefaultClient.Do(cReq)
	var sess Session
	_ = json.NewDecoder(cRes.Body).Decode(&sess)
	cRes.Body.Close()

	doneCh := make(chan []struct {
		Event string
		Data  map[string]any
	}, 1)
	go func() {
		req, _ := http.NewRequest("POST", ts.URL+"/api/sessions/"+sess.ID+"/send", strings.NewReader(`{"text":"wait"}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			doneCh <- nil
			return
		}
		defer res.Body.Close()
		doneCh <- readSSEEvents(t, res.Body)
	}()

	time.Sleep(250 * time.Millisecond)
	cancelReq, _ := http.NewRequest("POST", ts.URL+"/api/sessions/"+sess.ID+"/cancel", nil)
	cancelReq.Header.Set("Authorization", "Bearer "+tok)
	cancelRes, err := http.DefaultClient.Do(cancelReq)
	if err != nil {
		t.Fatal(err)
	}
	var cr map[string]bool
	_ = json.NewDecoder(cancelRes.Body).Decode(&cr)
	cancelRes.Body.Close()
	if !cr["cancelled"] {
		t.Fatal("expected cancelled=true")
	}

	select {
	case evs := <-doneCh:
		sawCancelDone := false
		for _, ev := range evs {
			if ev.Event == "done" && ev.Data["cancelled"] == true {
				sawCancelDone = true
			}
		}
		if !sawCancelDone {
			t.Fatalf("expected cancelled done event, got: %+v", evs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not terminate active turn in time")
	}
}

func TestDiscoverWorkspacesAndMetaGroups(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	docsDir := filepath.Join(tmp, "docs")
	reposDir := filepath.Join(docsDir, "repos")
	dupA := filepath.Join(tmp, "alpha", "projects")
	dupB := filepath.Join(tmp, "beta", "projects")

	for _, d := range []string{
		filepath.Join(reposDir, "api"),
		filepath.Join(reposDir, "api-wt-fix"),
		filepath.Join(reposDir, ".hidden"),
		filepath.Join(reposDir, "old.bak"),
		filepath.Join(reposDir, "api.bak-20260101"),
		filepath.Join(docsDir, "notes"),
		filepath.Join(dupA, "one"),
		filepath.Join(dupB, "two"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	tokFile := filepath.Join(tmp, "web.token")
	tok, _, err := loadOrCreateToken(tokFile, true)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := newTokenAuth(tok)
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := newSessionStore(dataDir, []string{docsDir, reposDir, dupA, dupB})
	if err != nil {
		t.Fatal(err)
	}
	uploads, err := newUploadStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	srv := &server{
		auth:     auth,
		sessions: sessions,
		uploads:  uploads,
		runs:     newRunManager(),
		agyBin:   "nonexistent-agy",
		codexBin: "nonexistent-codex",
	}
	ts := httptest.NewServer(srv.handler())
	t.Cleanup(ts.Close)

	req, _ := http.NewRequest("GET", ts.URL+"/api/meta", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("meta status=%d want 200", res.StatusCode)
	}

	var payload struct {
		Dirs            []string         `json:"dirs"`
		WorkspaceGroups []WorkspaceGroup `json:"workspace_groups"`
	}
	if err := json.NewDecoder(res.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}

	// Verify dirs are unique and skip hidden/bak clutter.
	seenDirs := make(map[string]int)
	for _, d := range payload.Dirs {
		seenDirs[d]++
		if seenDirs[d] > 1 {
			t.Fatalf("duplicate dir in meta.dirs: %s", d)
		}
		base := filepath.Base(d)
		if strings.HasPrefix(base, ".") || strings.Contains(base, ".bak") {
			t.Fatalf("clutter dir leaked into meta.dirs: %s", d)
		}
	}

	// Ensure overlapping child root is present once in groups and owned by its specific group.
	canon := func(p string) string {
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			return p
		}
		return r
	}
	groupByLabel := make(map[string]WorkspaceGroup)
	pathCount := make(map[string]int)
	for _, g := range payload.WorkspaceGroups {
		if _, exists := groupByLabel[g.Label]; exists {
			t.Fatalf("duplicate group label: %s", g.Label)
		}
		groupByLabel[g.Label] = g
		for _, it := range g.Items {
			pathCount[it.Path]++
		}
	}
	if pathCount[canon(reposDir)] != 1 {
		t.Fatalf("overlapping root count=%d want 1", pathCount[canon(reposDir)])
	}
	if pathCount[canon(filepath.Join(reposDir, "api"))] != 1 {
		t.Fatalf("api dir count=%d want 1", pathCount[canon(filepath.Join(reposDir, "api"))])
	}
	if pathCount[canon(filepath.Join(reposDir, "api-wt-fix"))] != 1 {
		t.Fatalf("worktree dir should remain selectable")
	}
	if len(payload.Dirs) != len(pathCount) {
		t.Fatalf("dirs len=%d != grouped item count=%d", len(payload.Dirs), len(pathCount))
	}
	if _, ok := groupByLabel["alpha/projects"]; !ok {
		t.Fatalf("expected disambiguated group alpha/projects, got %v", groupByLabel)
	}
	if _, ok := groupByLabel["beta/projects"]; !ok {
		t.Fatalf("expected disambiguated group beta/projects, got %v", groupByLabel)
	}
	reposGroup, ok := groupByLabel["repos"]
	if !ok {
		t.Fatalf("expected repos group, got %v", groupByLabel)
	}
	// Root item should sit after child repos and carry IsRoot=true.
	last := reposGroup.Items[len(reposGroup.Items)-1]
	if last.Path != canon(reposDir) || !last.IsRoot {
		t.Fatalf("expected root item last with is_root=true, got %+v", last)
	}
}

func TestListAgySummariesAndTitleFallbacks(t *testing.T) {
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not installed")
	}

	base := t.TempDir()
	dbPath := filepath.Join(base, "conversation_summaries.db")
	schemaSQL := `
CREATE TABLE conversation_summaries (
	conversation_id TEXT PRIMARY KEY,
	title TEXT NOT NULL DEFAULT '',
	preview TEXT NOT NULL DEFAULT '',
	last_modified_time TEXT NOT NULL,
	workspace_uris TEXT NOT NULL DEFAULT '',
	parent_conversation_id TEXT NOT NULL DEFAULT '',
	spawner_conversation_id TEXT NOT NULL DEFAULT '',
	nesting_depth INTEGER NOT NULL DEFAULT 0,
	non_top_level NUMERIC NOT NULL DEFAULT 0,
	killed NUMERIC NOT NULL DEFAULT 0
);
INSERT INTO conversation_summaries VALUES
	('conv-title', 'Clean real title', 'Ignored preview', '2026-12-25 12:00:00+00:00', '["file:///home/user/projects/alpha"]', '', '', 0, 0, 0),
	('conv-multi', 'Line one' || char(10) || 'Line two', '', '2026-12-25 11:00:00+00:00', '["file:///home/user/My%20Repo/"]', '', '', 0, 0, 0),
	('conv-preview', '', 'This is a very long first line preview text that definitely exceeds sixty-four characters total' || char(10) || 'Second line ignored', '2026-12-25 10:00:00+00:00', '"file:///home/user/solo"', '', '', 0, 0, 0),
	('conv-transcript', '', '', '2026-12-25 09:00:00+00:00', '["file:///home/user/projects/beta"]', '', '', 0, 0, 0),
	('conv-empty', '', '', '2026-12-25 08:00:00+00:00', '[]', '', '', 0, 0, 0),
	('conv-sub-nested', '', '', '2026-12-25 13:00:00+00:00', '["file:///home/user/projects/alpha"]', 'conv-title', '', 1, 0, 0),
	('conv-sub-spawner', '', '', '2026-12-25 13:01:00+00:00', '["file:///home/user/projects/alpha"]', '', 'conv-title', 0, 0, 0),
	('conv-nontop', 'Hidden non-top', '', '2026-12-25 13:02:00+00:00', '["file:///home/user/projects/alpha"]', '', '', 0, 1, 0),
	('conv-killed', 'Hidden killed', '', '2026-12-25 13:03:00+00:00', '["file:///home/user/projects/alpha"]', '', '', 0, 0, 1);
`
	if out, err := exec.Command(sqliteBin, dbPath, schemaSQL).CombinedOutput(); err != nil {
		t.Fatalf("seed sqlite db: %v: %s", err, out)
	}

	transcriptDir := filepath.Join(base, "brain", "conv-transcript", ".system_generated", "logs")
	if err := os.MkdirAll(transcriptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	transcriptLines := strings.Join([]string{
		`{"type":"SYSTEM_MESSAGE","content":"ignored system text"}`,
		`{"type":"USER_INPUT","content":"<USER_REQUEST>\nFix sidebar grouping logic\nExtra details on line two\n</USER_REQUEST>"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(transcriptDir, "transcript.jsonl"), []byte(transcriptLines), 0o600); err != nil {
		t.Fatal(err)
	}

	got := listAgySummariesFromBase(context.Background(), base, 25)
	if len(got) != 5 {
		t.Fatalf("got %d sessions want 5: %+v", len(got), got)
	}

	byExt := make(map[string]Session, len(got))
	for _, s := range got {
		byExt[s.ExternalID] = s
	}

	if s := byExt["conv-title"]; s.Title != "Clean real title" || s.Cwd != "/home/user/projects/alpha" {
		t.Fatalf("conv-title mismatch: %+v", s)
	}
	if s := byExt["conv-multi"]; s.Title != "Line one Line two" || s.Cwd != "/home/user/My Repo" {
		t.Fatalf("conv-multi mismatch: %+v", s)
	}
	if s := byExt["conv-preview"]; utf8.RuneCountInString(s.Title) != 64 || !strings.HasSuffix(s.Title, "…") || strings.Contains(s.Title, "Second line") || s.Cwd != "/home/user/solo" {
		t.Fatalf("conv-preview mismatch (len=%d): %+v", utf8.RuneCountInString(s.Title), s)
	}
	if s := byExt["conv-transcript"]; s.Title != "Fix sidebar grouping logic" || s.Cwd != "/home/user/projects/beta" {
		t.Fatalf("conv-transcript mismatch: %+v", s)
	}
	if s := byExt["conv-empty"]; s.Title != "Untitled session" || s.Cwd != "" {
		t.Fatalf("conv-empty mismatch: %+v", s)
	}
	for _, hidden := range []string{"conv-sub-nested", "conv-sub-spawner", "conv-nontop", "conv-killed"} {
		if _, ok := byExt[hidden]; ok {
			t.Fatalf("expected %s to be excluded from summaries", hidden)
		}
	}
}

func TestParseFirstWorkspaceURIAndFirstLineTitle(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{`["file:///home/user/proj"]`, "/home/user/proj"},
		{`["file:///home/user/My%20App/"]`, "/home/user/My App"},
		{`"file:///home/user/single/"`, "/home/user/single"},
		{`file:///home/user/plain`, "/home/user/plain"},
		{`/home/user/abs/`, "/home/user/abs"},
		{`[]`, ""},
		{``, ""},
		{`file:///`, "/"},
	}
	for _, tc := range cases {
		if got := parseFirstWorkspaceURI(tc.raw); got != tc.want {
			t.Errorf("parseFirstWorkspaceURI(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	if got := firstLineTitle("\n  \n  First   line\ttext\nSecond line", 64); got != "First line text" {
		t.Errorf("firstLineTitle multiline = %q", got)
	}
	long := strings.Repeat("a", 80)
	if got := firstLineTitle(long, 64); utf8.RuneCountInString(got) != 64 || !strings.HasSuffix(got, "…") {
		t.Errorf("firstLineTitle truncate = %q (len=%d)", got, utf8.RuneCountInString(got))
	}
	if got := firstLineTitle("   \n\t  ", 64); got != "" {
		t.Errorf("firstLineTitle blank = %q want empty", got)
	}
}

func TestManagedSessionDerivesFirstLineTitle(t *testing.T) {
	binDir := t.TempDir()
	mockAgy := writeScript(t, binDir, "mock-agy", `
echo '{"event":"init","conversation_id":"agy-title-1"}'
echo '{"event":"result","result":{"conversation_id":"agy-title-1","status":"SUCCESS","response":"ok"}}'
`)
	_, ts, tok, rootDir, _ := newTestServer(t, mockAgy, "codex")

	createBody, _ := json.Marshal(map[string]string{"harness": "agy", "cwd": rootDir})
	cReq, _ := http.NewRequest("POST", ts.URL+"/api/sessions", bytes.NewReader(createBody))
	cReq.Header.Set("Authorization", "Bearer "+tok)
	cReq.Header.Set("Content-Type", "application/json")
	cRes, err := http.DefaultClient.Do(cReq)
	if err != nil {
		t.Fatal(err)
	}
	var sess Session
	_ = json.NewDecoder(cRes.Body).Decode(&sess)
	cRes.Body.Close()

	longFirstLine := "Investigate sidebar title truncation across desktop and mobile clients cleanly"
	sendBody, _ := json.Marshal(map[string]string{"text": longFirstLine + "\nMore context here"})
	sReq, _ := http.NewRequest("POST", ts.URL+"/api/sessions/"+sess.ID+"/send", bytes.NewReader(sendBody))
	sReq.Header.Set("Authorization", "Bearer "+tok)
	sRes, err := http.DefaultClient.Do(sReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = readSSEEvents(t, sRes.Body)
	sRes.Body.Close()

	gReq, _ := http.NewRequest("GET", ts.URL+"/api/sessions/"+sess.ID, nil)
	gReq.Header.Set("Authorization", "Bearer "+tok)
	gRes, err := http.DefaultClient.Do(gReq)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Session Session `json:"session"`
	}
	_ = json.NewDecoder(gRes.Body).Decode(&payload)
	gRes.Body.Close()

	if utf8.RuneCountInString(payload.Session.Title) != 64 || !strings.HasSuffix(payload.Session.Title, "…") {
		t.Fatalf("unexpected derived title (len=%d): %q", utf8.RuneCountInString(payload.Session.Title), payload.Session.Title)
	}
	if strings.Contains(payload.Session.Title, "More context") {
		t.Fatalf("expected only first line in derived title, got %q", payload.Session.Title)
	}
}

func TestIsAgySessionLockedAndPresenceAPI(t *testing.T) {
	base := t.TempDir()
	presenceDir := filepath.Join(base, "presence")
	if err := os.MkdirAll(presenceDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Negative cases: missing file and invalid traversal id.
	if isAgySessionLockedInBase(base, "missing-conv") {
		t.Fatal("missing lock file must not report locked")
	}
	if isAgySessionLockedInBase(base, "../escape") {
		t.Fatal("invalid external id must not report locked")
	}

	// Stale unlocked lock file must return false.
	stalePath := filepath.Join(presenceDir, "stale-conv.lock")
	if err := os.WriteFile(stalePath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if isAgySessionLockedInBase(base, "stale-conv") {
		t.Fatal("stale unlocked lock file must return false")
	}

	// Actively flock-locked file must return true.
	livePath := filepath.Join(presenceDir, "live-conv.lock")
	liveFile, err := os.OpenFile(livePath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(liveFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		liveFile.Close()
		t.Fatalf("acquire test flock: %v", err)
	}
	defer func() {
		_ = syscall.Flock(int(liveFile.Fd()), syscall.LOCK_UN)
		_ = liveFile.Close()
	}()

	if !isAgySessionLockedInBase(base, "live-conv") {
		t.Fatal("actively flock-locked file must return true")
	}

	// Verify API list + get endpoints populate open_in_terminal accurately.
	srv, ts, tok, rootDir, _ := newTestServer(t, "nonexistent-agy", "nonexistent-codex")
	srv.agyBase = base

	liveSess, err := srv.sessions.create("agy", rootDir, "", "", "Live terminal chat", "live-conv")
	if err != nil {
		t.Fatal(err)
	}
	staleSess, err := srv.sessions.create("agy", rootDir, "", "", "Stale terminal chat", "stale-conv")
	if err != nil {
		t.Fatal(err)
	}

	listReq, _ := http.NewRequest("GET", ts.URL+"/api/sessions", nil)
	listReq.Header.Set("Authorization", "Bearer "+tok)
	listRes, err := http.DefaultClient.Do(listReq)
	if err != nil {
		t.Fatal(err)
	}
	var listPayload struct {
		Sessions []Session `json:"sessions"`
	}
	if err := json.NewDecoder(listRes.Body).Decode(&listPayload); err != nil {
		t.Fatal(err)
	}
	listRes.Body.Close()

	byID := make(map[string]Session, len(listPayload.Sessions))
	for _, s := range listPayload.Sessions {
		byID[s.ID] = s
	}
	if !byID[liveSess.ID].OpenInTerminal {
		t.Fatalf("expected live session open_in_terminal=true in list, got %+v", byID[liveSess.ID])
	}
	if byID[staleSess.ID].OpenInTerminal {
		t.Fatalf("expected stale session open_in_terminal=false in list, got %+v", byID[staleSess.ID])
	}

	getSession := func(id string) Session {
		req, _ := http.NewRequest("GET", ts.URL+"/api/sessions/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var p struct {
			Session Session `json:"session"`
		}
		if err := json.NewDecoder(res.Body).Decode(&p); err != nil {
			t.Fatal(err)
		}
		return p.Session
	}

	if got := getSession(liveSess.ID); !got.OpenInTerminal {
		t.Fatalf("expected live session open_in_terminal=true on GET, got %+v", got)
	}
	if got := getSession(staleSess.ID); got.OpenInTerminal {
		t.Fatalf("expected stale session open_in_terminal=false on GET, got %+v", got)
	}

	// Unlock and confirm presence clears immediately.
	_ = syscall.Flock(int(liveFile.Fd()), syscall.LOCK_UN)
	if got := getSession(liveSess.ID); got.OpenInTerminal {
		t.Fatalf("expected unlocked session open_in_terminal=false, got %+v", got)
	}
}

func TestStaticAssetsIncludeMobileVoiceAndRecovery(t *testing.T) {
	checks := map[string][]string{
		"static/sw.js": {
			"mbx-web-shell-__MBX_SHELL__",
			"skipWaiting",
			"caches.delete",
			"self.registration.unregister",
		},
		"static/boot.js": {
			"window.__mbxWeb",
			"/app.js?v=__MBX_SHELL__",
			"mbx-boot-recovery",
			"__mbxBootDisarm",
			"__mbxBootError",
			"cleanupLegacySW",
		},
		"static/style.css": {
			"--app-top",
			"--app-height",
			".app-shell.viewport-sized",
			"overscroll-behavior: none;",
			"keyboard-open",
			".app-shell.keyboard-open .chat-header",
			".app-shell.keyboard-open .terminal-notice",
			"max(6px, calc(env(safe-area-inset-bottom) - 22px))",
			".status-dot",
			".status-cancel-btn",
			".mic-icon-stop",
			".folder-more-btn",
			".recent-done-section",
			".activity-collapse-btn",
			".activity-toggle-pill",
			".msg-empty-done",
			".disclosure-hint",
			".call-bar",
			".terminal-notice",
			".terminal-pill",
			".codex-controls",
			".load-earlier-btn",
			".messages-stage",
		},
		"static/index.html": {
			"id=\"btn-mic\"",
			"id=\"btn-call\"",
			"id=\"call-bar\"",
			"id=\"terminal-notice\"",
			"id=\"btn-new-same-folder\"",
			"id=\"context-notice\"",
			"id=\"btn-context-new\"",
			"id=\"btn-dismiss-context-notice\"",
			"id=\"chat-terminal-badge\"",
			"id=\"codex-controls\"",
			"id=\"new-cwd-field\"",
			"value=\"done\">Recently done<",
			"id=\"new-effort-field\"",
			"id=\"effort-options\"",
			"id=\"sidebar-device-select\"",
			"id=\"header-device-select\"",
			"id=\"btn-update-app\"",
			"id=\"btn-reload-app\"",
			"id=\"app-version-tag\"",
			"id=\"btn-auth-sso\"",
			"placeholder=\"Message...\"",
			"id=\"mbx-app-script\"",
			"id=\"mbx-boot\"",
			"__MBX_BOOT_SCRIPT__",
		},
		"static/app.js": {
			"visualViewport",
			"offsetTop",
			"--app-top",
			"keyboard-open",
			"recoverActiveTurn",
			"visibilitychange",
			"pageshow",
			"active_run",
			"formatLiveRunLabel",
			"extractToolTargetHint",
			"renderLiveTick",
			"no final text reply",
			"open_in_terminal",
			"speakableText",
			"splitSpeechChunks",
			"wakeLock",
			"renderCodexControls",
			"renderEffortControls",
			"codex-model-group",
			"codex-effort-group",
			"loadEarlierMessages",
			"btn-load-earlier",
			"formatFetchError",
			"renderDeviceControls",
			"handleDeviceSwitch",
			"/api/auth/info",
			"computeContextTokens",
			"buildContextNotice",
			"handleMessagesWrapResize",
			"ResizeObserver",
			"verifyServerReachableForReload",
			"cleanupLegacySW",
			"idleViewportHeight",
		},
	}

	for path, needles := range checks {
		raw, err := staticFS.ReadFile(path)
		if err != nil {
			t.Fatalf("read embedded %s: %v", path, err)
		}
		content := string(raw)
		for _, needle := range needles {
			if !strings.Contains(content, needle) {
				t.Errorf("%s missing expected marker %q", path, needle)
			}
		}
	}

	// Ensure sw.js does not intercept fetch requests (avoids iOS PWA SW suspension freezes).
	swRaw, err := staticFS.ReadFile("static/sw.js")
	if err != nil {
		t.Fatalf("read embedded sw.js: %v", err)
	}
	if strings.Contains(string(swRaw), `addEventListener("fetch"`) || strings.Contains(string(swRaw), `addEventListener('fetch'`) {
		t.Errorf("static/sw.js must remain cleanup-only without a fetch listener")
	}

	// Ensure device switching in the header is never hidden on small viewports.
	cssRaw, err := staticFS.ReadFile("static/style.css")
	if err != nil {
		t.Fatalf("read embedded style.css: %v", err)
	}
	if strings.Contains(string(cssRaw), "#header-device-select {\n    display: none") {
		t.Errorf("static/style.css must not hide #header-device-select on small viewports")
	}
	if strings.Contains(string(cssRaw), ".latest-pill {\n  position: sticky;") {
		t.Errorf("static/style.css .latest-pill must be position: absolute outside scroll flow to prevent scroll oscillation")
	}

	// Ensure embedded shell and build versions use MAJOR.MINOR.PATCH.<7hex> and app.js carries the placeholder.
	shellVer := embeddedShellVersion()
	if !regexp.MustCompile(`^mbx-web-shell-\d+\.\d+\.\d+\.[0-9a-f]{7}$`).MatchString(shellVer) {
		t.Fatalf("embeddedShellVersion() = %q, want mbx-web-shell-MAJOR.MINOR.PATCH.7HEX", shellVer)
	}
	buildVer := embeddedBuildVersion()
	if !regexp.MustCompile(`^\d+\.\d+\.\d+\.[0-9a-f]{7}\*?$`).MatchString(buildVer) {
		t.Fatalf("embeddedBuildVersion() = %q, want MAJOR.MINOR.PATCH.7HEX", buildVer)
	}
	appRaw, err := staticFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatalf("read embedded app.js: %v", err)
	}
	if !strings.Contains(string(appRaw), `const CLIENT_SHELL_VERSION = "mbx-web-shell-__MBX_SHELL__";`) {
		t.Errorf("static/app.js missing CLIENT_SHELL_VERSION placeholder")
	}
}

func TestHealthAndAPIIncludeShellVersionHeader(t *testing.T) {
	_, ts, _, _, _ := newTestServer(t, "", "")

	resp, err := http.Get(ts.URL + "/api/health")
	if err != nil {
		t.Fatalf("GET /api/health: %v", err)
	}
	defer resp.Body.Close()

	want := embeddedShellVersion()
	if got := resp.Header.Get("X-MBX-Shell"); got != want {
		t.Fatalf("X-MBX-Shell header = %q, want %q", got, want)
	}
	var payload struct {
		OK      bool   `json:"ok"`
		Shell   string `json:"shell"`
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode health JSON: %v", err)
	}
	if !payload.OK || payload.Shell != want || payload.Version != embeddedBuildVersion() {
		t.Fatalf("health payload = %+v, want ok=true shell=%q version=%q", payload, want, embeddedBuildVersion())
	}

	// Served static assets must have __MBX_SHELL__ resolved to the exact embedded shell tag,
	// and "/" must embed boot.js inline with a matching CSP sha256 hash (no unsafe-inline).
	shellTag := embeddedShellTag()
	bootInline, bootCSP := embeddedBootScript()
	if bootInline == "" || !strings.HasPrefix(bootCSP, "'sha256-") {
		t.Fatalf("embeddedBootScript() invalid: len=%d csp=%q", len(bootInline), bootCSP)
	}
	for _, path := range []string{"/", "/sw.js", "/app.js", "/boot.js"} {
		r, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()
		text := string(body)
		if strings.Contains(text, shellTokenPlaceholder) {
			t.Fatalf("GET %s still contains unresolved %s", path, shellTokenPlaceholder)
		}
		if !strings.Contains(text, shellTag) {
			t.Fatalf("GET %s missing resolved shell tag %q", path, shellTag)
		}
		if path == "/" {
			if strings.Contains(text, bootScriptPlaceholder) {
				t.Fatalf("GET / still contains unresolved %s", bootScriptPlaceholder)
			}
			if !strings.Contains(text, "<script id=\"mbx-boot\">"+bootInline+"</script>") {
				t.Fatalf("GET / missing exact inline boot watchdog script")
			}
			csp := r.Header.Get("Content-Security-Policy")
			if !strings.Contains(csp, "script-src 'self' "+bootCSP) {
				t.Fatalf("GET / CSP = %q, want script-src 'self' %s", csp, bootCSP)
			}
			if strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
				t.Fatalf("GET / CSP must not allow script unsafe-inline: %q", csp)
			}
		}
	}
}

func TestCodexModelEffortValidationAndCLIArgs(t *testing.T) {
	binDir := t.TempDir()
	argsLog := filepath.Join(binDir, "codex.args")
	mockCodex := writeScript(t, binDir, "mock-codex", mockCatalog+`
printf 'CALL:' >> "`+argsLog+`"
printf ' %s' "$@" >> "`+argsLog+`"
printf '\n' >> "`+argsLog+`"
cat > /dev/null
echo '{"type":"thread.started","thread_id":"codex-thread-42"}'
echo '{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"OK"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":2}}'
`)

	_, ts, tok, rootDir, _ := newTestServer(t, "nonexistent-agy", mockCodex)

	// /api/meta exposes allowed Codex models and reasoning efforts.
	mReq, _ := http.NewRequest("GET", ts.URL+"/api/meta", nil)
	mReq.Header.Set("Authorization", "Bearer "+tok)
	mRes, err := http.DefaultClient.Do(mReq)
	if err != nil {
		t.Fatal(err)
	}
	var metaPayload struct {
		Harnesses []harnessInfo `json:"harnesses"`
	}
	if err := json.NewDecoder(mRes.Body).Decode(&metaPayload); err != nil {
		t.Fatal(err)
	}
	mRes.Body.Close()

	var codexMeta *harnessInfo
	for i := range metaPayload.Harnesses {
		if metaPayload.Harnesses[i].ID == "codex" {
			codexMeta = &metaPayload.Harnesses[i]
		}
	}
	if codexMeta == nil || len(codexMeta.Models) != 4 || codexMeta.Models[0].ID != "gpt-6-luna" || codexMeta.Models[1].ID != "gpt-6.1-terra" {
		t.Fatalf("unexpected codex models in /api/meta: %+v", codexMeta)
	}
	if len(codexMeta.Efforts) != 2 || codexMeta.Efforts[0].ID != "medium" || codexMeta.Efforts[1].ID != "high" {
		t.Fatalf("unexpected codex efforts in /api/meta: %+v", codexMeta)
	}

	postJSON := func(path string, payload map[string]any) *http.Response {
		t.Helper()
		b, _ := json.Marshal(payload)
		req, _ := http.NewRequest("POST", ts.URL+path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// Reject invalid model/effort combinations on create.
	badCreates := []map[string]any{
		{"harness": "codex", "cwd": rootDir, "model": "gpt-4o"},
		{"harness": "codex", "cwd": rootDir, "model": "--dangerously-bypass-approvals-and-sandbox"},
		{"harness": "codex", "cwd": rootDir, "model": "gpt-6-luna", "effort": "low"},
		{"harness": "codex", "cwd": rootDir, "model": "gpt-6-luna", "effort": "high;id"},
		{"harness": "agy", "cwd": rootDir, "model": "--bad-flag"},
		{"harness": "agy", "cwd": rootDir, "effort": "high"},
	}
	for _, tc := range badCreates {
		res := postJSON("/api/sessions", tc)
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("create %+v got status %d want 400", tc, res.StatusCode)
		}
	}

	// Default Codex session gets gpt-6-luna + medium.
	cRes := postJSON("/api/sessions", map[string]any{"harness": "codex", "cwd": rootDir})
	if cRes.StatusCode != http.StatusCreated {
		t.Fatalf("default codex create got %d want 201", cRes.StatusCode)
	}
	var sess Session
	_ = json.NewDecoder(cRes.Body).Decode(&sess)
	cRes.Body.Close()
	if sess.Model != "gpt-6-luna" || sess.Effort != "medium" {
		t.Fatalf("default codex session got model=%q effort=%q want gpt-6-luna/medium", sess.Model, sess.Effort)
	}

	// Turn 1 uses default gpt-6-luna + medium.
	s1Res := postJSON("/api/sessions/"+sess.ID+"/send", map[string]any{"text": "First turn"})
	if s1Res.StatusCode != http.StatusOK {
		t.Fatalf("turn 1 got %d want 200", s1Res.StatusCode)
	}
	_ = readSSEEvents(t, s1Res.Body)
	s1Res.Body.Close()

	// Invalid model/effort override on /send fails closed with 400.
	badSend1 := postJSON("/api/sessions/"+sess.ID+"/send", map[string]any{"text": "bad", "model": "o3"})
	badSend1.Body.Close()
	if badSend1.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad send model got %d want 400", badSend1.StatusCode)
	}
	badSend2 := postJSON("/api/sessions/"+sess.ID+"/send", map[string]any{"text": "bad", "effort": "xhigh"})
	badSend2.Body.Close()
	if badSend2.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad send effort got %d want 400", badSend2.StatusCode)
	}

	// Turn 2 switches to gpt-6.1-terra + high and resumes thread with updated flags.
	s2Res := postJSON("/api/sessions/"+sess.ID+"/send", map[string]any{
		"text":   "Second turn",
		"model":  "gpt-6.1-terra",
		"effort": "high",
	})
	if s2Res.StatusCode != http.StatusOK {
		t.Fatalf("turn 2 got %d want 200", s2Res.StatusCode)
	}
	_ = readSSEEvents(t, s2Res.Body)
	s2Res.Body.Close()

	lines := strings.Split(strings.TrimSpace(mustReadFile(t, argsLog)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 codex calls, got %d: %v", len(lines), lines)
	}
	if !strings.Contains(lines[0], " --model gpt-6-luna -c model_reasoning_effort=medium ") {
		t.Fatalf("turn 1 codex args missing default model/effort: %s", lines[0])
	}
	if !strings.Contains(lines[1], "exec resume --json --skip-git-repo-check ") ||
		!strings.Contains(lines[1], " --output-last-message ") ||
		!strings.Contains(lines[1], " --model gpt-6.1-terra -c model_reasoning_effort=high ") ||
		!strings.HasSuffix(lines[1], " codex-thread-42 -") {
		t.Fatalf("turn 2 codex resume args mismatch: %s", lines[1])
	}

	// Verify updated model/effort persisted on GET.
	gReq, _ := http.NewRequest("GET", ts.URL+"/api/sessions/"+sess.ID, nil)
	gReq.Header.Set("Authorization", "Bearer "+tok)
	gRes, err := http.DefaultClient.Do(gReq)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Session Session `json:"session"`
	}
	_ = json.NewDecoder(gRes.Body).Decode(&got)
	gRes.Body.Close()
	if got.Session.Model != "gpt-6.1-terra" || got.Session.Effort != "high" {
		t.Fatalf("persisted codex session got model=%q effort=%q want gpt-6.1-terra/high", got.Session.Model, got.Session.Effort)
	}

	// Defense in depth: buildCodexArgs drops arbitrary flags even if called directly.
	unsafeArgs := buildCodexArgs(RunRequest{
		Cwd:    rootDir,
		Model:  "--evil-flag",
		Effort: "high --other",
	})
	joined := strings.Join(unsafeArgs, " ")
	if strings.Contains(joined, "--evil-flag") || strings.Contains(joined, "model_reasoning_effort") {
		t.Fatalf("buildCodexArgs failed to reject unsafe inputs: %v", unsafeArgs)
	}
}

func TestImportedAgyTitleResolutionServiceAndAnnotations(t *testing.T) {
	base := t.TempDir()
	annDir := filepath.Join(base, "annotations")
	if err := os.MkdirAll(annDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Local annotation files (including escaped quotes and missing title).
	if err := os.WriteFile(filepath.Join(annDir, "conv-ann.pbtxt"), []byte(`title:"Fix \"quoted\" sidebar titles"  last_user_view_time:{seconds:1798198455}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(annDir, "conv-svc.pbtxt"), []byte(`title:"Old annotation title"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(annDir, "conv-generic.pbtxt"), []byte(`title:"Conversation 123456"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(annDir, "conv-empty.pbtxt"), []byte(`plan_execute:true`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Transcript fallback for conv-empty.
	tDir := filepath.Join(base, "brain", "conv-empty", ".system_generated", "logs")
	if err := os.MkdirAll(tDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tDir, "transcript.jsonl"), []byte(`{"type":"USER_INPUT","content":"<USER_REQUEST>Check fallback transcript title</USER_REQUEST>"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Mock local ConversationService HTTP+JSON server.
	const wantCSRF = "test-csrf-token"
	ls := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/product.v1.ConversationService/ListConversations" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-antigravity-csrf-token") != wantCSRF || r.Header.Get("Connect-Protocol-Version") != "1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"conversations":[
			{"id":"conv-svc","annotations":{"title":"Live Service Real Title"},"state":{"summary":"ignored summary","updateTime":"2026-12-25T20:00:00Z"}},
			{"id":"conv-generic","annotations":{"title":"Conversation 999999"},"state":{"summary":"Real summary from ConversationService\nsecond line","updateTime":"2026-12-25T19:00:00Z"}}
		]}`))
	}))
	defer ls.Close()

	lsAddr := strings.TrimPrefix(ls.URL, "http://")
	svcTitles := fetchAgyServiceTitles(context.Background(), lsAddr, wantCSRF)
	if len(svcTitles) != 2 {
		t.Fatalf("expected 2 service titles, got %+v", svcTitles)
	}

	// 1. Live ConversationService annotations.title wins.
	if got := resolveAgyTitleWithService(base, "conv-svc", "Conversation 111", "preview", svcTitles); got != "Live Service Real Title" {
		t.Fatalf("conv-svc title = %q want Live Service Real Title", got)
	}
	// 2. Local annotations/*.pbtxt resolves cleanly when not in service response.
	if got := resolveAgyTitleWithService(base, "conv-ann", "Conversation 222", "preview", svcTitles); got != `Fix "quoted" sidebar titles` {
		t.Fatalf("conv-ann title = %q want Fix \"quoted\" sidebar titles", got)
	}
	// 3. Generic "Conversation 999999" / "Conversation 123456" falls through to service summary.
	if got := resolveAgyTitleWithService(base, "conv-generic", "Conversation 777", "", svcTitles); got != "Real summary from ConversationService" {
		t.Fatalf("conv-generic title = %q want Real summary from ConversationService", got)
	}
	// 4. Empty annotation/DB falls back to transcript first prompt.
	if got := resolveAgyTitleWithService(base, "conv-empty", "", "", svcTitles); got != "Check fallback transcript title" {
		t.Fatalf("conv-empty title = %q want Check fallback transcript title", got)
	}
	// 5. Completely unknown ID falls back to Untitled session.
	if got := resolveAgyTitleWithService(base, "conv-missing", "Conversation 42", "", svcTitles); got != untitledSessionTitle {
		t.Fatalf("conv-missing title = %q want %q", got, untitledSessionTitle)
	}
	// 6. Non-local addresses are refused.
	if isLocalServiceAddr("example.com:8080") || isLocalServiceAddr("192.168.1.10:8080") {
		t.Fatal("non-local service address must be rejected")
	}
	if !isLocalServiceAddr("127.0.0.1:40529") || !isLocalServiceAddr("localhost:40529") {
		t.Fatal("local service address must be accepted")
	}

	// 7. End-to-end /api/sessions works cleanly without sqlite3 DB (pure-Go fallback)
	//    and enriches a managed agy session whose title was generic.
	srv, ts, tok, rootDir, _ := newTestServer(t, "nonexistent-agy", "nonexistent-codex")
	srv.agyBase = base
	srv.agyLSAddr = lsAddr
	srv.agyCSRFToken = wantCSRF

	managed, err := srv.sessions.create("agy", rootDir, "", "", "Conversation 12345", "conv-ann")
	if err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest("GET", ts.URL+"/api/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var listPayload struct {
		Sessions []Session `json:"sessions"`
	}
	if err := json.NewDecoder(res.Body).Decode(&listPayload); err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	byID := make(map[string]Session, len(listPayload.Sessions))
	for _, s := range listPayload.Sessions {
		byID[s.ID] = s
	}
	if got := byID[managed.ID].Title; got != `Fix "quoted" sidebar titles` {
		t.Fatalf("managed agy generic title not enriched: got %q", got)
	}
	if got := byID["agy-conv-svc"].Title; got != "Live Service Real Title" {
		t.Fatalf("imported agy-conv-svc title = %q want Live Service Real Title", got)
	}
	if got := byID["agy-conv-generic"].Title; got != "Real summary from ConversationService" {
		t.Fatalf("imported agy-conv-generic title = %q want Real summary from ConversationService", got)
	}

	// 8. When ConversationService is unreachable, annotations fallback still works cleanly.
	srv.agyLSAddr = "127.0.0.1:1"
	srv.svcTitleMu.Lock()
	srv.agySvcTitles = nil
	srv.agySvcTitlesAt = time.Time{}
	srv.svcTitleMu.Unlock()

	req2, _ := http.NewRequest("GET", ts.URL+"/api/sessions", nil)
	req2.Header.Set("Authorization", "Bearer "+tok)
	res2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	var listPayload2 struct {
		Sessions []Session `json:"sessions"`
	}
	if err := json.NewDecoder(res2.Body).Decode(&listPayload2); err != nil {
		t.Fatal(err)
	}
	res2.Body.Close()

	byID2 := make(map[string]Session, len(listPayload2.Sessions))
	for _, s := range listPayload2.Sessions {
		byID2[s.ID] = s
	}
	if got := byID2["agy-conv-svc"].Title; got != "Old annotation title" {
		t.Fatalf("fallback annotation title = %q want Old annotation title", got)
	}
}

func TestTranscriptWindowPaginationAndSpanIndex(t *testing.T) {
	// Verify depth-1 JSON type extraction ignores nested keys and string contents.
	if got := extractTopLevelJSONString([]byte(`{"nested":{"type":"USER_INPUT"},"content":"\"type\":\"PLANNER_RESPONSE\"","type":"GENERIC"}`), "type"); got != "GENERIC" {
		t.Fatalf("extractTopLevelJSONString = %q want GENERIC", got)
	}
	if got := extractTopLevelJSONString([]byte(`{"step_index":0,"source":"USER","type":"USER_INPUT","content":"hi"}`), "type"); got != "USER_INPUT" {
		t.Fatalf("extractTopLevelJSONString = %q want USER_INPUT", got)
	}

	base := t.TempDir()
	const convID = "conv-window-1"
	tDir := filepath.Join(base, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(tDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tPath := filepath.Join(tDir, "transcript.jsonl")

	// Build 60 real messages (30 user + 29 assistant + 1 error) interleaved with
	// SYSTEM_MESSAGE, CHECKPOINT, empty PLANNER_RESPONSE, and GENERIC tool outputs
	// containing tricky embedded JSON strings.
	var lines []string
	step := 0
	for i := 0; i < 30; i++ {
		lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"SYSTEM_MESSAGE","content":"huge ignored system prompt"}`)
		step++
		lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"USER_INPUT","created_at":"2026-12-25T10:00:00Z","content":"<USER_REQUEST>\nPrompt #`+itoa(i)+`\n</USER_REQUEST>"}`)
		step++
		if i == 10 {
			// Empty planner response must be ignored cleanly.
			lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"PLANNER_RESPONSE","content":"","thinking":""}`)
			step++
			lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"ERROR_MESSAGE","error":"Transient failure"}`)
			step++
			continue
		}
		lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:05Z","content":"Reply #`+itoa(i)+`","thinking":"thought `+itoa(i)+`","input_tokens":10,"output_tokens":5,"tool_calls":[{"name":"read_file","args":{"Path":"a.go"}},{"name":"run_command","args":{"CommandLine":"echo ok"}}]}`)
		step++
		lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"GENERIC","content":"file contains \"type\":\"USER_INPUT\" and PLANNER_RESPONSE marker for `+itoa(i)+`"}`)
		step++
		lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"GENERIC","content":"second tool output `+itoa(i)+`"}`)
		step++
		if i%10 == 0 {
			lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"CHECKPOINT","content":"cp"}`)
			step++
		}
	}
	if err := os.WriteFile(tPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	full, err := readAgyTranscriptFromBase(base, convID)
	if err != nil {
		t.Fatalf("readAgyTranscriptFromBase: %v", err)
	}
	if len(full) != 60 {
		t.Fatalf("full len=%d want 60", len(full))
	}

	// Walk backwards in pages of 15 and confirm exact reconstruction.
	var reconstructed []Message
	hasBefore := false
	before := 0
	for {
		win, err := readAgyTranscriptWindowFromBase(base, convID, 15, hasBefore, before)
		if err != nil {
			t.Fatalf("readAgyTranscriptWindowFromBase: %v", err)
		}
		if win.Total != 60 {
			t.Fatalf("win.Total=%d want 60", win.Total)
		}
		reconstructed = append(win.Messages, reconstructed...)
		if !win.HasMore {
			if win.NextBefore != 0 {
				t.Fatalf("expected next_before=0 when has_more=false, got %d", win.NextBefore)
			}
			break
		}
		hasBefore = true
		before = win.NextBefore
	}
	if len(reconstructed) != len(full) {
		t.Fatalf("reconstructed len=%d want %d", len(reconstructed), len(full))
	}
	for i := range full {
		if reconstructed[i].ID != full[i].ID || reconstructed[i].Role != full[i].Role || reconstructed[i].Text != full[i].Text || len(reconstructed[i].Tools) != len(full[i].Tools) {
			t.Fatalf("msg[%d] mismatch:\n got=%+v\nwant=%+v", i, reconstructed[i], full[i])
		}
		for j := range full[i].Tools {
			if reconstructed[i].Tools[j].Output != full[i].Tools[j].Output {
				t.Fatalf("msg[%d].tool[%d].Output mismatch: got=%q want=%q", i, j, reconstructed[i].Tools[j].Output, full[i].Tools[j].Output)
			}
		}
	}

	// Verify HTTP endpoint defaults to 40 tail messages, paginates, and rejects bad params.
	srv, ts, tok, rootDir, _ := newTestServer(t, "nonexistent-agy", "nonexistent-codex")
	srv.agyBase = base

	getJSON := func(path string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}

	code, body := getJSON("/api/sessions/agy-" + convID)
	if code != http.StatusOK {
		t.Fatalf("default get status=%d want 200", code)
	}
	msgs := body["messages"].([]any)
	if len(msgs) != 40 || int(body["total_messages"].(float64)) != 60 || body["has_more"] != true || int(body["next_before"].(float64)) != 20 {
		t.Fatalf("unexpected default window: len=%d total=%v has_more=%v next_before=%v", len(msgs), body["total_messages"], body["has_more"], body["next_before"])
	}

	code2, body2 := getJSON("/api/sessions/agy-" + convID + "?limit=25&before=20")
	if code2 != http.StatusOK {
		t.Fatalf("paginated get status=%d want 200", code2)
	}
	msgs2 := body2["messages"].([]any)
	if len(msgs2) != 20 || body2["has_more"] != false || int(body2["next_before"].(float64)) != 0 {
		t.Fatalf("unexpected second page: len=%d has_more=%v next_before=%v", len(msgs2), body2["has_more"], body2["next_before"])
	}

	// Refused invalid query params return 400.
	for _, bad := range []string{"?limit=-1", "?limit=abc", "?before=-5", "?before=nope"} {
		badCode, _ := getJSON("/api/sessions/agy-" + convID + bad)
		if badCode != http.StatusBadRequest {
			t.Fatalf("%s got status %d want 400", bad, badCode)
		}
	}

	// Managed agy session with 1 local message must still surface the larger transcript.jsonl.
	managedAgy, err := srv.sessions.create("agy", rootDir, "", "", "Resumed agy chat", convID)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.sessions.appendMessage(managedAgy.ID, Message{Role: "user", Text: "single local msg"}); err != nil {
		t.Fatal(err)
	}
	mCode, mBody := getJSON("/api/sessions/" + managedAgy.ID + "?limit=10")
	if mCode != http.StatusOK {
		t.Fatalf("managed agy get status=%d want 200", mCode)
	}
	if int(mBody["total_messages"].(float64)) != 60 || len(mBody["messages"].([]any)) != 10 || mBody["has_more"] != true {
		t.Fatalf("managed agy should prefer larger transcript: total=%v len=%d", mBody["total_messages"], len(mBody["messages"].([]any)))
	}

	// Verify cache invalidates when transcript.jsonl grows on disk.
	extra := `{"step_index":999,"type":"USER_INPUT","content":"<USER_REQUEST>Brand new turn</USER_REQUEST>"}` + "\n"
	f, err := os.OpenFile(tPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(extra)
	_ = f.Close()
	cCode, cBody := getJSON("/api/sessions/agy-" + convID + "?limit=5")
	if cCode != http.StatusOK || int(cBody["total_messages"].(float64)) != 61 {
		t.Fatalf("expected cache refresh to total=61, got code=%d total=%v", cCode, cBody["total_messages"])
	}

	// Managed codex session history windowing works identically.
	codexSess, err := srv.sessions.create("codex", rootDir, "", "", "Long codex chat", "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 12; i++ {
		if err := srv.sessions.appendMessage(codexSess.ID, Message{Role: "user", Text: "Codex msg " + itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	cxCode, cxBody := getJSON("/api/sessions/" + codexSess.ID + "?limit=5")
	if cxCode != http.StatusOK || int(cxBody["total_messages"].(float64)) != 12 || len(cxBody["messages"].([]any)) != 5 || cxBody["has_more"] != true || int(cxBody["next_before"].(float64)) != 7 {
		t.Fatalf("codex history window mismatch: code=%d body=%+v", cxCode, cxBody)
	}
}

func TestProcLocksAgyDBDetection(t *testing.T) {
	base := t.TempDir()
	convDir := filepath.Join(base, "conversations")
	if err := os.MkdirAll(convDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockedDB := filepath.Join(convDir, "live-db-1.db")
	closedDB := filepath.Join(convDir, "closed-db-2.db")
	if err := os.WriteFile(lockedDB, []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(closedDB, []byte("sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(lockedDB)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		t.Skip("syscall.Stat_t unavailable on this platform")
	}
	key := devInodeKey(uint64(st.Dev), uint64(st.Ino))

	rawLocks := []byte(
		"1: POSIX  ADVISORY  READ 424242 " + key + " 1073741826 1073742335\n" +
			"2: POSIX  ADVISORY  WRITE 999999 08:02:12345 0 EOF\n",
	)

	// Held by external PID 424242 -> detected as locked.
	locks := parseProcLocks(rawLocks, map[int]bool{os.Getpid(): true})
	if !isAgySessionLockedInBaseWithLocks(base, "live-db-1", locks) {
		t.Fatalf("expected live-db-1 locked via /proc/locks key %s", key)
	}
	if isAgySessionLockedInBaseWithLocks(base, "closed-db-2", locks) {
		t.Fatal("closed-db-2 must not report locked")
	}
	if isAgySessionLockedInBaseWithLocks(base, "../escape", locks) {
		t.Fatal("invalid traversal id must not report locked")
	}

	// Held only by an ignored PID (e.g. mbx-web's own runner child) -> NOT locked in terminal.
	ignoredLocks, ignoredOnly := parseProcLocksWithHolders(rawLocks, map[int]bool{os.Getpid(): true, 424242: true})
	if isAgySessionLockedDetailed(base, "live-db-1", ignoredLocks, ignoredOnly) {
		t.Fatal("lock held only by ignored PID must not report open in terminal")
	}

	// Verify presence/<id>.lock flock held only by an ignored runner PID does NOT
	// trigger open_in_terminal even if the file is actively flocked.
	presenceDir := filepath.Join(base, "presence")
	if err := os.MkdirAll(presenceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(presenceDir, "runner-owned.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("acquire test flock: %v", err)
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
	if linfo, err := os.Stat(lockPath); err == nil {
		if lst, ok := linfo.Sys().(*syscall.Stat_t); ok && lst != nil {
			lkey := devInodeKey(uint64(lst.Dev), uint64(lst.Ino))
			runnerLocks := []byte("44: FLOCK  ADVISORY  WRITE 424242 " + lkey + " 0 EOF\n")
			act, ign := parseProcLocksWithHolders(runnerLocks, map[int]bool{os.Getpid(): true, 424242: true})
			if isAgySessionLockedDetailed(base, "runner-owned", act, ign) {
				t.Fatal("presence lock held exclusively by ignored runner PID must not report open_in_terminal")
			}
		}
	}

	// Verify locked subagent propagates open_in_terminal to its parent conversation.
	if sqliteBin, err := exec.LookPath("sqlite3"); err == nil {
		dbPath := filepath.Join(base, "conversation_summaries.db")
		sql := `CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, parent_conversation_id TEXT, spawner_conversation_id TEXT);
INSERT INTO conversation_summaries VALUES ('live-db-1', 'parent-conv-9', 'parent-conv-9');`
		if out, err := exec.Command(sqliteBin, dbPath, sql).CombinedOutput(); err != nil {
			t.Fatalf("seed summaries db: %v: %s", err, out)
		}
		parents := lockedAgyParentIDs(context.Background(), base, locks)
		if !parents["parent-conv-9"] {
			t.Fatalf("expected parent-conv-9 in locked parent IDs, got %+v", parents)
		}
	}
}

func TestCodexResumeModelSwitchNoticeIgnored(t *testing.T) {
	noticeItem := `{"type":"item.completed","item":{"id":"e1","type":"error","message":"This session was recorded with model ` + "`gpt-6-luna`" + ` but is resuming with ` + "`gpt-6.1-terra`" + `. Consider switching back to ` + "`gpt-6-luna`" + ` as it may affect Codex performance."}}`
	if evs := parseCodexLine(noticeItem); len(evs) != 0 {
		t.Fatalf("expected non-fatal codex model-switch notice to be ignored, got %+v", evs)
	}

	noticeTop := `{"type":"error","message":"This session was recorded with model ` + "`gpt-6-luna`" + ` but is resuming with ` + "`gpt-6.1-terra`" + `."}`
	if evs := parseCodexLine(noticeTop); len(evs) != 0 {
		t.Fatalf("expected top-level non-fatal codex notice to be ignored, got %+v", evs)
	}

	realErr := `{"type":"item.completed","item":{"id":"e2","type":"error","message":"authentication failed"}}`
	evs := parseCodexLine(realErr)
	if len(evs) != 1 || evs[0].Type != "error" || evs[0].Error != "authentication failed" {
		t.Fatalf("expected real codex error to surface, got %+v", evs)
	}
}

func TestDeleteSessionRemovesHistoryFile(t *testing.T) {
	srv, ts, tok, rootDir, _ := newTestServer(t, "nonexistent-agy", "nonexistent-codex")
	sess, err := srv.sessions.create("codex", rootDir, "", "", "Temp chat", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.sessions.appendMessage(sess.ID, Message{Role: "user", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	histPath, err := srv.sessions.historyPath(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(histPath); err != nil {
		t.Fatalf("expected history file to exist before delete: %v", err)
	}

	req, _ := http.NewRequest("DELETE", ts.URL+"/api/sessions/"+sess.ID, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("DELETE got status %d want 200", res.StatusCode)
	}
	if _, err := os.Stat(histPath); !os.IsNotExist(err) {
		t.Fatalf("expected history file %s to be deleted, stat err=%v", histPath, err)
	}
}

func TestActiveRunSnapshotDuringTurn(t *testing.T) {
	binDir := t.TempDir()
	mockAgy := writeScript(t, binDir, "mock-agy-active", `
echo '{"event":"init","conversation_id":"agy-live-1"}'
echo '{"event":"step_update","step_update":{"conversation_id":"agy-live-1","step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"read_file","tool_info":{"name":"read_file","parameters":{"Path":"/etc/hostname"}}}}'
sleep 0.7
echo '{"event":"step_update","step_update":{"conversation_id":"agy-live-1","step_index":2,"state":"DONE","step_type":"tool","tool_name":"read_file","tool_info":{"name":"read_file","parameters":{"Path":"/etc/hostname"},"output":"1 lines, 10 bytes"}}}'
echo '{"event":"step_update","step_update":{"conversation_id":"agy-live-1","step_index":3,"state":"DONE","step_type":"agent_response","text_delta":"Host checked."}}'
echo '{"event":"result","result":{"conversation_id":"agy-live-1","status":"SUCCESS","response":"Host checked."}}'
`)

	_, ts, tok, rootDir, _ := newTestServer(t, mockAgy, "nonexistent-codex")

	createBody, _ := json.Marshal(map[string]string{"harness": "agy", "cwd": rootDir})
	cReq, _ := http.NewRequest("POST", ts.URL+"/api/sessions", bytes.NewReader(createBody))
	cReq.Header.Set("Authorization", "Bearer "+tok)
	cReq.Header.Set("Content-Type", "application/json")
	cRes, err := http.DefaultClient.Do(cReq)
	if err != nil {
		t.Fatal(err)
	}
	var sess Session
	_ = json.NewDecoder(cRes.Body).Decode(&sess)
	cRes.Body.Close()

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		sReq, _ := http.NewRequest("POST", ts.URL+"/api/sessions/"+sess.ID+"/send", strings.NewReader(`{"text":"check hostname"}`))
		sReq.Header.Set("Authorization", "Bearer "+tok)
		sRes, err := http.DefaultClient.Do(sReq)
		if err != nil {
			return
		}
		_, _ = io.ReadAll(sRes.Body)
		sRes.Body.Close()
	}()

	var gotSnap *ActiveRunSnapshot
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		gReq, _ := http.NewRequest("GET", ts.URL+"/api/sessions/"+sess.ID, nil)
		gReq.Header.Set("Authorization", "Bearer "+tok)
		gRes, err := http.DefaultClient.Do(gReq)
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Active    bool               `json:"active"`
			ActiveRun *ActiveRunSnapshot `json:"active_run"`
		}
		_ = json.NewDecoder(gRes.Body).Decode(&payload)
		gRes.Body.Close()
		if payload.Active && payload.ActiveRun != nil && payload.ActiveRun.Phase == "tool" {
			gotSnap = payload.ActiveRun
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if gotSnap == nil {
		t.Fatal("expected GET /api/sessions/{id} to include active_run snapshot with phase=tool mid-turn")
	}
	if gotSnap.CurrentTool != "read_file · hostname" {
		t.Fatalf("active_run.current_tool = %q want %q", gotSnap.CurrentTool, "read_file · hostname")
	}
	if len(gotSnap.Tools) != 1 || gotSnap.Tools[0].Name != "read_file" || !strings.Contains(gotSnap.Tools[0].Input, "/etc/hostname") {
		t.Fatalf("unexpected active_run.tools: %+v", gotSnap.Tools)
	}

	<-doneCh

	// Once finished, active is false and active_run is omitted.
	gReq, _ := http.NewRequest("GET", ts.URL+"/api/sessions/"+sess.ID, nil)
	gReq.Header.Set("Authorization", "Bearer "+tok)
	gRes, err := http.DefaultClient.Do(gReq)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	_ = json.NewDecoder(gRes.Body).Decode(&raw)
	gRes.Body.Close()
	if raw["active"] != false {
		t.Fatalf("expected active=false after turn, got %v", raw["active"])
	}
	if _, exists := raw["active_run"]; exists {
		t.Fatalf("expected active_run omitted after turn, got %v", raw["active_run"])
	}
}

func TestParseAgyToolInfoAndNonFatalToolError(t *testing.T) {
	// Verify quoted protobuf-style tool arg values unquote cleanly.
	if got := extractToolTargetHint(`{"Path":"\"/home/user/repo/web/static/sw.js\""}`); got != "sw.js" {
		t.Fatalf("extractToolTargetHint quoted Path = %q want sw.js", got)
	}
	if got := extractToolTargetHint(`{"toolSummary":"\"Git status check\""}`); got != "Git status check" {
		t.Fatalf("extractToolTargetHint quoted toolSummary = %q want Git status check", got)
	}

	// 1. Live agy tool_info format parses parameters + output.
	okLine := `{"event":"step_update","step_update":{"conversation_id":"c1","step_index":3,"state":"DONE","step_type":"tool","tool_name":"read_file","tool_info":{"name":"read_file","parameters":{"Path":"/etc/hostname"},"output":"1 lines, 10 bytes"}}}`
	evs := parseAgyLine(okLine)
	var sawTool *ToolEntry
	for _, ev := range evs {
		if ev.Type == "error" {
			t.Fatalf("unexpected error event: %+v", ev)
		}
		if ev.Type == "tool" {
			sawTool = ev.Tool
		}
	}
	if sawTool == nil || sawTool.Name != "read_file" || sawTool.Status != "done" || !strings.Contains(sawTool.Input, "/etc/hostname") || sawTool.Output != "1 lines, 10 bytes" {
		t.Fatalf("unexpected parsed tool_info: %+v", sawTool)
	}

	// 2. Tool step error attaches to ToolEntry and does NOT emit fatal turn-level error.
	toolErrLine := `{"event":"step_update","step_update":{"conversation_id":"c1","step_index":4,"state":"ERROR","step_type":"tool","tool_name":"run_command","error":"permission denied for git add","tool_info":{"name":"run_command","parameters":{"CommandLine":"git add ."}}}}`
	errEvs := parseAgyLine(toolErrLine)
	if len(errEvs) == 0 {
		t.Fatal("expected events from tool error step")
	}
	var errTool *ToolEntry
	for _, ev := range errEvs {
		if ev.Type == "error" {
			t.Fatalf("tool step error must not emit fatal turn-level error event: %+v", ev)
		}
		if ev.Type == "tool" {
			errTool = ev.Tool
		}
	}
	if errTool == nil || errTool.Status != "error" || !strings.Contains(errTool.Output, "permission denied for git add") {
		t.Fatalf("expected error attached to ToolEntry, got %+v", errTool)
	}

	// 3. ToolInfo.Error also stays on ToolEntry without emitting fatal error.
	nestedErrLine := `{"event":"step_update","step_update":{"conversation_id":"c1","step_index":5,"state":"DONE","step_type":"tool","tool_name":"edit_file","tool_info":{"name":"edit_file","error":"target not found"}}}`
	nestedEvs := parseAgyLine(nestedErrLine)
	for _, ev := range nestedEvs {
		if ev.Type == "error" {
			t.Fatalf("nested tool_info error must not emit fatal error: %+v", ev)
		}
		if ev.Type == "tool" && (ev.Tool.Status != "error" || !strings.Contains(ev.Tool.Output, "target not found")) {
			t.Fatalf("expected nested tool_info error on ToolEntry, got %+v", ev.Tool)
		}
	}

	// 4. Non-tool step error still emits turn-level error.
	fatalStepLine := `{"event":"step_update","step_update":{"conversation_id":"c1","step_index":6,"state":"ERROR","step_type":"agent_response","error":"rate limit exceeded"}}`
	fatalEvs := parseAgyLine(fatalStepLine)
	sawFatal := false
	for _, ev := range fatalEvs {
		if ev.Type == "error" && ev.Error == "rate limit exceeded" {
			sawFatal = true
		}
	}
	if !sawFatal {
		t.Fatalf("expected non-tool step error to emit turn-level error, got %+v", fatalEvs)
	}

	// 5. End-to-end stream continues past a tool step error and delivers final reply.
	binDir := t.TempDir()
	mockAgy := writeScript(t, binDir, "mock-agy-tool-err", `
echo '{"event":"init","conversation_id":"agy-toolerr-1"}'
echo '{"event":"step_update","step_update":{"conversation_id":"agy-toolerr-1","step_index":1,"state":"ERROR","step_type":"tool","tool_name":"run_command","error":"permission denied"}}'
echo '{"event":"step_update","step_update":{"conversation_id":"agy-toolerr-1","step_index":2,"state":"DONE","step_type":"agent_response","text_delta":"Recovered cleanly"}}'
echo '{"event":"result","result":{"conversation_id":"agy-toolerr-1","status":"SUCCESS","response":"Recovered cleanly"}}'
`)
	_, ts, tok, rootDir, _ := newTestServer(t, mockAgy, "nonexistent-codex")
	cBody, _ := json.Marshal(map[string]string{"harness": "agy", "cwd": rootDir})
	cReq, _ := http.NewRequest("POST", ts.URL+"/api/sessions", bytes.NewReader(cBody))
	cReq.Header.Set("Authorization", "Bearer "+tok)
	cReq.Header.Set("Content-Type", "application/json")
	cRes, _ := http.DefaultClient.Do(cReq)
	var sess Session
	_ = json.NewDecoder(cRes.Body).Decode(&sess)
	cRes.Body.Close()

	sReq, _ := http.NewRequest("POST", ts.URL+"/api/sessions/"+sess.ID+"/send", strings.NewReader(`{"text":"try"}`))
	sReq.Header.Set("Authorization", "Bearer "+tok)
	sRes, err := http.DefaultClient.Do(sReq)
	if err != nil {
		t.Fatal(err)
	}
	streamEvs := readSSEEvents(t, sRes.Body)
	sRes.Body.Close()
	var gotText string
	var sawDone bool
	for _, ev := range streamEvs {
		if ev.Event == "error" {
			t.Fatalf("unexpected fatal SSE error event after non-fatal tool error: %+v", ev)
		}
		if ev.Event == "delta" {
			gotText += ev.Data["text"].(string)
		}
		if ev.Event == "done" {
			sawDone = true
		}
	}
	if !sawDone || gotText != "Recovered cleanly" {
		t.Fatalf("expected turn to complete cleanly after tool error, sawDone=%v text=%q", sawDone, gotText)
	}
}

func TestAgySkipPermissionsFlag(t *testing.T) {
	defaultArgs := strings.Join(buildAgyArgs(RunRequest{Prompt: "hello"}), " ")
	if strings.Contains(defaultArgs, "--dangerously-skip-permissions") {
		t.Fatalf("default buildAgyArgs must omit --dangerously-skip-permissions: %s", defaultArgs)
	}

	optInArgs := strings.Join(buildAgyArgs(RunRequest{Prompt: "hello", AgySkipPermissions: true}), " ")
	if !strings.Contains(optInArgs, "--dangerously-skip-permissions") {
		t.Fatalf("opt-in buildAgyArgs must include --dangerously-skip-permissions: %s", optInArgs)
	}

	// Verify server wires agySkipPermissions into spawned agy CLI.
	binDir := t.TempDir()
	argsLog := filepath.Join(binDir, "agy-skip.args")
	mockAgy := writeScript(t, binDir, "mock-agy-skip", `
printf '%s\n' "$@" > "`+argsLog+`"
echo '{"event":"init","conversation_id":"agy-skip-1"}'
echo '{"event":"result","result":{"conversation_id":"agy-skip-1","status":"SUCCESS","response":"ok"}}'
`)
	srv, ts, tok, rootDir, _ := newTestServer(t, mockAgy, "nonexistent-codex")
	srv.agySkipPermissions = true

	cBody, _ := json.Marshal(map[string]string{"harness": "agy", "cwd": rootDir})
	cReq, _ := http.NewRequest("POST", ts.URL+"/api/sessions", bytes.NewReader(cBody))
	cReq.Header.Set("Authorization", "Bearer "+tok)
	cReq.Header.Set("Content-Type", "application/json")
	cRes, _ := http.DefaultClient.Do(cReq)
	var sess Session
	_ = json.NewDecoder(cRes.Body).Decode(&sess)
	cRes.Body.Close()

	sReq, _ := http.NewRequest("POST", ts.URL+"/api/sessions/"+sess.ID+"/send", strings.NewReader(`{"text":"go"}`))
	sReq.Header.Set("Authorization", "Bearer "+tok)
	sRes, err := http.DefaultClient.Do(sReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = readSSEEvents(t, sRes.Body)
	sRes.Body.Close()

	gotArgs := mustReadFile(t, argsLog)
	if !strings.Contains(gotArgs, "--dangerously-skip-permissions") {
		t.Fatalf("expected --dangerously-skip-permissions in spawned agy args: %s", gotArgs)
	}
}

func TestPWAManifestAndIcons(t *testing.T) {
	_, ts, _, _, _ := newTestServer(t, "nonexistent-agy", "nonexistent-codex")

	res, err := http.Get(ts.URL + "/manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("manifest status=%d want 200", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, "application/manifest+json") {
		t.Fatalf("manifest content-type=%q want application/manifest+json", ct)
	}
	var manifest struct {
		Name  string `json:"name"`
		Icons []struct {
			Src     string `json:"src"`
			Sizes   string `json:"sizes"`
			Type    string `json:"type"`
			Purpose string `json:"purpose"`
		} `json:"icons"`
	}
	if err := json.NewDecoder(res.Body).Decode(&manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}

	wantPNG := map[string]int{
		"/icon-192.png":          192,
		"/icon-512.png":          512,
		"/icon-maskable-512.png": 512,
	}
	seenPNG := map[string]bool{}
	for _, ic := range manifest.Icons {
		if ic.Type == "image/png" {
			seenPNG[ic.Src] = true
		}
	}
	for src := range wantPNG {
		if !seenPNG[src] {
			t.Fatalf("manifest missing PNG icon %s", src)
		}
	}

	// Verify every manifest PNG plus the 180x180 apple-touch-icon decodes at exact dimensions.
	checkPNG := map[string]int{
		"/icon-180.png":          180,
		"/icon-192.png":          192,
		"/icon-512.png":          512,
		"/icon-maskable-512.png": 512,
	}
	for src, dim := range checkPNG {
		ir, err := http.Get(ts.URL + src)
		if err != nil {
			t.Fatalf("GET %s: %v", src, err)
		}
		body, err := io.ReadAll(ir.Body)
		ir.Body.Close()
		if err != nil {
			t.Fatalf("read %s: %v", src, err)
		}
		if ir.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d want 200", src, ir.StatusCode)
		}
		if ct := ir.Header.Get("Content-Type"); !strings.Contains(ct, "image/png") {
			t.Fatalf("GET %s content-type=%q want image/png", src, ct)
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("decode PNG %s: %v", src, err)
		}
		if cfg.Width != dim || cfg.Height != dim {
			t.Fatalf("%s dimensions=%dx%d want %dx%d", src, cfg.Width, cfg.Height, dim, dim)
		}
	}

	// Verify index.html references the PNG apple-touch-icon.
	idxRes, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	idxBody, _ := io.ReadAll(idxRes.Body)
	idxRes.Body.Close()
	if !strings.Contains(string(idxBody), `href="/icon-180.png"`) {
		t.Fatalf("index.html missing PNG apple-touch-icon link")
	}
}

func mustReadFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestModelNormalizationAndPatchPersistence(t *testing.T) {
	// parseAgyModelsOutput handles real output, spinner prefixes, duplicates, flags, and empty input.
	if got := parseAgyModelsOutput(""); len(got) != 0 {
		t.Fatalf("empty input expected 0 models, got %+v", got)
	}
	raw := "\r⠋ Fetching available models...\r⠙ Fetching available models...\rgemini-4-neon-high            Gemini Neon (High)\n" +
		"gemini-4-neon-xhigh           Gemini Neon (XHigh)\n" +
		"gemini-helium-high\tGemini Helium (High)\n" +
		"gemini-helium-high            Duplicate Ignored\n" +
		"custom-model-only\n" +
		"--bad-flag                    Should Skip\n" +
		"gemini-pro-orchestrator-neon  Orchestrator (Neon)\n"
	parsed := parseAgyModelsOutput(raw)
	if len(parsed) != 5 {
		t.Fatalf("expected 5 parsed models, got %d: %+v", len(parsed), parsed)
	}
	if got := normalizeModelLabel("gemini-4-neon-high", parsed); got != "Gemini Neon (High)" {
		t.Fatalf("gemini-4-neon-high label=%q", got)
	}
	if got := normalizeModelLabel("gemini-4-neon-xhigh", parsed); got != "Gemini Neon (XHigh)" {
		t.Fatalf("gemini-4-neon-xhigh label=%q", got)
	}
	if got := normalizeModelLabel("gemini-helium-high", parsed); got != "Gemini Helium (High)" {
		t.Fatalf("gemini-helium-high label=%q", got)
	}
	if got := normalizeModelLabel("custom-model-only", parsed); got != "custom-model-only" {
		t.Fatalf("custom-model-only label=%q", got)
	}
	if got := normalizeModelLabel("unknown-future-model", parsed); got != "unknown-future-model" {
		t.Fatalf("unknown model fallback=%q", got)
	}
	if got := normalizeModelLabel("", parsed); got != "" {
		t.Fatalf("empty model expected empty label, got %q", got)
	}

	// parseAgyLine extracts init.model from stream-json init event.
	initEvs := parseAgyLine(`{"event":"init","conversation_id":"conv-1","init":{"model":"gemini-helium-low"}}`)
	if len(initEvs) != 1 || initEvs[0].Type != "meta" || initEvs[0].ExternalID != "conv-1" || initEvs[0].Model != "gemini-helium-low" {
		t.Fatalf("unexpected init events: %+v", initEvs)
	}

	// Transcript window exposes latest model even when trailing record is USER_INPUT or model sits before window.
	agyBase := t.TempDir()
	extID := "hist-model-1"
	logDir := filepath.Join(agyBase, "brain", extID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-27T10:00:00Z","content":"<USER_REQUEST>Hi</USER_REQUEST>"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-27T10:00:01Z","model":"gemini-4-neon-high","content":"Hello"}`,
		`{"step_index":2,"type":"USER_INPUT","created_at":"2026-12-27T10:00:02Z","content":"<USER_REQUEST>Follow up</USER_REQUEST>"}`,
	}
	if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	win, err := readAgyTranscriptWindowFromBase(agyBase, extID, 1, false, 0)
	if err != nil {
		t.Fatalf("readAgyTranscriptWindowFromBase error: %v", err)
	}
	if win.Model != "gemini-4-neon-high" {
		t.Fatalf("expected backfilled model gemini-4-neon-high, got %q", win.Model)
	}

	// Mock agy CLI that logs args and emits init.model.
	argsLog := filepath.Join(t.TempDir(), "agy-args.log")
	mockAgy := filepath.Join(t.TempDir(), "mock-agy")
	script := `#!/bin/sh
if [ "$1" = "models" ]; then
  printf 'gemini-4-neon-high            Gemini Neon (High)\ngemini-helium-high            Gemini Helium (High)\ngemini-4-neon-xhigh           Gemini Neon (XHigh)\n'
  exit 0
fi
printf '%s\n' "$*" >> "` + argsLog + `"
printf '{"event":"init","conversation_id":"agy-conv-9","init":{"model":"gemini-helium-high"}}\n'
printf '{"event":"step_update","step_update":{"conversation_id":"agy-conv-9","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"ok"}}\n'
printf '{"event":"result","result":{"conversation_id":"agy-conv-9","status":"SUCCESS","response":"ok"}}\n'
`
	if err := os.WriteFile(mockAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	srv, ts, tok, rootDir, _ := newTestServer(t, mockAgy, "nonexistent-codex")
	srv.agyBase = agyBase
	// Seed SQLite summary metadata so promoting the imported conversation resolves its workspace.
	dbPath := filepath.Join(agyBase, "conversation_summaries.db")
	seedSQL := `CREATE TABLE conversation_summaries (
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
	);
	INSERT INTO conversation_summaries VALUES ('` + extID + `','Imported Model Test','','["file://` + rootDir + `"]','2026-12-27T10:00:02Z',0,0,'','',0);`
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not installed")
	}
	if out, err := filteredCommand(context.Background(), sqliteBin, dbPath, seedSQL).CombinedOutput(); err != nil {
		t.Fatalf("seed conversation_summaries.db: %v: %s", err, out)
	}
	srv.modelMu.Lock()
	srv.agyModels = parsed
	srv.agyModelsLoaded = true
	srv.agyModelsAt = time.Now()
	srv.modelMu.Unlock()

	doReq := func(method, path string, payload map[string]any) *http.Response {
		t.Helper()
		var body io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			body = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, ts.URL+path, body)
		req.Header.Set("Authorization", "Bearer "+tok)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// Imported agy-db GET returns normalized model_label.
	gImp := doReq("GET", "/api/sessions/agy-"+extID, nil)
	if gImp.StatusCode != http.StatusOK {
		t.Fatalf("GET imported agy session got %d", gImp.StatusCode)
	}
	var impPayload struct {
		Session Session `json:"session"`
	}
	_ = json.NewDecoder(gImp.Body).Decode(&impPayload)
	gImp.Body.Close()
	if impPayload.Session.Model != "gemini-4-neon-high" || impPayload.Session.ModelLabel != "Gemini Neon (High)" {
		t.Fatalf("imported agy model mismatch: %+v", impPayload.Session)
	}

	// PATCH imported session promotes and persists chosen model.
	pImp := doReq("PATCH", "/api/sessions/agy-"+extID, map[string]any{"model": "gemini-helium-high"})
	if pImp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH imported session got %d", pImp.StatusCode)
	}
	var promoted Session
	_ = json.NewDecoder(pImp.Body).Decode(&promoted)
	pImp.Body.Close()
	if promoted.Model != "gemini-helium-high" || promoted.ModelLabel != "Gemini Helium (High)" {
		t.Fatalf("promoted session mismatch: %+v", promoted)
	}

	// PATCH rejects invalid agy model and effort.
	badPatch1 := doReq("PATCH", "/api/sessions/"+promoted.ID, map[string]any{"model": "--evil"})
	badPatch1.Body.Close()
	if badPatch1.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid PATCH model got %d want 400", badPatch1.StatusCode)
	}
	badPatch2 := doReq("PATCH", "/api/sessions/"+promoted.ID, map[string]any{"effort": "high"})
	badPatch2.Body.Close()
	if badPatch2.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid PATCH effort got %d want 400", badPatch2.StatusCode)
	}

	// New agy session starts default, turn 1 learns init.model, turn 2 switches to gemini-4-neon-xhigh.
	cRes := doReq("POST", "/api/sessions", map[string]any{"harness": "agy", "cwd": rootDir})
	if cRes.StatusCode != http.StatusCreated {
		t.Fatalf("create agy session got %d", cRes.StatusCode)
	}
	var agySess Session
	_ = json.NewDecoder(cRes.Body).Decode(&agySess)
	cRes.Body.Close()

	s1 := doReq("POST", "/api/sessions/"+agySess.ID+"/send", map[string]any{"text": "first"})
	if s1.StatusCode != http.StatusOK {
		t.Fatalf("agy turn 1 got %d", s1.StatusCode)
	}
	_ = readSSEEvents(t, s1.Body)
	s1.Body.Close()

	s2 := doReq("POST", "/api/sessions/"+agySess.ID+"/send", map[string]any{"text": "second", "model": "gemini-4-neon-xhigh"})
	if s2.StatusCode != http.StatusOK {
		t.Fatalf("agy turn 2 got %d", s2.StatusCode)
	}
	_ = readSSEEvents(t, s2.Body)
	s2.Body.Close()

	argLines := strings.Split(strings.TrimSpace(mustReadFile(t, argsLog)), "\n")
	if len(argLines) != 2 {
		t.Fatalf("expected 2 agy invocations, got %d: %v", len(argLines), argLines)
	}
	if strings.Contains(argLines[0], "--model ") {
		t.Fatalf("turn 1 default should omit --model, got %s", argLines[0])
	}
	if !strings.Contains(argLines[1], "--model gemini-4-neon-xhigh") || !strings.Contains(argLines[1], "--resume agy-conv-9") {
		t.Fatalf("turn 2 missing --model or --resume: %s", argLines[1])
	}

	// Verify persisted selection on GET after turn 2.
	gAfter := doReq("GET", "/api/sessions/"+agySess.ID, nil)
	var afterPayload struct {
		Session Session `json:"session"`
	}
	_ = json.NewDecoder(gAfter.Body).Decode(&afterPayload)
	gAfter.Body.Close()
	if afterPayload.Session.Model != "gemini-4-neon-xhigh" || afterPayload.Session.ModelLabel != "Gemini Neon (XHigh)" {
		t.Fatalf("persisted agy session mismatch: %+v", afterPayload.Session)
	}

	// Explicit PATCH empty model resets agy session back to Default.
	pReset := doReq("PATCH", "/api/sessions/"+agySess.ID, map[string]any{"model": ""})
	if pReset.StatusCode != http.StatusOK {
		t.Fatalf("PATCH reset got %d", pReset.StatusCode)
	}
	var resetSess Session
	_ = json.NewDecoder(pReset.Body).Decode(&resetSess)
	pReset.Body.Close()
	if resetSess.Model != "" || resetSess.ModelLabel != "" {
		t.Fatalf("reset session expected empty model, got %+v", resetSess)
	}
}

func TestComposerTypingScrollInvariants(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	// Verify app.js syntax first.
	if out, err := exec.Command(nodeBin, "--check", "static/app.js").CombinedOutput(); err != nil {
		t.Fatalf("node --check static/app.js failed: %v\n%s", err, out)
	}

	const harness = `
const fs = require("node:fs");
const vm = require("node:vm");
const assert = require("node:assert/strict");

const appSrc = fs.readFileSync("static/app.js", "utf8");

function makeClassList() {
  const set = new Set();
  return {
    add: (...cs) => cs.forEach((c) => set.add(c)),
    remove: (...cs) => cs.forEach((c) => set.delete(c)),
    toggle: (c, force) => {
      if (force === undefined) {
        if (set.has(c)) { set.delete(c); return false; }
        set.add(c); return true;
      }
      if (force) set.add(c); else set.delete(c);
      return Boolean(force);
    },
    contains: (c) => set.has(c),
  };
}

function makeStyle(onMutate) {
  const props = Object.create(null);
  return new Proxy({
    setProperty(k, v) { props[k] = String(v); if (onMutate) onMutate(k, props[k]); },
    removeProperty(k) { delete props[k]; if (onMutate) onMutate(k, ""); },
    getPropertyValue(k) { return props[k] || ""; },
  }, {
    get(target, prop) {
      if (prop in target) return target[prop];
      return props[prop] || "";
    },
    set(target, prop, value) {
      props[prop] = value == null ? "" : String(value);
      if (onMutate) onMutate(prop, props[prop]);
      return true;
    },
  });
}

function makeElement(id, opts = {}) {
  const listeners = new Map();
  const attrs = new Map();
  const el = {
    id: id || "",
    tagName: opts.tagName || "DIV",
    className: "",
    classList: makeClassList(),
    dataset: Object.create(null),
    style: makeStyle(opts.onStyleMutate),
    hidden: Boolean(opts.hidden),
    disabled: false,
    open: false,
    value: "",
    textContent: "",
    placeholder: "",
    title: "",
    children: [],
    lastElementChild: null,
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
    removeEventListener(type, fn) {
      const list = listeners.get(type);
      if (!list) return;
      const idx = list.indexOf(fn);
      if (idx >= 0) list.splice(idx, 1);
    },
    dispatchEvent(ev) {
      const list = (listeners.get(ev.type) || []).slice();
      for (const fn of list) fn(ev);
    },
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.get(k) || null; },
    appendChild(c) { this.children.push(c); this.lastElementChild = c; return c; },
    append(...cs) { for (const c of cs) this.appendChild(c); },
    replaceChildren(...cs) { this.children = []; this.lastElementChild = null; this.append(...cs); },
    replaceChild(next, old) {
      const idx = this.children.indexOf(old);
      if (idx >= 0) this.children[idx] = next;
      this.lastElementChild = this.children[this.children.length - 1] || null;
    },
    querySelector() { return null; },
    querySelectorAll() { return []; },
    contains() { return false; },
    focus() { document.activeElement = this; },
    showModal() { this.open = true; },
    close() { this.open = false; },
  };
  return el;
}

// Simulated flex-column layout with real browser scrollTop clamping.
let viewportHeight = 800;
let viewportWidth = 1100;
const headerHeight = 56;
let extraComposerHeight = 32;
const contentScrollHeight = 2000;

let pendingScrollEvents = [];
let pendingRafs = [];
let resizeCallbacks = [];
let observedResizeEls = [];
let observedMinRowHeight = Infinity;
let clampCount = 0;

function parsePx(v) {
  const m = /^(\d+(?:\.\d+)?)px$/.exec(String(v || "").trim());
  return m ? Number(m[1]) : 0;
}

let promptRenderedHeight = 37;
let composerRowHeight = 52;
let wrapClientHeight = viewportHeight - headerHeight - extraComposerHeight - composerRowHeight;
let wrapScrollTop = 0;

function recomputeLayout(notifyObserver = false) {
  const prevClientH = wrapClientHeight;
  const promptPx = parsePx(promptInput.style.height);
  promptRenderedHeight = promptPx > 0 ? promptPx : 37;
  const naturalRowH = Math.max(38, promptRenderedHeight) + 14;
  const minRowH = parsePx(composerRow.style.minHeight);
  composerRowHeight = Math.max(naturalRowH, minRowH);
  if (composerRowHeight < observedMinRowHeight) {
    observedMinRowHeight = composerRowHeight;
  }
  wrapClientHeight = Math.max(100, viewportHeight - headerHeight - extraComposerHeight - composerRowHeight);
  const maxTop = Math.max(0, contentScrollHeight - wrapClientHeight);
  // Real browsers synchronously clamp scrollTop when clientHeight expands and queue an async scroll event.
  if (wrapScrollTop > maxTop) {
    wrapScrollTop = maxTop;
    clampCount++;
    pendingScrollEvents.push(() => messagesWrap.dispatchEvent({ type: "scroll" }));
  }
  if (notifyObserver && wrapClientHeight !== prevClientH) {
    for (const cb of resizeCallbacks) cb();
  }
}

function flushEventsAndFrames() {
  for (let guard = 0; guard < 12; guard++) {
    const scrolls = pendingScrollEvents.splice(0);
    for (const fn of scrolls) fn();
    const rafs = pendingRafs.splice(0);
    for (const fn of rafs) fn(Date.now());
    if (pendingScrollEvents.length === 0 && pendingRafs.length === 0) break;
  }
}

const byId = new Map();
function getEl(id, opts) {
  if (!byId.has(id)) byId.set(id, makeElement(id, opts));
  return byId.get(id);
}

const appEl = getEl("app");
const messagesWrap = getEl("messages-wrap");
const btnLatest = getEl("btn-latest", { hidden: true });
const promptInput = getEl("prompt-input", {
  tagName: "TEXTAREA",
  onStyleMutate(prop) {
    if (prop === "height") recomputeLayout(false);
  },
});
const composerRow = makeElement("composer-row", {
  onStyleMutate(prop) {
    if (prop === "minHeight") recomputeLayout(false);
  },
});

Object.defineProperties(composerRow, {
  offsetHeight: { get: () => composerRowHeight },
});

Object.defineProperties(promptInput, {
  scrollHeight: {
    get() {
      // Force synchronous layout just like a real browser when reading scrollHeight.
      recomputeLayout(false);
      const lines = Math.max(1, String(promptInput.value || "").split("\n").length);
      return 14 + Math.ceil(lines * 23.2);
    },
  },
});

Object.defineProperties(messagesWrap, {
  clientWidth: { get: () => viewportWidth - 268 },
  clientHeight: { get: () => wrapClientHeight },
  scrollHeight: { get: () => contentScrollHeight },
  scrollTop: {
    get: () => wrapScrollTop,
    set(v) {
      const maxTop = Math.max(0, contentScrollHeight - wrapClientHeight);
      wrapScrollTop = Math.min(Math.max(0, Number(v) || 0), maxTop);
    },
  },
});

let windowScrollY = 0;
let windowScrollX = 0;
let windowScrollToCalls = 0;
const vvListeners = new Map();
const visualViewport = {
  width: viewportWidth,
  height: viewportHeight,
  offsetTop: 0,
  scale: 1,
  addEventListener(type, fn) {
    if (!vvListeners.has(type)) vvListeners.set(type, []);
    vvListeners.get(type).push(fn);
  },
  dispatchEvent(ev) {
    for (const fn of vvListeners.get(ev.type) || []) fn(ev);
  },
};

const document = {
  documentElement: makeElement("html"),
  title: "",
  hidden: false,
  visibilityState: "visible",
  activeElement: null,
  getElementById(id) { return getEl(id); },
  querySelector(sel) {
    if (sel === ".composer-row") return composerRow;
    return null;
  },
  querySelectorAll() { return []; },
  createElement(tag) { return makeElement("", { tagName: tag.toUpperCase() }); },
  createDocumentFragment() { return makeElement("frag"); },
  createTextNode(t) { return { textContent: t }; },
  addEventListener() {},
};

const storage = new Map();
const localStorage = {
  getItem: (k) => (storage.has(k) ? storage.get(k) : null),
  setItem: (k, v) => storage.set(k, String(v)),
  removeItem: (k) => storage.delete(k),
};

const sandbox = {
  window: null,
  document,
  navigator: {},
  localStorage,
  sessionStorage: localStorage,
  location: { pathname: "/", search: "", assign() {}, replace() {}, reload() {} },
  history: { replaceState() {} },
  visualViewport,
  URLSearchParams,
  AbortController,
  Set,
  Map,
  Date,
  Math,
  Number,
  String,
  Boolean,
  Array,
  Object,
  JSON,
  Error,
  Promise,
  console,
  performance: { now: () => Date.now() },
  get innerWidth() { return viewportWidth; },
  get innerHeight() { return viewportHeight; },
  get scrollY() { return windowScrollY; },
  get scrollX() { return windowScrollX; },
  scrollTo(x, y) {
    windowScrollX = x;
    windowScrollY = y;
    windowScrollToCalls++;
  },
  matchMedia: () => ({ matches: false }),
  getSelection: () => null,
  fetch: () => new Promise(() => {}),
  requestAnimationFrame(fn) {
    pendingRafs.push(fn);
    return pendingRafs.length;
  },
  cancelAnimationFrame() {},
  setTimeout: () => 1,
  clearTimeout() {},
  setInterval: () => 1,
  clearInterval() {},
  addEventListener() {},
  ResizeObserver: class ResizeObserver {
    constructor(cb) { this.cb = cb; resizeCallbacks.push(cb); }
    observe(target) { observedResizeEls.push(target); this.cb(); }
    disconnect() {}
  },
};
sandbox.window = sandbox;

vm.runInNewContext(appSrc, sandbox, { filename: "app.js" });
const ui = sandbox.window.__mbxWeb;
const codexUsage = { input_tokens: 11892595, cache_read_tokens: 11770259, output_tokens: 23087 };
const historyRows = [210000, 130207].map(context_tokens => ({role:"assistant", usage:{...codexUsage, context_tokens}}));
const notice = () => ui.buildContextNotice(historyRows, {harness:"codex"}, false);
assert.equal(ui.latestContextTokens(historyRows, "codex"), 130207);
assert.equal(notice(), null);
delete historyRows[1].usage.context_tokens;
assert.equal(notice(), null);
assert.equal(ui.latestContextTokens(historyRows, "codex"), 0);
historyRows[1].usage = null;
assert.equal(notice(), null);
assert.equal(ui.latestContextTokens(historyRows, "codex"), 0);
historyRows.pop();
assert.equal(notice().tokens, 210000);
assert.equal(ui.computeContextTokens({input_tokens:12,cache_read_tokens:8}, "agy"), 20);

function maxTop() {
  return Math.max(0, messagesWrap.scrollHeight - messagesWrap.clientHeight);
}

// Helper: simulate user scrolling to a position.
function userScrollTo(top) {
  messagesWrap.scrollTop = top;
  messagesWrap.dispatchEvent({ type: "scroll" });
}

// Helper: simulate user typing new text into promptInput.
function typeValue(val) {
  const prevH = wrapClientHeight;
  promptInput.value = val;
  promptInput.dispatchEvent({ type: "input" });
  flushEventsAndFrames();
  if (wrapClientHeight !== prevH) {
    for (const cb of resizeCallbacks) cb();
    flushEventsAndFrames();
  }
}

assert.ok(observedResizeEls.includes(messagesWrap), "messagesWrap must be observed by ResizeObserver");

// 1. User scrolls all the way to the bottom, then starts typing from 1 line -> 2 -> 3 -> 4 lines.
userScrollTo(maxTop());
assert.equal(messagesWrap.scrollTop, maxTop());
assert.equal(btnLatest.hidden, true);

typeValue("hello");
assert.equal(messagesWrap.scrollTop, maxTop(), "single-line first keystroke must keep bottom pinned");
assert.equal(btnLatest.hidden, true);

typeValue("line 1\nline 2");
assert.equal(messagesWrap.scrollTop, maxTop(), "growing to 2 lines must keep bottom pinned");
assert.equal(btnLatest.hidden, true);

typeValue("line 1\nline 2\nline 3");
assert.equal(messagesWrap.scrollTop, maxTop(), "growing to 3 lines must keep bottom pinned");
assert.equal(btnLatest.hidden, true);

// 2. Typing additional characters on line 3 must NEVER collapse .composer-row or clamp scrollTop.
const rowHeightAt3Lines = composerRow.offsetHeight;
observedMinRowHeight = Infinity;
clampCount = 0;
typeValue("line 1\nline 2\nline 3 more text");
assert.ok(
  observedMinRowHeight >= rowHeightAt3Lines,
  "composer row collapsed during height=auto probe: min=" + observedMinRowHeight + " expected>=" + rowHeightAt3Lines
);
assert.equal(clampCount, 0, "messagesWrap scrollTop must not be clamped while typing on same line count");
assert.equal(messagesWrap.scrollTop, maxTop(), "must remain pinned at bottom while editing multi-line input");
assert.equal(btnLatest.hidden, true, "Latest pill must stay hidden while typing at bottom");

// 3. Clearing the entire multi-line draft back to empty keeps bottom pinned and followBottom=true.
typeValue("");
assert.equal(messagesWrap.scrollTop, maxTop(), "clearing draft must keep bottom pinned");
assert.equal(btnLatest.hidden, true, "clearing draft must not falsely show Latest pill");

// 4. User scrolls UP mid-thread and starts typing: scrollTop stays anchored, never jumps to bottom.
userScrollTo(400);
assert.equal(messagesWrap.scrollTop, 400);
assert.equal(btnLatest.hidden, false);

typeValue("a");
assert.equal(messagesWrap.scrollTop, 400, "typing 1 line while scrolled up must preserve scrollTop");
assert.equal(btnLatest.hidden, false);

typeValue("line 1\nline 2\nline 3\nline 4");
assert.equal(messagesWrap.scrollTop, 400, "growing to 4 lines while scrolled up must preserve scrollTop");
assert.equal(btnLatest.hidden, false);

typeValue("line 1\nline 2\nline 3\nline 4 edit");
assert.equal(messagesWrap.scrollTop, 400, "editing multi-line input while scrolled up must preserve scrollTop");
assert.equal(btnLatest.hidden, false);

typeValue("");
assert.equal(messagesWrap.scrollTop, 400, "clearing draft while scrolled up must preserve scrollTop");
assert.equal(btnLatest.hidden, false);

// 5. External layout growth (context notice / attachment strip / subagents panel) via ResizeObserver.
userScrollTo(maxTop());
extraComposerHeight += 64;
recomputeLayout(true);
flushEventsAndFrames();
assert.equal(messagesWrap.scrollTop, maxTop(), "external composer growth must keep bottom pinned when following");
assert.equal(btnLatest.hidden, true);

userScrollTo(350);
extraComposerHeight += 48;
recomputeLayout(true);
flushEventsAndFrames();
assert.equal(messagesWrap.scrollTop, 350, "external composer growth must not yank scrollTop when scrolled up");
assert.equal(btnLatest.hidden, false);

// 6. Desktop WKWebView focusin resets unexpected document scrollY and ignores pinch-zoom for keyboard-open.
windowScrollY = 28;
windowScrollToCalls = 0;
promptInput.dispatchEvent({ type: "focusin" });
assert.equal(windowScrollY, 0, "focusin on desktop must reset stray document scrollY");
assert.ok(windowScrollToCalls >= 1);
assert.equal(appEl.classList.contains("keyboard-open"), false);
assert.equal(appEl.classList.contains("viewport-sized"), false, "idle viewport must rely on CSS inset:0 without pinning --app-height");

visualViewport.scale = 1.5;
visualViewport.height = 500;
promptInput.dispatchEvent({ type: "focusin" });
assert.equal(appEl.classList.contains("keyboard-open"), false, "pinch zoom must not toggle keyboard-open");
assert.equal(appEl.classList.contains("viewport-sized"), false, "pinch zoom must not pin viewport-sized height");

// 7. Software keyboard shrinking visualViewport activates viewport-sized and clears cleanly on dismiss.
visualViewport.scale = 1;
visualViewport.height = 460;
promptInput.dispatchEvent({ type: "focusin" });
assert.equal(appEl.classList.contains("keyboard-open"), true, "keyboard shrink must toggle keyboard-open");
assert.equal(appEl.classList.contains("viewport-sized"), true, "keyboard shrink must activate viewport-sized");

visualViewport.height = 800;
visualViewport.dispatchEvent({ type: "resize" });
promptInput.dispatchEvent({ type: "focusout" });
flushEventsAndFrames();
assert.equal(appEl.classList.contains("viewport-sized"), false, "dismissing keyboard must release viewport-sized back to inset:0");
`

	cmd := exec.Command(nodeBin, "-e", harness)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("composer typing scroll invariants test failed: %v\n%s", err, out)
	}
}

func TestMessageTimestampsFormattingAndRendering(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const assert = require("assert");
const fs = require("fs");
const vm = require("vm");

const src = fs.readFileSync("static/app.js", "utf8");
assert.ok(src.includes("function formatMessageTime("), "formatMessageTime missing");
assert.ok(src.includes("function buildMessageTimeEl("), "buildMessageTimeEl missing");
assert.ok(src.includes("c${m.created_at || \"\"}"), "messageFingerprint must track created_at");
assert.ok(src.includes("assistantMsg.created_at = new Date().toISOString()"), "SSE done must stamp assistant completion time");

// Extract and evaluate pure timestamp formatting helpers.
const start = src.indexOf("const SHORT_MONTHS =");
const end = src.indexOf("function buildMessageTimeEl(");
assert.ok(start > 0 && end > start, "timestamp helper slice not found");
const ctx = vm.createContext({ Date });
vm.runInContext(src.slice(start, end), ctx);

const now = new Date(2026, 11, 28, 8, 30, 0); // 2026-12-28 08:30 local
const sameDay = new Date(2026, 11, 28, 7, 14, 22).toISOString();
const yest = new Date(2026, 11, 27, 23, 28, 0).toISOString();
const earlier = new Date(2026, 11, 15, 9, 5, 0).toISOString();
const prevYear = new Date(2025, 4, 3, 16, 40, 0).toISOString();

assert.equal(ctx.formatMessageTime(sameDay, now), "07:14");
assert.equal(ctx.formatMessageTime(yest, now), "Yesterday 23:28");
assert.equal(ctx.formatMessageTime(earlier, now), "Dec 15, 09:05");
assert.equal(ctx.formatMessageTime(prevYear, now), "2025-05-03 16:40");
assert.equal(ctx.formatMessageTime("", now), "");
assert.equal(ctx.formatMessageTime("not-a-date", now), "");
assert.equal(ctx.formatFullDateTime(sameDay), "2026-12-28 07:14:22");
`
	cmd := exec.Command(nodeBin, "-e", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("timestamp test failed: %v\n%s", err, out)
	}
}

func TestApplyAgyFinishTime(t *testing.T) {
	base := time.Date(2026, 12, 28, 7, 29, 27, 0, time.UTC)
	finish := base.Add(5 * time.Second)
	win := messageWindow{
		Total: 2,
		End:   2,
		Messages: []Message{
			{Role: "user", Text: "hi", CreatedAt: base.Add(-10 * time.Second)},
			{Role: "assistant", Text: "done", CreatedAt: base},
		},
	}
	// Active run must not overwrite timestamp.
	applyAgyFinishTime(&win, finish, true)
	if !win.Messages[1].CreatedAt.Equal(base) {
		t.Fatalf("active run unexpectedly modified timestamp: %v", win.Messages[1].CreatedAt)
	}
	// Idle run updates last assistant message to finish time.
	applyAgyFinishTime(&win, finish, false)
	if !win.Messages[1].CreatedAt.Equal(finish) {
		t.Fatalf("expected finish time %v, got %v", finish, win.Messages[1].CreatedAt)
	}
	// Unrelated much-later metadata touch (>15m) must not overwrite an older reply.
	later := finish.Add(30 * time.Minute)
	applyAgyFinishTime(&win, later, false)
	if !win.Messages[1].CreatedAt.Equal(finish) {
		t.Fatalf("stale >15m timestamp should not overwrite reply time: got %v", win.Messages[1].CreatedAt)
	}
	// Non-tail historical window must not be modified.
	histWin := messageWindow{
		Total: 10,
		End:   5,
		Messages: []Message{
			{Role: "assistant", Text: "older", CreatedAt: base},
		},
	}
	applyAgyFinishTime(&histWin, finish, false)
	if !histWin.Messages[0].CreatedAt.Equal(base) {
		t.Fatalf("historical window modified unexpectedly: %v", histWin.Messages[0].CreatedAt)
	}
}

func TestDrawerSwipeGestureDecisionsAndWakeRecovery(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const assert = require("assert");
const fs = require("fs");
const vm = require("vm");

const src = fs.readFileSync("static/app.js", "utf8");
assert.ok(src.includes("function setupDrawerSwipeGestures("), "setupDrawerSwipeGestures missing");
assert.ok(src.includes("setupDrawerSwipeGestures();"), "setupDrawerSwipeGestures must be wired at init");
assert.ok(src.includes("probeStreamOnResume"), "wake resume retry helper missing");

const start = src.indexOf("function decideDrawerSwipe(");
const end = src.indexOf("function setupDrawerSwipeGestures(");
assert.ok(start > 0 && end > start, "decideDrawerSwipe slice not found");
const ctx = vm.createContext({});
vm.runInContext(src.slice(start, end), ctx);

// Opening (left -> right): short drag cancels, >72px opens, quick flick >=32px opens.
assert.equal(ctx.decideDrawerSwipe({ wasOpen: false, dx: 20, elapsedMs: 200, drawerWidth: 300 }), false);
assert.equal(ctx.decideDrawerSwipe({ wasOpen: false, dx: 85, elapsedMs: 300, drawerWidth: 300 }), true);
assert.equal(ctx.decideDrawerSwipe({ wasOpen: false, dx: 40, elapsedMs: 80, drawerWidth: 300 }), true);
assert.equal(ctx.decideDrawerSwipe({ wasOpen: false, dx: -90, elapsedMs: 200, drawerWidth: 300 }), false);

// Closing (right -> left): short drag stays open, >64px closes, quick flick <=-28px closes.
assert.equal(ctx.decideDrawerSwipe({ wasOpen: true, dx: -20, elapsedMs: 200, drawerWidth: 300 }), true);
assert.equal(ctx.decideDrawerSwipe({ wasOpen: true, dx: -80, elapsedMs: 300, drawerWidth: 300 }), false);
assert.equal(ctx.decideDrawerSwipe({ wasOpen: true, dx: -36, elapsedMs: 80, drawerWidth: 300 }), false);
assert.equal(ctx.decideDrawerSwipe({ wasOpen: true, dx: 80, elapsedMs: 200, drawerWidth: 300 }), true);
`
	cmd := exec.Command(nodeBin, "-e", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("drawer swipe gesture test failed: %v\n%s", err, out)
	}
}

func TestConcurrentResumeSharesSession(t *testing.T) {
	srv, _, _, root, _ := newTestServer(t, "/bin/true", "/bin/true")
	ids := make(chan string, 16)
	for range cap(ids) {
		go func() {
			s, err := srv.sessions.create("agy", root, "", "", "", " same ")
			if err != nil {
				t.Error(err)
				ids <- ""
				return
			}
			ids <- s.ID
		}()
	}
	first := <-ids
	for i := 1; i < cap(ids); i++ {
		if id := <-ids; id != first {
			t.Errorf("resume returned %s, want %s", id, first)
		}
	}
	if len(srv.sessions.list()) != 1 {
		t.Error("duplicate managed sessions for one conversation")
	}
}

// MBX_BROWSER_TEST=1 go test -run TestParallelBrowserSessions requires
// playwright-core on Node's module path and its matching Chromium.
func TestParallelBrowserSessions(t *testing.T) {
	if os.Getenv("MBX_BROWSER_TEST") != "1" {
		t.Skip("opt-in Chromium test")
	}
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	bin := writeScript(t, tmp, "mock-agy", `[ "$1" = models ] && exit 0
echo '{"event":"init","conversation_id":"test-'$$'"}'
while [ ! -f "$HOME/release" ]; do sleep 0.1; done
echo '{"event":"step_update","step_update":{"step_index":1,"state":"DONE","text_delta":"finished in '${PWD##*/}'"}}'
echo '{"event":"result","result":{"status":"SUCCESS","response":"finished in '${PWD##*/}'"}}' `)
	codex := writeScript(t, tmp, "mock-codex", mockCatalog+`echo '{"type":"thread.started","thread_id":"019afbad-1234-7777-8888-0123456789ab"}'
exec sleep 90`)
	srv, ts, token, root, _ := newTestServer(t, bin, codex)
	srv.agentScopes = os.Getenv("MBX_SCOPE_TEST") == "1"
	for _, dir := range []string{"first", "second", "third"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer cancel()
	defer srv.runs.cancelAll()
	cmd := exec.CommandContext(ctx, "node", "testdata/parallel.cjs", ts.URL)
	cmd.Stdin = strings.NewReader(token)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("browser: %v\n%s", err, out)
	}
	if srv.runs.activeCount() != 2 {
		t.Fatal("expected both turns to survive browser disconnect")
	}
	if err := os.WriteFile(filepath.Join(tmp, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if !srv.runs.waitUntilIdle(ctx) {
		t.Fatal("turns did not finish")
	}
	srv.turnWG.Wait()
	for _, sess := range srv.sessions.list() {
		msgs, err := srv.sessions.readHistory(sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if sess.Harness == "codex" {
			if len(msgs) == 0 || msgs[0].Text != "work in third" || sess.Effort != "medium" {
				t.Fatal("Codex session lost its prompt or effort")
			}
			continue
		}
		dir := filepath.Base(sess.Cwd)
		if len(msgs) != 2 || msgs[0].Text != "work in "+dir || msgs[1].Role != "assistant" || msgs[1].Text != "finished in "+dir {
			t.Fatalf("unexpected history for %s: %+v", dir, msgs)
		}
	}
}

func TestCodexResumeIdentityAndArguments(t *testing.T) {
	srv, _, _, root, _ := newTestServer(t, "/bin/true", "/bin/true")
	const id = "019afbad-1234-7777-8888-0123456789ab"
	first, err := srv.sessions.create("codex", root, "", "", "", strings.ToUpper(id))
	if err != nil {
		t.Fatal(err)
	}
	again, err := srv.sessions.create("codex", root, "", "", "", id)
	if err != nil || first.ID != again.ID || first.ExternalID != id {
		t.Errorf("same thread split: %+v %+v %v", first, again, err)
	}
	for _, bad := range []string{"thread-name", " --last ", "--help", "bad\nname"} {
		if _, err := srv.sessions.create("codex", root, "", "", "", bad); err == nil {
			t.Errorf("accepted resume id %q", bad)
		}
	}
	args := buildCodexArgs(RunRequest{ExternalID: id, ImagePaths: []string{"one.png", "two.png"}})
	if !strings.HasSuffix(strings.Join(args, " "), "-i one.png -i two.png -- "+id+" -") {
		t.Errorf("ambiguous image arguments %v", args)
	}
}

func TestCodexOversizedEventReleasesWriter(t *testing.T) {
	dir := t.TempDir()
	bin := writeScript(t, dir, "oversize", "exec head -c 8388608 /dev/zero")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var failure string
	executeTurn(ctx, newActiveRun(cancel), RunRequest{Harness: "codex", Cwd: dir, Binary: bin, Prompt: "hi"}, func(ev StreamEvent) {
		if ev.Type == "error" {
			failure = ev.Error
		}
	})
	if ctx.Err() != nil || !strings.Contains(failure, "stream read error") {
		t.Fatalf("scanner blocked the worker: %v, %q", ctx.Err(), failure)
	}
}

func TestSessionWindowKeepsLatestProseMessages(t *testing.T) {
	base := t.TempDir()
	convID := "conv-tool-heavy-1"
	tDir := filepath.Join(base, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(tDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Build a transcript with 6 prose messages (3 user + 3 assistant), followed by
	// 55 tool-only PLANNER_RESPONSE steps, then a user prompt and 45 in-progress
	// tool-only PLANNER_RESPONSE steps written after activeRun.StartedAt.
	t0 := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	var lines []string
	step := 0
	for i := 0; i < 3; i++ {
		tsU := t0.Add(time.Duration(step) * time.Second).Format(time.RFC3339)
		lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"USER_INPUT","created_at":"`+tsU+`","content":"<USER_REQUEST>User turn `+itoa(i)+`</USER_REQUEST>"}`)
		step++
		tsA := t0.Add(time.Duration(step) * time.Second).Format(time.RFC3339)
		lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"PLANNER_RESPONSE","created_at":"`+tsA+`","content":"Assistant reply `+itoa(i)+`","tool_calls":[{"name":"read_file","args":{"Path":"a.go"}}]}`)
		step++
	}
	for i := 0; i < 55; i++ {
		ts := t0.Add(time.Duration(step) * time.Second).Format(time.RFC3339)
		lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"PLANNER_RESPONSE","created_at":"`+ts+`","content":"","thinking":"step `+itoa(i)+`","tool_calls":[{"name":"run_command","args":{"CommandLine":"echo `+itoa(i)+`"}}]}`)
		step++
	}
	// Active turn: user prompt at t0+500s, followed by 45 in-progress tool steps at t0+505s..549s.
	activeStart := t0.Add(500 * time.Second)
	lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"USER_INPUT","created_at":"`+activeStart.Format(time.RFC3339)+`","content":"<USER_REQUEST>Current active prompt</USER_REQUEST>"}`)
	step++
	for i := 0; i < 45; i++ {
		ts := activeStart.Add(time.Duration(5+i) * time.Second).Format(time.RFC3339)
		lines = append(lines, `{"step_index":`+itoa(step)+`,"type":"PLANNER_RESPONSE","created_at":"`+ts+`","content":"","thinking":"live `+itoa(i)+`","tool_calls":[{"name":"run_command","args":{"CommandLine":"go test"}}]}`)
		step++
	}
	if err := os.WriteFile(filepath.Join(tDir, "transcript.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	srv, ts, tok, rootDir, _ := newTestServer(t, "nonexistent-agy", "nonexistent-codex")
	srv.agyBase = base

	getJSON := func(path string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}

	strField := func(m map[string]any, k string) string {
		s, _ := m[k].(string)
		return s
	}

	// 1. External/idle read of the same transcript has 45 trailing tool steps after
	// "Current active prompt" and 55 tool steps before it. With default min_prose=3,
	// it must expand past the tool runs to include at least 3 prose messages
	// (including an assistant prose message).
	code, body := getJSON("/api/sessions/agy-" + convID + "?limit=40")
	if code != http.StatusOK {
		t.Fatalf("external get status=%d want 200", code)
	}
	extMsgs := body["messages"].([]any)
	proseCount := 0
	assistantProse := 0
	for _, raw := range extMsgs {
		m := raw.(map[string]any)
		txt := strings.TrimSpace(strField(m, "text"))
		if txt != "" {
			proseCount++
			if strField(m, "role") == "assistant" {
				assistantProse++
			}
		}
	}
	if proseCount < 3 || assistantProse < 1 {
		t.Fatalf("expected >=3 prose messages & >=1 assistant prose, got prose=%d assistant=%d len=%d", proseCount, assistantProse, len(extMsgs))
	}

	// 2. Managed active session with 45 in-progress tool steps: must trim in-progress
	// spans BEFORE windowing so win.Messages is NOT wiped empty, and must include
	// "Current active prompt" plus prior actual Gemini replies.
	managed, err := srv.sessions.create("agy", rootDir, "", "", "Active tool heavy", convID)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.sessions.appendMessage(managed.ID, Message{Role: "user", Text: "Current active prompt", CreatedAt: activeStart}); err != nil {
		t.Fatal(err)
	}
	run, err := srv.runs.start(managed.ID, func() {})
	if err != nil {
		t.Fatal(err)
	}
	run.mu.Lock()
	run.started = activeStart
	run.mu.Unlock()
	defer srv.runs.finish(managed.ID, run)

	code2, body2 := getJSON("/api/sessions/" + managed.ID + "?limit=40&min_prose=3")
	if code2 != http.StatusOK {
		t.Fatalf("managed active get status=%d want 200", code2)
	}
	activeMsgs := body2["messages"].([]any)
	if len(activeMsgs) == 0 {
		t.Fatalf("managed active session returned empty messages after in-progress tail trim")
	}
	var gotTexts []string
	for _, raw := range activeMsgs {
		m := raw.(map[string]any)
		if txt := strings.TrimSpace(strField(m, "text")); txt != "" {
			gotTexts = append(gotTexts, strField(m, "role")+":"+txt)
		}
	}
	if len(gotTexts) < 3 {
		t.Fatalf("expected >=3 actual messages above live active run, got %v", gotTexts)
	}
	if gotTexts[len(gotTexts)-1] != "user:Current active prompt" {
		t.Fatalf("expected last historical message before live run to be user prompt, got %v", gotTexts)
	}

	// 3. Hard-cap fallback: 260 consecutive tool-only steps (> maxAutoExpandMessages)
	// still surfaces at least 1 actual prose message instead of an empty tool wall.
	convDeep := "conv-deep-tools-2"
	dDir := filepath.Join(base, "brain", convDeep, ".system_generated", "logs")
	if err := os.MkdirAll(dDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var deepLines []string
	deepLines = append(deepLines, `{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-29T20:00:00Z","content":"<USER_REQUEST>Deep task</USER_REQUEST>"}`)
	deepLines = append(deepLines, `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-29T20:00:01Z","content":"Starting deep audit now."}`)
	for i := 0; i < 260; i++ {
		deepLines = append(deepLines, `{"step_index":`+itoa(2+i)+`,"type":"PLANNER_RESPONSE","created_at":"2026-12-29T20:01:00Z","content":"","tool_calls":[{"name":"run_command","args":{"CommandLine":"step"}}]}`)
	}
	if err := os.WriteFile(filepath.Join(dDir, "transcript.jsonl"), []byte(strings.Join(deepLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dCode, dBody := getJSON("/api/sessions/agy-" + convDeep + "?limit=40&min_prose=3")
	if dCode != http.StatusOK {
		t.Fatalf("deep get status=%d want 200", dCode)
	}
	deepMsgs := dBody["messages"].([]any)
	foundDeepProse := false
	for _, raw := range deepMsgs {
		m := raw.(map[string]any)
		if strField(m, "text") == "Starting deep audit now." {
			foundDeepProse = true
			break
		}
	}
	if !foundDeepProse {
		t.Fatalf("expected hard-cap fallback to include latest prose message across 260 tool steps, got %d messages", len(deepMsgs))
	}

	// 4. Local JSONL history (Codex/Grok) also expands past tool-only steps.
	codexSess, err := srv.sessions.create("codex", rootDir, "", "", "Codex tool heavy", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = srv.sessions.appendMessage(codexSess.ID, Message{Role: "user", Text: "Fix build"})
	_ = srv.sessions.appendMessage(codexSess.ID, Message{Role: "assistant", Text: "Inspecting compiler output."})
	for i := 0; i < 50; i++ {
		_ = srv.sessions.appendMessage(codexSess.ID, Message{Role: "assistant", Text: "", Tools: []ToolEntry{{Name: "shell", Status: "done"}}})
	}
	cxCode, cxBody := getJSON("/api/sessions/" + codexSess.ID + "?limit=40&min_prose=3")
	if cxCode != http.StatusOK {
		t.Fatalf("codex get status=%d want 200", cxCode)
	}
	cxMsgs := cxBody["messages"].([]any)
	if len(cxMsgs) != 52 {
		t.Fatalf("expected local history window to expand to all 52 messages to include prose, got %d", len(cxMsgs))
	}

	// 5. Invalid min_prose values are rejected with 400.
	for _, bad := range []string{"?min_prose=-1", "?min_prose=25", "?min_prose=abc"} {
		bCode, _ := getJSON("/api/sessions/agy-" + convID + bad)
		if bCode != http.StatusBadRequest {
			t.Fatalf("%s got status %d want 400", bad, bCode)
		}
	}

	// 6. Missing/empty created_at parses as 0 (not year-0001 UnixNano) so
	// trimInProgressAgySpans still trims trailing in-progress steps without timestamps.
	if got := parseAgyUnixNano(""); got != 0 {
		t.Fatalf("parseAgyUnixNano('') = %d, want 0", got)
	}
	if got := parseAgyUnixNano("not-a-timestamp"); got != 0 {
		t.Fatalf("parseAgyUnixNano(invalid) = %d, want 0", got)
	}
	spans := []transcriptMsgSpan{
		{userAt: activeStart.UnixNano(), createdAt: activeStart.UnixNano(), hasText: true},
		{createdAt: 0, hasText: false},
	}
	trimmed := trimInProgressAgySpans(spans, activeStart.Add(-2*time.Second))
	if len(trimmed) != 1 {
		t.Fatalf("expected missing-timestamp trailing in-progress span to be trimmed, got len=%d", len(trimmed))
	}

	// 7. readParentSubagentLaunches ignores an incomplete trailing line without \n
	// so subsequent appends never emit duplicate launches.
	subParent := "conv-partial-sub-launch"
	pDir := filepath.Join(base, "brain", subParent, ".system_generated", "logs")
	if err := os.MkdirAll(pDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pPath := filepath.Join(pDir, "transcript.jsonl")
	line1 := `{"step_index":0,"type":"PLANNER_RESPONSE","created_at":"2026-12-29T20:00:00Z","tool_calls":[{"name":"invoke_subagent","args":{"Role":"Auditor","TypeName":"research","Prompt":"Check"}}]}` + "\n"
	line2NoNL := `{"step_index":1,"type":"GENERIC","created_at":"2026-12-29T20:00:01Z","content":"{\"conversationId\":\"sub-partial-1\"}"}`
	if err := os.WriteFile(pPath, []byte(line1+line2NoNL), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readParentSubagentLaunches(base, subParent); len(got) != 0 {
		t.Fatalf("expected 0 launches before trailing newline is flushed, got %d", len(got))
	}
	fAppend, err := os.OpenFile(pPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fAppend.WriteString("\n")
	_ = fAppend.Close()
	if got := readParentSubagentLaunches(base, subParent); len(got) != 1 || got[0].ID != "sub-partial-1" {
		t.Fatalf("expected exactly 1 launch after newline flush, got %+v", got)
	}
}
