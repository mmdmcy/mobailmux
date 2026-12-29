package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGrokCatalogDiscovery(t *testing.T) {
	tmp := t.TempDir()
	grokHome := filepath.Join(tmp, "grok-home")
	if err := os.MkdirAll(grokHome, 0o700); err != nil {
		t.Fatal(err)
	}
	cacheJSON := `{
		"models": {
			"grok-4.7": {
				"info": {
					"id": "grok-4.7",
					"name": "Grok 4.7",
					"hidden": false,
					"reasoning_effort": "high",
					"supports_reasoning_effort": true,
					"reasoning_efforts": [
						{"id": "xhigh", "label": "Extra High", "default": false},
						{"id": "high", "label": "High", "default": true},
						{"id": "medium", "label": "Medium", "default": false},
						{"id": "low", "label": "Low", "default": false}
					]
				}
			},
			"grok-4.7-build-fast": {
				"info": {
					"id": "grok-4.7-build-fast",
					"name": "Grok 4.7 Fast",
					"hidden": false,
					"reasoning_effort": "high",
					"supports_reasoning_effort": true,
					"reasoning_efforts": [
						{"id": "high", "label": "High", "default": true},
						{"id": "low", "label": "Low", "default": false}
					]
				}
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(grokHome, "models_cache.json"), []byte(cacheJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeGrok := writeScript(t, tmp, "fake-grok", `
if [ "$1" = "models" ]; then
  printf 'You are not authenticated.\n\nDefault model: grok-4.7\n\nAvailable models:\n  * grok-4.7 (default)\n  - grok-4.7-build-fast\n'
  exit 0
fi
exit 1
`)

	info, err := readGrokCatalog(context.Background(), fakeGrok, grokHome)
	if err != nil {
		t.Fatalf("readGrokCatalog error: %v", err)
	}
	if !info.Available || !info.HasEffort {
		t.Fatalf("expected available+has_effort, got %+v", info)
	}
	if info.DefaultModel != "grok-4.7" {
		t.Fatalf("expected default grok-4.7, got %q", info.DefaultModel)
	}
	if info.DefaultEffort != "high" {
		t.Fatalf("expected default effort high, got %q", info.DefaultEffort)
	}
	if len(info.Models) != 2 || info.Models[0].Label != "Grok 4.7" || info.Models[1].Label != "Grok 4.7 Fast" {
		t.Fatalf("unexpected models: %+v", info.Models)
	}
	if len(info.Models[0].Efforts) != 4 || info.Models[0].Efforts[0].ID != "low" || info.Models[0].Efforts[3].ID != "xhigh" {
		t.Fatalf("expected efforts ordered low..xhigh, got %+v", info.Models[0].Efforts)
	}
}

func TestParseGrokLine(t *testing.T) {
	evs := parseGrokLine(`{"type":"thought","data":"Checking files"}`)
	if len(evs) != 1 || evs[0].Type != "thinking" || evs[0].Text != "Checking files" {
		t.Fatalf("thought parse mismatch: %+v", evs)
	}

	evs = parseGrokLine(`{"type":"tool_call","toolCallId":"c1","toolName":"read_file","status":"in_progress","rawInput":{"path":"web/main.go"}}`)
	if len(evs) != 1 || evs[0].Type != "tool" || evs[0].Tool == nil || evs[0].Tool.ID != "c1" || evs[0].Tool.Name != "read_file" || evs[0].Tool.Status != "running" {
		t.Fatalf("tool_call parse mismatch: %+v", evs)
	}

	evs = parseGrokLine(`{"type":"tool_call_update","toolCallId":"c1","status":"completed","content":[{"type":"text","text":"ok"}]}`)
	if len(evs) != 1 || evs[0].Type != "tool" || evs[0].Tool.Status != "completed" || evs[0].Tool.Output != "ok" {
		t.Fatalf("tool_call_update parse mismatch: %+v", evs)
	}

	evs = parseGrokLine(`{"type":"usage","messageId":"resp_1","usage":{"input_tokens":1000,"cache_read_input_tokens":2000,"output_tokens":50,"reasoning_tokens":20}}`)
	if len(evs) != 1 || evs[0].Type != "usage" || evs[0].Usage.ContextTokens != 3000 || evs[0].Usage.InputTokens != 3000 {
		t.Fatalf("usage parse mismatch: %+v", evs)
	}

	// Real grok 1.0.x per-call usage events tag with signature (no messageId).
	evs = parseGrokLine(`{"type":"usage","signature":"abc123sig","usage":{"input_tokens":11483,"cache_read_input_tokens":10112,"output_tokens":81,"reasoning_tokens":80}}`)
	if len(evs) != 1 || evs[0].Type != "usage" || evs[0].Usage.ContextTokens != 21595 || evs[0].Usage.InputTokens != 21595 {
		t.Fatalf("signature-tagged usage should set context_tokens: %+v", evs)
	}

	// Grok write / search_replace tool_call_update extracts concise summary instead of raw JSON.
	evs = parseGrokLine(`{"type":"tool_call_update","toolCallId":"c2","status":"completed","content":[{"type":"diff","path":"/tmp/hello.txt","oldText":"","newText":"hi\n"}],"rawOutput":{"type":"SearchReplace","EditsApplied":{"tool_output_for_prompt_concise":"The file /tmp/hello.txt has been created."}}}`)
	if len(evs) != 1 || evs[0].Type != "tool" || evs[0].Tool.Output != "The file /tmp/hello.txt has been created." {
		t.Fatalf("write tool output parse mismatch: %+v", evs)
	}

	if got := extractToolTargetHint(`{"target_file":"/home/user/repo/web/go.mod"}`); got != "go.mod" {
		t.Fatalf("expected target_file hint 'go.mod', got %q", got)
	}

	evs = parseGrokLine(`{"type":"usage","usage":{"input_tokens":5000,"cache_read_input_tokens":2000,"output_tokens":50}}`)
	if len(evs) != 1 || evs[0].Type != "usage" || evs[0].Usage.ContextTokens != 0 {
		t.Fatalf("untagged aggregate usage should not set context_tokens: %+v", evs)
	}

	evs = parseGrokLine(`{"type":"end","stopReason":"end_turn","sessionId":"01a2c2fe-088a-7650-a272-8a98f1a8bdd1","usage":{"input_tokens":1500,"cache_read_input_tokens":2000,"output_tokens":90,"total_tokens":3590}}`)
	if len(evs) != 2 || evs[0].Type != "meta" || evs[0].ExternalID != "01a2c2fe-088a-7650-a272-8a98f1a8bdd1" || evs[1].Type != "usage" || evs[1].Usage.ContextTokens != 0 {
		t.Fatalf("end parse mismatch: %+v", evs)
	}

	evs = parseGrokLine(`{"type":"end","stopReason":"max_turns","sessionId":"01a2c2fe-088a-7650-a272-8a98f1a8bdd1"}`)
	if len(evs) != 2 || evs[0].Type != "meta" || evs[1].Type != "error" || !strings.Contains(evs[1].Error, "max_turns") {
		t.Fatalf("non-end_turn stopReason should emit error: %+v", evs)
	}

	evs = parseGrokLine(`{"type":"error","message":"rate limited","text":"partial reply"}`)
	if len(evs) != 2 || !evs[0].finalReply || evs[0].Text != "partial reply" || evs[1].Type != "error" || evs[1].Error != "rate limited" {
		t.Fatalf("error parse mismatch: %+v", evs)
	}
}

func TestGrokSessionTurnAndResume(t *testing.T) {
	tmp := t.TempDir()
	argsLog := filepath.Join(tmp, "grok-args.log")
	fakeGrok := writeScript(t, tmp, "fake-grok", `
if [ "$1" = "models" ]; then
  printf 'Default model: grok-4.7\n  * grok-4.7 (default)\n  - grok-4.6\n'
  exit 0
fi
printf 'ENV=%s ARGS=%s\n' "$GROK_DISABLE_AUTOUPDATER" "$*" >> `+argsLog+`
PROMPT=$(cat)
printf 'PROMPT=%s\n' "$PROMPT" >> `+argsLog+`
printf '{"type":"thought","data":"Checking..."}\n'
printf '{"type":"tool_call","toolCallId":"call_1","toolName":"read_file","status":"in_progress","rawInput":{"path":"README.md"}}\n'
printf '{"type":"tool_call_update","toolCallId":"call_1","status":"completed","content":[{"type":"text","text":"readme"}]}\n'
printf '{"type":"text","data":"Grok reply: %s"}\n' "$PROMPT"
printf '{"type":"usage","usage":{"input_tokens":500,"cache_read_input_tokens":1000,"output_tokens":40}}\n'
printf '{"type":"end","stopReason":"end_turn","sessionId":"01a2c2fe-088a-7650-a272-8a98f1a8bdd1","usage":{"input_tokens":500,"cache_read_input_tokens":1000,"output_tokens":40,"total_tokens":1540}}\n'
`)

	srv, ts, tok, rootDir, _ := newTestServer(t, filepath.Join(tmp, "missing-agy"), filepath.Join(tmp, "missing-codex"))
	srv.grokBin = fakeGrok
	srv.grokAlwaysApprove = true

	// 1. /api/meta advertises grok with has_effort=true and grok-4.7 default.
	req, _ := http.NewRequest("GET", ts.URL+"/api/meta", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Harnesses []harnessInfo `json:"harnesses"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var grokH *harnessInfo
	for i := range meta.Harnesses {
		if meta.Harnesses[i].ID == "grok" {
			grokH = &meta.Harnesses[i]
		}
	}
	if grokH == nil || !grokH.Available || !grokH.HasEffort || grokH.DefaultModel != "grok-4.7" {
		t.Fatalf("unexpected grok harness in /api/meta: %+v", grokH)
	}

	// 2. Create grok session with explicit model & effort.
	createBody, _ := json.Marshal(map[string]string{
		"harness": "grok",
		"cwd":     rootDir,
		"model":   "grok-4.7",
		"effort":  "medium",
	})
	req, _ = http.NewRequest("POST", ts.URL+"/api/sessions", bytes.NewReader(createBody))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create grok session status=%d", resp.StatusCode)
	}
	var sess Session
	if err := json.NewDecoder(resp.Body).Decode(&sess); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// 3. First turn streams and records sessionId.
	sendTurn := func(text string) {
		body, _ := json.Marshal(map[string]string{"text": text})
		r, _ := http.NewRequest("POST", ts.URL+"/api/sessions/"+sess.ID+"/send", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("send status=%d", res.StatusCode)
		}
		events := readSSEEvents(t, res.Body)
		sawDelta := false
		for _, ev := range events {
			if ev.Event == "delta" && strings.Contains(ev.Data["text"].(string), text) {
				sawDelta = true
			}
		}
		if !sawDelta {
			t.Fatalf("did not receive expected delta for %q; events=%+v", text, events)
		}
	}

	sendTurn("hello grok")
	sendTurn("second turn")

	rawLog, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(rawLog)
	if !strings.Contains(logStr, "ENV=1") {
		t.Fatalf("expected GROK_DISABLE_AUTOUPDATER=1, got:\n%s", logStr)
	}
	if !strings.Contains(logStr, "--always-approve") || !strings.Contains(logStr, "--effort medium") {
		t.Fatalf("expected --always-approve and --effort medium, got:\n%s", logStr)
	}
	if !strings.Contains(logStr, "--resume 01a2c2fe-088a-7650-a272-8a98f1a8bdd1") {
		t.Fatalf("expected second turn to resume external session ID, got:\n%s", logStr)
	}
}

func TestConsultCLI(t *testing.T) {
	tmp := t.TempDir()
	fakeGrok := writeScript(t, tmp, "fake-grok", `
cat >/dev/null
printf '{"type":"text","data":"Grok findings: LGTM (%s)"}\n' "$*"
printf '{"type":"end","stopReason":"end_turn","sessionId":"grok-sess-1","usage":{"input_tokens":100,"output_tokens":10}}\n'
`)
	fakeCodex := writeScript(t, tmp, "fake-codex", `
cat >/dev/null
printf '{"type":"thread.started","thread_id":"codex-sess-1"}\n'
printf '{"type":"item.completed","item":{"id":"m1","type":"agent_message","text":"Codex findings: LGTM (%s)"}}\n' "$*"
printf '{"type":"turn.completed","usage":{"input_tokens":200,"output_tokens":20}}\n'
`)
	fakeAgy := writeScript(t, tmp, "fake-agy", `
printf '{"type":"init","session_id":"agy-sess-1"}\n'
printf '{"type":"step_update","text_delta":"Agy findings: LGTM"}\n'
printf '{"type":"result","status":"success"}\n'
`)

	// 1. Dry-run across all three harnesses verifies read-only flags & default grok-4.7.
	var outBuf, errBuf bytes.Buffer
	code := runConsultCLIWithIO([]string{
		"--dry-run", "--format", "json",
		"--agents", "agy,codex,grok",
		"--cwd", tmp,
		"--agy-bin", fakeAgy,
		"--codex-bin", fakeCodex,
		"--grok-bin", fakeGrok,
		"Review web/",
	}, nil, &outBuf, &errBuf)
	if code != 0 {
		t.Fatalf("dry-run exit=%d stderr=%s", code, errBuf.String())
	}
	var dryResp struct {
		Results []consultResult `json:"results"`
	}
	if err := json.Unmarshal(outBuf.Bytes(), &dryResp); err != nil {
		t.Fatalf("dry-run json decode: %v\n%s", err, outBuf.String())
	}
	if len(dryResp.Results) != 3 {
		t.Fatalf("expected 3 dry-run results, got %d", len(dryResp.Results))
	}
	agyCmd := strings.Join(dryResp.Results[0].Command, " ")
	if !strings.Contains(agyCmd, "--mode plan") {
		t.Fatalf("expected agy read-only --mode plan, got: %s", agyCmd)
	}
	codexCmd := strings.Join(dryResp.Results[1].Command, " ")
	if !strings.Contains(codexCmd, "--sandbox read-only") {
		t.Fatalf("expected codex read-only sandbox, got: %s", codexCmd)
	}
	grokCmd := strings.Join(dryResp.Results[2].Command, " ")
	if !strings.Contains(grokCmd, "--model grok-4.7") || !strings.Contains(grokCmd, "--permission-mode dontAsk") || !strings.Contains(grokCmd, "--tools Read,Grep,Glob") {
		t.Fatalf("expected grok read-only flags + grok-4.7 default, got: %s", grokCmd)
	}

	// 2. Parallel consult across grok + codex returns both replies and session IDs.
	outBuf.Reset()
	errBuf.Reset()
	code = runConsultCLIWithIO([]string{
		"--format", "json",
		"--agents", "grok,codex",
		"--cwd", tmp,
		"--codex-bin", fakeCodex,
		"--grok-bin", fakeGrok,
		"Check for edge cases",
	}, nil, &outBuf, &errBuf)
	if code != 0 {
		t.Fatalf("parallel consult exit=%d stderr=%s", code, errBuf.String())
	}
	var liveResp struct {
		Results []consultResult `json:"results"`
	}
	if err := json.Unmarshal(outBuf.Bytes(), &liveResp); err != nil {
		t.Fatal(err)
	}
	if len(liveResp.Results) != 2 || liveResp.Results[0].Agent != "grok" || liveResp.Results[0].SessionID != "grok-sess-1" ||
		liveResp.Results[1].Agent != "codex" || liveResp.Results[1].SessionID != "codex-sess-1" {
		t.Fatalf("unexpected parallel consult results: %+v", liveResp.Results)
	}

	// 3. Multi-turn follow-up with --resume works with agent before flags (`mbx consult grok --resume ...`).
	outBuf.Reset()
	errBuf.Reset()
	code = runConsultCLIWithIO([]string{
		"grok",
		"--format", "json",
		"--resume", "grok-sess-1",
		"--cwd", tmp,
		"--grok-bin", fakeGrok,
		"Follow up on item 1",
	}, nil, &outBuf, &errBuf)
	if code != 0 {
		t.Fatalf("resume consult exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(outBuf.String(), "--resume grok-sess-1") {
		t.Fatalf("expected --resume flag in grok reply, got: %s", outBuf.String())
	}

	outBuf.Reset()
	errBuf.Reset()
	code = runConsultCLIWithIO([]string{
		"--resume", "grok-sess-1",
		"--agents", "grok,codex",
		"--cwd", tmp,
		"Follow up",
	}, nil, &outBuf, &errBuf)
	if code != 2 {
		t.Fatalf("expected exit 2 for --resume with multiple agents, got %d", code)
	}

	// Reject multi-agent --mode edit to prevent conflicting concurrent writes.
	outBuf.Reset()
	errBuf.Reset()
	code = runConsultCLIWithIO([]string{
		"--mode", "edit",
		"--agents", "grok,codex",
		"--cwd", tmp,
		"Edit files",
	}, nil, &outBuf, &errBuf)
	if code != 2 || !strings.Contains(errBuf.String(), "single target agent") {
		t.Fatalf("expected exit 2 for multi-agent edit, got code=%d stderr=%s", code, errBuf.String())
	}

	// 4. Recursion depth limit stops runaway agent loops.
	t.Setenv("MBX_CONSULT_DEPTH", "2")
	outBuf.Reset()
	errBuf.Reset()
	code = runConsultCLIWithIO([]string{
		"--cwd", tmp,
		"--grok-bin", fakeGrok,
		"grok", "Loop check",
	}, nil, &outBuf, &errBuf)
	if code != 1 || !strings.Contains(errBuf.String(), "depth limit") {
		t.Fatalf("expected recursion guard exit 1, got code=%d stderr=%s", code, errBuf.String())
	}
}
