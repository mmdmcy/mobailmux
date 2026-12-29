package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func authedRequest(t *testing.T, srv *server, token, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.handler().ServeHTTP(rec, req)
	return rec
}

func TestSubagentsDiscoveryFromSQLiteAndTranscripts(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 binary not installed")
	}

	srv, _, token, ws, _ := newTestServer(t, "/bin/true", "/bin/true")
	agyBase := filepath.Join(t.TempDir(), "agy-base")
	parentID := "parent-conv-1111"
	childRunID := "child-run-2222"
	childDoneID := "child-done-3333"
	childErrID := "child-err-4444"

	// Create SQLite conversation_summaries.db with parent + 3 children.
	dbPath := filepath.Join(agyBase, "conversation_summaries.db")
	if err := os.MkdirAll(agyBase, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sql := fmt.Sprintf(`
CREATE TABLE conversation_summaries (
  conversation_id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT "",
  preview TEXT NOT NULL DEFAULT "",
  step_count INTEGER NOT NULL DEFAULT 0,
  last_modified_time DATETIME NOT NULL,
  workspace_uris TEXT NOT NULL DEFAULT "[]",
  status TEXT NOT NULL DEFAULT "",
  agent_name TEXT NOT NULL DEFAULT "",
  parent_conversation_id TEXT NOT NULL DEFAULT "",
  spawner_conversation_id TEXT NOT NULL DEFAULT "",
  non_top_level NUMERIC NOT NULL DEFAULT 0,
  nesting_depth INTEGER NOT NULL DEFAULT 0,
  not_fully_idle NUMERIC NOT NULL DEFAULT 0,
  killed NUMERIC NOT NULL DEFAULT 0,
  has_waiting_steps NUMERIC NOT NULL DEFAULT 0
);
INSERT INTO conversation_summaries VALUES ('%s','Main task','',6,'%s','["file://%s"]','CASCADE_RUN_STATUS_RUNNING','','','',0,0,1,0,0);
INSERT INTO conversation_summaries VALUES ('%s','','',4,'%s','["file://%s"]','CASCADE_RUN_STATUS_RUNNING','research','%s','%s',1,1,1,0,0);
INSERT INTO conversation_summaries VALUES ('%s','','',9,'%s','["file://%s"]','CASCADE_RUN_STATUS_IDLE','self','%s','%s',1,1,0,0,0);
INSERT INTO conversation_summaries VALUES ('%s','','',3,'%s','["file://%s"]','CASCADE_RUN_STATUS_IDLE','research','%s','%s',1,1,0,0,0);
`,
		parentID, now.Format(time.RFC3339), ws,
		childRunID, now.Format(time.RFC3339), ws, parentID, parentID,
		childDoneID, now.Add(-10*time.Second).Format(time.RFC3339), ws, parentID, parentID,
		childErrID, now.Add(-20*time.Second).Format(time.RFC3339), ws, parentID, parentID,
	)
	if out, err := exec.Command("sqlite3", dbPath, sql).CombinedOutput(); err != nil {
		t.Fatalf("sqlite3 init failed: %v (%s)", err, string(out))
	}

	writeTranscript := func(convID string, lines []string) {
		dir := filepath.Join(agyBase, "brain", convID, ".system_generated", "logs")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "transcript.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Parent transcript with invoke_subagent calls and GENERIC outputs.
	writeTranscript(parentID, []string{
		fmt.Sprintf(`{"step_index":0,"type":"USER_INPUT","created_at":"%s","content":"<USER_REQUEST>Investigate everything</USER_REQUEST>"}`, now.Add(-2*time.Minute).Format(time.RFC3339)),
		fmt.Sprintf(`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"%s","tool_calls":[{"name":"invoke_subagent","args":{"Role":"\"Frontend Researcher\"","TypeName":"\"research\"","Model":"\"Gemini Helium (High)\"","Prompt":"\"Audit app.js for race conditions\""}},{"name":"invoke_subagent","args":{"Role":"\"Backend Tester\"","TypeName":"\"self\"","Model":"\"Gemini Helium (High)\"","Prompt":"\"Run Go tests\""}},{"name":"invoke_subagent","args":{"Role":"\"Broken Checker\"","TypeName":"\"research\"","Prompt":"\"Check failing path\""}}]}`, now.Add(-90*time.Second).Format(time.RFC3339)),
		fmt.Sprintf(`{"step_index":2,"type":"GENERIC","created_at":"%s","content":"Created the following subagent:\n{\n  \"conversationId\": \"%s\"\n}"}`, now.Add(-89*time.Second).Format(time.RFC3339), childRunID),
		fmt.Sprintf(`{"step_index":3,"type":"GENERIC","created_at":"%s","content":"Created the following subagent:\n{\n  \"conversationId\": \"%s\"\n}"}`, now.Add(-88*time.Second).Format(time.RFC3339), childDoneID),
		fmt.Sprintf(`{"step_index":4,"type":"GENERIC","created_at":"%s","content":"Created the following subagent:\n{\n  \"conversationId\": \"%s\"\n}"}`, now.Add(-87*time.Second).Format(time.RFC3339), childErrID),
	})

	// Running child transcript (currently executing read_file).
	writeTranscript(childRunID, []string{
		fmt.Sprintf(`{"step_index":0,"type":"SYSTEM_MESSAGE","created_at":"%s"}`, now.Add(-45*time.Second).Format(time.RFC3339)),
		fmt.Sprintf(`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"%s","model":"gemini-helium-high","tool_calls":[{"name":"read_file","args":{"Path":"\"/repo/web/static/app.js\""}}]}`, now.Add(-5*time.Second).Format(time.RFC3339)),
	})

	// Completed child transcript.
	writeTranscript(childDoneID, []string{
		fmt.Sprintf(`{"step_index":0,"type":"SYSTEM_MESSAGE","created_at":"%s"}`, now.Add(-60*time.Second).Format(time.RFC3339)),
		fmt.Sprintf(`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"%s","model":"gemini-helium-high","tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test ./...\""}}]}`, now.Add(-40*time.Second).Format(time.RFC3339)),
		fmt.Sprintf(`{"step_index":2,"type":"GENERIC","created_at":"%s","content":"PASS ok 1.2s"}`, now.Add(-20*time.Second).Format(time.RFC3339)),
		fmt.Sprintf(`{"step_index":3,"type":"PLANNER_RESPONSE","created_at":"%s","model":"gemini-helium-high","content":"All Go tests passed cleanly."}`, now.Add(-15*time.Second).Format(time.RFC3339)),
	})

	// Failed child transcript.
	writeTranscript(childErrID, []string{
		fmt.Sprintf(`{"step_index":0,"type":"SYSTEM_MESSAGE","created_at":"%s"}`, now.Add(-50*time.Second).Format(time.RFC3339)),
		fmt.Sprintf(`{"step_index":1,"type":"ERROR_MESSAGE","created_at":"%s","error":"sandbox denied command"}`, now.Add(-25*time.Second).Format(time.RFC3339)),
	})

	srv.agyBase = agyBase

	// Check GET /api/sessions reports running_subagents=1 on parent session.
	recList := authedRequest(t, srv, token, http.MethodGet, "/api/sessions", nil)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions: %d %s", recList.Code, recList.Body.String())
	}
	var listResp struct {
		Sessions []Session `json:"sessions"`
	}
	if err := json.Unmarshal(recList.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	foundParent := false
	for _, s := range listResp.Sessions {
		if s.ExternalID == parentID {
			foundParent = true
			if s.RunningSubagents != 1 {
				t.Fatalf("expected running_subagents=1, got %d", s.RunningSubagents)
			}
		}
	}
	if !foundParent {
		t.Fatalf("parent session not found in /api/sessions")
	}

	// Check GET /api/sessions/agy-<parentID> returns all 3 subagents with rich details.
	recGet := authedRequest(t, srv, token, http.MethodGet, "/api/sessions/agy-"+parentID, nil)
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions/agy-%s: %d %s", parentID, recGet.Code, recGet.Body.String())
	}
	var getResp struct {
		Session   Session        `json:"session"`
		Subagents []SubagentInfo `json:"subagents"`
	}
	if err := json.Unmarshal(recGet.Body.Bytes(), &getResp); err != nil {
		t.Fatal(err)
	}
	if len(getResp.Subagents) != 3 {
		t.Fatalf("expected 3 subagents, got %d: %+v", len(getResp.Subagents), getResp.Subagents)
	}
	byID := make(map[string]SubagentInfo)
	for _, sub := range getResp.Subagents {
		byID[sub.ID] = sub
	}

	runSub := byID[childRunID]
	if runSub.Role != "Frontend Researcher" || runSub.TypeName != "research" || runSub.Status != "running" {
		t.Fatalf("unexpected running subagent: %+v", runSub)
	}
	if !strings.Contains(runSub.CurrentActivity, "read_file") || !strings.Contains(runSub.CurrentActivity, "app.js") {
		t.Fatalf("expected running subagent activity to mention read_file/app.js, got %q", runSub.CurrentActivity)
	}
	if runSub.ElapsedSec < 30 {
		t.Fatalf("expected running subagent elapsed >= 30s, got %d", runSub.ElapsedSec)
	}

	doneSub := byID[childDoneID]
	if doneSub.Role != "Backend Tester" || doneSub.Status != "done" {
		t.Fatalf("unexpected done subagent: %+v", doneSub)
	}
	if !strings.Contains(doneSub.LatestOutput, "All Go tests passed") {
		t.Fatalf("expected done subagent output, got %q", doneSub.LatestOutput)
	}
	if doneSub.ElapsedSec < 40 || doneSub.ElapsedSec > 55 {
		t.Fatalf("expected done subagent duration ~45s, got %d", doneSub.ElapsedSec)
	}

	errSub := byID[childErrID]
	if errSub.Status != "error" || !strings.Contains(errSub.Error, "sandbox denied") {
		t.Fatalf("unexpected error subagent: %+v", errSub)
	}
}

func TestMessageQueueFIFOAutoDrainAndCancelPause(t *testing.T) {
	tmp := t.TempDir()

	// Mock agy that takes 350ms per turn and echoes its -p prompt.
	mockAgy := filepath.Join(tmp, "mock-agy.sh")
	script := `#!/bin/sh
prompt=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -p) prompt="$2"; shift 2 ;;
    *) shift ;;
  esac
done
printf '{"event":"init","conversation_id":"agy-queue-conv-1"}\n'
if [ "$prompt" = "idle-immediate" ]; then
  sleep 1.2
else
  sleep 0.35
fi
printf '{"event":"step_update","step_update":{"conversation_id":"agy-queue-conv-1","step_index":1,"state":"DONE","text_delta":"Echo: %s"}}\n' "$prompt"
printf '{"event":"result","result":{"conversation_id":"agy-queue-conv-1","status":"SUCCESS","response":"Echo: %s"}}\n' "$prompt"
`
	if err := os.WriteFile(mockAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	srv, ts, token, ws, _ := newTestServer(t, mockAgy, "/bin/true")

	// Create session.
	recCreate := authedRequest(t, srv, token, http.MethodPost, "/api/sessions", map[string]string{
		"harness": "agy",
		"cwd":     ws,
		"title":   "Queue Test",
	})
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", recCreate.Code, recCreate.Body.String())
	}
	var sess Session
	if err := json.Unmarshal(recCreate.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}

	// Start Turn 1 via real HTTP SSE request in background.
	turn1Done := make(chan string, 1)
	go func() {
		body, _ := json.Marshal(map[string]string{"text": "first-turn"})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/sessions/"+sess.ID+"/send", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			turn1Done <- "ERR:" + err.Error()
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		turn1Done <- string(raw)
	}()

	// Wait until session is active.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if srv.runs.isActive(sess.ID) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !srv.runs.isActive(sess.ID) {
		t.Fatal("expected turn 1 to become active")
	}

	// Enqueue second-turn and third-turn while first-turn is active.
	recQ1 := authedRequest(t, srv, token, http.MethodPost, "/api/sessions/"+sess.ID+"/queue", map[string]string{
		"text": "second-turn-removed",
	})
	if recQ1.Code != http.StatusAccepted {
		t.Fatalf("queue 1 expected 202, got %d %s", recQ1.Code, recQ1.Body.String())
	}
	var q1Resp struct {
		Queued         bool            `json:"queued"`
		Item           QueuedMessage   `json:"item"`
		QueuedMessages []QueuedMessage `json:"queued_messages"`
	}
	if err := json.Unmarshal(recQ1.Body.Bytes(), &q1Resp); err != nil {
		t.Fatal(err)
	}
	if !q1Resp.Queued || len(q1Resp.QueuedMessages) != 1 {
		t.Fatalf("unexpected queue 1 response: %+v", q1Resp)
	}

	recQ2 := authedRequest(t, srv, token, http.MethodPost, "/api/sessions/"+sess.ID+"/queue", map[string]string{
		"text": "third-turn-kept",
	})
	if recQ2.Code != http.StatusAccepted {
		t.Fatalf("queue 2 expected 202, got %d %s", recQ2.Code, recQ2.Body.String())
	}

	// Remove second-turn-removed before turn 1 ends.
	recDel := authedRequest(t, srv, token, http.MethodDelete, "/api/sessions/"+sess.ID+"/queue/"+q1Resp.Item.ID, nil)
	if recDel.Code != http.StatusOK {
		t.Fatalf("delete queued failed: %d %s", recDel.Code, recDel.Body.String())
	}

	// Wait for Turn 1 SSE stream to end and verify done event includes has_queued:true.
	sseOut := <-turn1Done
	if !strings.Contains(sseOut, `"has_queued":true`) {
		t.Fatalf("expected has_queued:true in Turn 1 SSE done event, got:\n%s", sseOut)
	}

	// Wait for auto-drained third-turn-kept to complete.
	waitDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(waitDeadline) {
		if !srv.runs.isActive(sess.ID) && !srv.runs.hasQueued(sess.ID) {
			msgs, _ := srv.sessions.readHistory(sess.ID)
			if len(msgs) >= 4 {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}

	msgs, err := srv.sessions.readHistory(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("expected 4 persisted messages (turn 1 + drained turn 3), got %d: %+v", len(msgs), msgs)
	}
	if msgs[0].Text != "first-turn" || !strings.Contains(msgs[1].Text, "Echo: first-turn") ||
		msgs[2].Text != "third-turn-kept" || !strings.Contains(msgs[3].Text, "Echo: third-turn-kept") {
		t.Fatalf("unexpected history order/contents: %+v", msgs)
	}

	// Idle POST /queue should immediately start a turn instead of stranding in queue.
	recIdleQ := authedRequest(t, srv, token, http.MethodPost, "/api/sessions/"+sess.ID+"/queue", map[string]string{
		"text": "idle-immediate",
	})
	if recIdleQ.Code != http.StatusOK {
		t.Fatalf("idle queue expected 200, got %d %s", recIdleQ.Code, recIdleQ.Body.String())
	}
	var idleResp struct {
		Queued  bool `json:"queued"`
		Started bool `json:"started"`
	}
	if err := json.Unmarshal(recIdleQ.Body.Bytes(), &idleResp); err != nil {
		t.Fatal(err)
	}
	if idleResp.Queued || !idleResp.Started {
		t.Fatalf("expected queued=false started=true on idle session, got %+v", idleResp)
	}

	// Enqueue one message while idle-immediate is active, then cancel active turn:
	// the queued message must stay paused (NOT auto-drained after explicit Stop).
	recPausedQ := authedRequest(t, srv, token, http.MethodPost, "/api/sessions/"+sess.ID+"/queue", map[string]string{
		"text": "paused-after-stop",
	})
	if recPausedQ.Code != http.StatusAccepted {
		t.Fatalf("paused queue expected 202, got %d %s", recPausedQ.Code, recPausedQ.Body.String())
	}

	recCancel := authedRequest(t, srv, token, http.MethodPost, "/api/sessions/"+sess.ID+"/cancel", nil)
	if recCancel.Code != http.StatusOK {
		t.Fatalf("cancel failed: %d", recCancel.Code)
	}

	// Wait until idle after cancel.
	stopDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(stopDeadline) && srv.runs.isActive(sess.ID) {
		time.Sleep(25 * time.Millisecond)
	}
	if srv.runs.isActive(sess.ID) {
		t.Fatal("expected session to become idle after cancel")
	}
	if srv.runs.queueCount(sess.ID) != 1 {
		t.Fatalf("expected paused queued item to remain in queue after cancel, got count=%d", srv.runs.queueCount(sess.ID))
	}

	// Now explicitly drain the paused queue via POST /queue/drain.
	recDrain := authedRequest(t, srv, token, http.MethodPost, "/api/sessions/"+sess.ID+"/queue/drain", nil)
	if recDrain.Code != http.StatusOK {
		t.Fatalf("drain failed: %d %s", recDrain.Code, recDrain.Body.String())
	}
	drainDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(drainDeadline) {
		if !srv.runs.isActive(sess.ID) {
			msgs, _ = srv.sessions.readHistory(sess.ID)
			found := false
			for _, m := range msgs {
				if m.Role == "assistant" && strings.Contains(m.Text, "Echo: paused-after-stop") {
					found = true
				}
			}
			if found {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	msgs, _ = srv.sessions.readHistory(sess.ID)
	foundDrained := false
	for _, m := range msgs {
		if m.Role == "assistant" && strings.Contains(m.Text, "Echo: paused-after-stop") {
			foundDrained = true
		}
	}
	if !foundDrained {
		t.Fatalf("expected drained message reply in history, got: %+v", msgs)
	}
}

func TestSubagentsLiveSSEEventDuringActiveTurn(t *testing.T) {
	tmp := t.TempDir()
	agyBase := filepath.Join(tmp, "agy-base")
	childID := "live-sub-9999"

	// Mock agy that emits invoke_subagent tool call and creates a child transcript before finishing.
	mockAgy := filepath.Join(tmp, "mock-agy-sub.sh")
	script := fmt.Sprintf(`#!/bin/sh
printf '{"event":"init","conversation_id":"live-parent-8888"}\n'
mkdir -p "%s/brain/%s/.system_generated/logs"
printf '{"step_index":0,"type":"SYSTEM_MESSAGE","created_at":"2026-12-26T18:00:00Z"}\n' > "%s/brain/%s/.system_generated/logs/transcript.jsonl"
printf '{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-26T18:00:01Z","model":"gemini-helium-high","tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test\""}}]}\n' >> "%s/brain/%s/.system_generated/logs/transcript.jsonl"
printf '{"event":"step_update","step_update":{"conversation_id":"live-parent-8888","step_index":1,"state":"DONE","step_type":"tool","tool_name":"invoke_subagent","input":{"Role":"Live QA Subagent","TypeName":"research","Prompt":"Check live stream"},"output":"Created subagent {\\"conversationId\\": \\"%s\\"}"}}\n'
sleep 1.8
printf '{"event":"step_update","step_update":{"conversation_id":"live-parent-8888","step_index":2,"state":"DONE","text_delta":"Done with subagent."}}\n'
printf '{"event":"result","result":{"conversation_id":"live-parent-8888","status":"SUCCESS","response":"Done with subagent."}}\n'
`, agyBase, childID, agyBase, childID, agyBase, childID, childID)
	if err := os.WriteFile(mockAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	srv, ts, token, ws, _ := newTestServer(t, mockAgy, "/bin/true")
	srv.agyBase = agyBase

	recCreate := authedRequest(t, srv, token, http.MethodPost, "/api/sessions", map[string]string{
		"harness": "agy",
		"cwd":     ws,
	})
	var sess Session
	if err := json.Unmarshal(recCreate.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]string{"text": "run a subagent"})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/sessions/"+sess.ID+"/send", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	sawSubagentsEvent := false
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event: subagents") {
			sawSubagentsEvent = true
		}
		if strings.Contains(line, "Live QA Subagent") {
			sawSubagentsEvent = true
		}
	}
	if !sawSubagentsEvent {
		t.Fatal("expected live SSE stream to emit event: subagents with Live QA Subagent")
	}
}

func TestStaticAssetsIncludeSubagentsQueueAndDrafts(t *testing.T) {
	htmlBytes, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	jsBytes, err := staticFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	cssBytes, err := staticFS.ReadFile("static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	htmlStr := string(htmlBytes)
	jsStr := string(jsBytes)
	cssStr := string(cssBytes)

	for _, needle := range []string{"subagents-panel", "queue-strip", "btn-subagents-toggle"} {
		if !strings.Contains(htmlStr, needle) {
			t.Fatalf("index.html missing %q", needle)
		}
	}
	for _, needle := range []string{"DRAFTS_STORAGE_KEY", "beginViewTransition", "detachStream", "enqueueMessage", "renderSubagents", "openDisclosures"} {
		if !strings.Contains(jsStr, needle) {
			t.Fatalf("app.js missing %q", needle)
		}
	}
	for _, needle := range []string{".subagents-panel", ".queue-strip", ".send-btn.queue-mode"} {
		if !strings.Contains(cssStr, needle) {
			t.Fatalf("style.css missing %q", needle)
		}
	}
}

func TestParseAgyLineToolErrorObjectAndSubagentInfo(t *testing.T) {
	// Real agy stream-json emits tool_info.error as an object {type, message}.
	errLine := `{"event":"step_update","step_update":{"conversation_id":"conv-1","step_index":5,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"rm -rf /nope"},"error":{"type":"PERMISSION_DENIED","message":"blocked by policy"}}}}`
	evs := parseAgyLine(errLine)
	var toolEv *ToolEntry
	for _, ev := range evs {
		if ev.Type == "tool" && ev.Tool != nil {
			toolEv = ev.Tool
		}
	}
	if toolEv == nil {
		t.Fatalf("expected tool event from object tool_info.error, got %+v", evs)
	}
	if toolEv.Status != "error" || !strings.Contains(toolEv.Output, "PERMISSION_DENIED: blocked by policy") {
		t.Fatalf("unexpected tool error entry: %+v", toolEv)
	}

	// Real agy stream-json emits subagent_info.subagents on subagent-spawning steps.
	subLine := `{"event":"step_update","step_update":{"conversation_id":"conv-1","step_index":6,"state":"DONE","step_type":"tool","tool_name":"invoke_subagent","subagent_info":{"subagents":[{"type_name":"research","role":"Codebase Auditor","conversation_id":"sub-aaa-111","log_uri":"file:///tmp/a"},{"type_name":"self","role":"UI Tester","conversation_id":"sub-bbb-222","log_uri":"file:///tmp/b"}]}}}`
	subEvs := parseAgyLine(subLine)
	var subTool *ToolEntry
	for _, ev := range subEvs {
		if ev.Type == "tool" && ev.Tool != nil {
			subTool = ev.Tool
		}
	}
	if subTool == nil {
		t.Fatalf("expected tool event from subagent_info, got %+v", subEvs)
	}
	launches := extractSubagentLaunchesFromTools([]ToolEntry{*subTool}, time.Now().UTC())
	if len(launches) != 2 {
		t.Fatalf("expected 2 extracted subagent launches, got %d (%+v)", len(launches), launches)
	}
	if launches[0].ID != "sub-aaa-111" || launches[0].Role != "Codebase Auditor" || launches[0].TypeName != "research" {
		t.Fatalf("unexpected launch[0]: %+v", launches[0])
	}
	if launches[1].ID != "sub-bbb-222" || launches[1].Role != "UI Tester" || launches[1].TypeName != "self" {
		t.Fatalf("unexpected launch[1]: %+v", launches[1])
	}
}

func TestTrimInProgressAgyTailPreventsActiveDuplicates(t *testing.T) {
	now := time.Now().UTC()
	win := messageWindow{
		Total: 5,
		End:   5,
		Messages: []Message{
			{ID: "step-0", Role: "user", Text: "Old prompt", CreatedAt: now.Add(-5 * time.Minute)},
			{ID: "step-1", Role: "assistant", Text: "Old reply", CreatedAt: now.Add(-4 * time.Minute)},
			{ID: "step-2", Role: "user", Text: "Current prompt", CreatedAt: now.Add(-1 * time.Second)},
			{ID: "step-3", Role: "assistant", Thinking: "Live step 1", CreatedAt: now},
			{ID: "step-4", Role: "assistant", Thinking: "Live step 2", CreatedAt: now.Add(500 * time.Millisecond)},
		},
	}
	trimmed := trimInProgressAgyTail(win, &ActiveRunSnapshot{StartedAt: now})
	if len(trimmed.Messages) != 3 || trimmed.Total != 3 || trimmed.End != 3 {
		t.Fatalf("expected 3 messages after trimming live tail, got len=%d total=%d end=%d", len(trimmed.Messages), trimmed.Total, trimmed.End)
	}
	if trimmed.Messages[2].Role != "user" || trimmed.Messages[2].Text != "Current prompt" {
		t.Fatalf("expected last message to be active turn user input, got %+v", trimmed.Messages[2])
	}
}

func TestQueuedMessageEditAndCancel(t *testing.T) {
	srv, _, token, ws, _ := newTestServer(t, "/bin/true", "/bin/true")
	sess, err := srv.sessions.create("agy", ws, "", "", "", "Queue edit test")
	if err != nil {
		t.Fatal(err)
	}
	run, err := srv.runs.start(sess.ID, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.runs.finish(sess.ID, run)

	enq1 := authedRequest(t, srv, token, http.MethodPost, "/api/sessions/"+sess.ID+"/queue", map[string]any{
		"text": "Original follow-up",
	})
	if enq1.Code != http.StatusAccepted {
		t.Fatalf("enqueue 1: %d %s", enq1.Code, enq1.Body.String())
	}
	enq2 := authedRequest(t, srv, token, http.MethodPost, "/api/sessions/"+sess.ID+"/queue", map[string]any{
		"text": "Second follow-up",
	})
	if enq2.Code != http.StatusAccepted {
		t.Fatalf("enqueue 2: %d %s", enq2.Code, enq2.Body.String())
	}
	var enqResp struct {
		QueuedMessages []QueuedMessage `json:"queued_messages"`
	}
	if err := json.Unmarshal(enq2.Body.Bytes(), &enqResp); err != nil || len(enqResp.QueuedMessages) != 2 {
		t.Fatalf("unexpected queue after enqueue: %v %s", err, enq2.Body.String())
	}
	q1, q2 := enqResp.QueuedMessages[0].ID, enqResp.QueuedMessages[1].ID

	// Reject empty text update when there are no images.
	badPatch := authedRequest(t, srv, token, http.MethodPatch, "/api/sessions/"+sess.ID+"/queue/"+q1, map[string]any{
		"text": "   ",
	})
	if badPatch.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on empty queued edit, got %d %s", badPatch.Code, badPatch.Body.String())
	}

	// Edit first queued message text in place, keeping queue order intact.
	patchRes := authedRequest(t, srv, token, http.MethodPatch, "/api/sessions/"+sess.ID+"/queue/"+q1, map[string]any{
		"text": "Updated follow-up text",
	})
	if patchRes.Code != http.StatusOK {
		t.Fatalf("PATCH queued message: %d %s", patchRes.Code, patchRes.Body.String())
	}
	var patchBody struct {
		Updated        bool            `json:"updated"`
		Item           QueuedMessage   `json:"item"`
		QueuedMessages []QueuedMessage `json:"queued_messages"`
	}
	if err := json.Unmarshal(patchRes.Body.Bytes(), &patchBody); err != nil {
		t.Fatal(err)
	}
	if !patchBody.Updated || patchBody.Item.Text != "Updated follow-up text" || len(patchBody.QueuedMessages) != 2 || patchBody.QueuedMessages[0].Text != "Updated follow-up text" || patchBody.QueuedMessages[1].ID != q2 {
		t.Fatalf("unexpected PATCH response: %+v", patchBody)
	}

	// Cancel second queued message.
	delRes := authedRequest(t, srv, token, http.MethodDelete, "/api/sessions/"+sess.ID+"/queue/"+q2, nil)
	if delRes.Code != http.StatusOK {
		t.Fatalf("DELETE queued message: %d %s", delRes.Code, delRes.Body.String())
	}
	var delBody struct {
		Removed        bool            `json:"removed"`
		QueuedMessages []QueuedMessage `json:"queued_messages"`
	}
	if err := json.Unmarshal(delRes.Body.Bytes(), &delBody); err != nil {
		t.Fatal(err)
	}
	if !delBody.Removed || len(delBody.QueuedMessages) != 1 || delBody.QueuedMessages[0].ID != q1 {
		t.Fatalf("unexpected DELETE response: %+v", delBody)
	}

	// Editing a missing/cancelled queued message returns 404.
	missingPatch := authedRequest(t, srv, token, http.MethodPatch, "/api/sessions/"+sess.ID+"/queue/"+q2, map[string]any{
		"text": "Too late",
	})
	if missingPatch.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on missing queued message, got %d %s", missingPatch.Code, missingPatch.Body.String())
	}
}

func TestSessionArchiveRestoreAndEmptyFlag(t *testing.T) {
	srv, _, token, ws, _ := newTestServer(t, "/bin/true", "/bin/true")
	created := authedRequest(t, srv, token, http.MethodPost, "/api/sessions", map[string]any{
		"harness": "codex",
		"cwd":     ws,
		"title":   "Unused codex chat",
	})
	if created.Code != http.StatusCreated {
		t.Fatalf("create session: %d %s", created.Code, created.Body.String())
	}
	var sess Session
	if err := json.Unmarshal(created.Body.Bytes(), &sess); err != nil {
		t.Fatal(err)
	}
	if !sess.Empty || sess.Archived {
		t.Fatalf("expected new unstarted session empty=true archived=false, got %+v", sess)
	}

	// Archiving while a turn is running must fail with 409 Conflict.
	run, err := srv.runs.start(sess.ID, func() {})
	if err != nil {
		t.Fatal(err)
	}
	busyArch := authedRequest(t, srv, token, http.MethodPatch, "/api/sessions/"+sess.ID, map[string]any{
		"archived": true,
	})
	if busyArch.Code != http.StatusConflict {
		t.Fatalf("expected 409 archiving active session, got %d %s", busyArch.Code, busyArch.Body.String())
	}
	srv.runs.finish(sess.ID, run)

	// Append a message -> session is no longer empty.
	if err := srv.sessions.appendMessage(sess.ID, Message{Role: "user", Text: "Hello"}); err != nil {
		t.Fatal(err)
	}
	origUpdated := sess.UpdatedAt

	// Archive without changing UpdatedAt.
	archRes := authedRequest(t, srv, token, http.MethodPatch, "/api/sessions/"+sess.ID, map[string]any{
		"archived": true,
	})
	if archRes.Code != http.StatusOK {
		t.Fatalf("archive session: %d %s", archRes.Code, archRes.Body.String())
	}
	var archived Session
	if err := json.Unmarshal(archRes.Body.Bytes(), &archived); err != nil {
		t.Fatal(err)
	}
	if !archived.Archived || archived.Empty || !archived.UpdatedAt.Equal(origUpdated) {
		t.Fatalf("unexpected archived session: %+v (origUpdated=%v)", archived, origUpdated)
	}

	// Restore session.
	restRes := authedRequest(t, srv, token, http.MethodPatch, "/api/sessions/"+sess.ID, map[string]any{
		"archived": false,
	})
	if restRes.Code != http.StatusOK {
		t.Fatalf("restore session: %d %s", restRes.Code, restRes.Body.String())
	}
	var restored Session
	if err := json.Unmarshal(restRes.Body.Bytes(), &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Archived || restored.Empty {
		t.Fatalf("expected restored non-empty session, got %+v", restored)
	}
}

func TestGetSessionSubagentTranscriptAndScoping(t *testing.T) {
	srv, _, token, ws, _ := newTestServer(t, "/bin/true", "/bin/true")
	agyBase := srv.agyBase
	parentExt := "parent-conv-9001"
	childReady := "child-ready-1001"
	childFresh := "child-fresh-1002"
	unrelated := "unrelated-conv-9999"

	writeLines := func(convID string, content string) string {
		dir := filepath.Join(agyBase, "brain", convID, ".system_generated", "logs")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "transcript.jsonl")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	now := time.Now().UTC().Format(time.RFC3339)
	// Parent session with two spawned subagents recorded in its transcript.
	writeLines(parentExt, strings.Join([]string{
		fmt.Sprintf(`{"step_index":0,"type":"USER_INPUT","created_at":"%s","content":"<USER_REQUEST>Audit everything</USER_REQUEST>"}`, now),
		fmt.Sprintf(`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"%s","tool_calls":[{"name":"invoke_subagent","args":{"Role":"\"QA Auditor\"","TypeName":"\"research\"","Prompt":"\"Check edge cases\""}},{"name":"invoke_subagent","args":{"Role":"\"Fresh Worker\"","TypeName":"\"self\"","Prompt":"\"Start soon\""}}]}`, now),
		fmt.Sprintf(`{"step_index":2,"type":"GENERIC","created_at":"%s","content":"Created the following subagent:\n{\"conversationId\":\"%s\"}"}`, now, childReady),
		fmt.Sprintf(`{"step_index":3,"type":"GENERIC","created_at":"%s","content":"Created the following subagent:\n{\"conversationId\":\"%s\"}"}`, now, childFresh),
	}, "\n")+"\n")

	// Child 1 has a transcript with a partial trailing line (simulating concurrent write).
	partialLine := fmt.Sprintf(`{"step_index":2,"type":"PLANNER_RESPONSE","created_at":"%s","content":"Final audit reply`, now)
	childPath := writeLines(childReady,
		fmt.Sprintf(`{"step_index":0,"type":"USER_INPUT","created_at":"%s","content":"<USER_REQUEST>Check edge cases</USER_REQUEST>"}`+"\n", now)+
			fmt.Sprintf(`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"%s","thinking":"Inspecting files","content":"Found 2 findings."}`+"\n", now)+
			partialLine)

	// Unrelated conversation must NOT be accessible via parent's subagent endpoint.
	writeLines(unrelated, fmt.Sprintf(`{"step_index":0,"type":"USER_INPUT","created_at":"%s","content":"Private other chat"}`+"\n", now))

	sess, err := srv.sessions.create("agy", ws, "", "", "Mother session", parentExt)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Child with transcript returns 200 and parsed messages (ignoring incomplete trailing line without losing it).
	res1 := authedRequest(t, srv, token, http.MethodGet, "/api/sessions/"+sess.ID+"/subagents/"+childReady+"?limit=40", nil)
	if res1.Code != http.StatusOK {
		t.Fatalf("GET ready subagent: %d %s", res1.Code, res1.Body.String())
	}
	var body1 struct {
		Subagent SubagentInfo `json:"subagent"`
		Messages []Message    `json:"messages"`
	}
	if err := json.Unmarshal(res1.Body.Bytes(), &body1); err != nil {
		t.Fatal(err)
	}
	if body1.Subagent.ID != childReady || body1.Subagent.Role != "QA Auditor" || len(body1.Messages) != 2 {
		t.Fatalf("unexpected ready subagent response: %+v", body1)
	}

	// Finish writing the previously partial trailing line -> next read must include it (incremental cache must not drop it!).
	f, err := os.OpenFile(childPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(` complete."}` + "\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	res1b := authedRequest(t, srv, token, http.MethodGet, "/api/sessions/"+sess.ID+"/subagents/"+childReady+"?limit=40", nil)
	if res1b.Code != http.StatusOK {
		t.Fatalf("GET updated subagent: %d %s", res1b.Code, res1b.Body.String())
	}
	var body1b struct {
		Messages []Message `json:"messages"`
	}
	if err := json.Unmarshal(res1b.Body.Bytes(), &body1b); err != nil {
		t.Fatal(err)
	}
	if len(body1b.Messages) != 3 || !strings.Contains(body1b.Messages[2].Text, "Final audit reply complete.") {
		t.Fatalf("partial trailing JSONL line was dropped after flush: %+v", body1b.Messages)
	}

	// 2. Fresh child with no transcript file yet returns 200 with empty messages and running status.
	res2 := authedRequest(t, srv, token, http.MethodGet, "/api/sessions/"+sess.ID+"/subagents/"+childFresh, nil)
	if res2.Code != http.StatusOK {
		t.Fatalf("GET fresh subagent: %d %s", res2.Code, res2.Body.String())
	}
	var body2 struct {
		Subagent SubagentInfo `json:"subagent"`
		Messages []Message    `json:"messages"`
	}
	if err := json.Unmarshal(res2.Body.Bytes(), &body2); err != nil {
		t.Fatal(err)
	}
	if body2.Subagent.ID != childFresh || body2.Subagent.Status != "running" || len(body2.Messages) != 0 {
		t.Fatalf("unexpected fresh subagent response: %+v", body2)
	}

	// 3. Unrelated conversation is rejected with 404 (strict parent-child scoping).
	resUnrel := authedRequest(t, srv, token, http.MethodGet, "/api/sessions/"+sess.ID+"/subagents/"+unrelated, nil)
	if resUnrel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unrelated conversation, got %d %s", resUnrel.Code, resUnrel.Body.String())
	}

	// 4. Path traversal inside subid is rejected with 400.
	resBad := authedRequest(t, srv, token, http.MethodGet, "/api/sessions/"+sess.ID+"/subagents/foo..bar", nil)
	if resBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for '..' in subagent id, got %d %s", resBad.Code, resBad.Body.String())
	}
}
