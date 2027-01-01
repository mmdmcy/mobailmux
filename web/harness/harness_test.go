package harness

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestModelParsersAndDiscovery(t *testing.T) {
	agyRaw := "\r⠋ Fetching available models...\rgemini-4-neon-high\tGemini Neon (High)\n" +
		"gemini-helium-medium  Gemini Helium (Medium)\n" +
		"-bad-flag  Ignored\n"
	agy := ParseAgyModels(agyRaw)
	if len(agy) != 2 || agy[0].ID != "gemini-4-neon-high" || agy[0].Label != "Gemini Neon (High)" || agy[1].ID != "gemini-helium-medium" {
		t.Fatalf("unexpected agy models: %+v", agy)
	}

	agyDir := t.TempDir()
	if id, lbl := ResolveAgyDefaultModel(agyDir, agy); id != "" || lbl != "" {
		t.Fatalf("expected empty default without settings.json, got %q %q", id, lbl)
	}
	if err := os.WriteFile(filepath.Join(agyDir, "settings.json"), []byte(`{"model":"Gemini Neon (High)"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, lbl := ResolveAgyDefaultModel(agyDir, agy); id != "gemini-4-neon-high" || lbl != "Gemini Neon (High)" {
		t.Fatalf("expected label match gemini-4-neon-high, got id=%q lbl=%q", id, lbl)
	}
	if id, lbl := ResolveAgyDefaultModel(agyDir, nil); id != "" || lbl != "Gemini Neon (High)" {
		t.Fatalf("expected unmatched fallback label, got id=%q lbl=%q", id, lbl)
	}
	if err := os.WriteFile(filepath.Join(agyDir, "settings.json"), []byte(`{"model":"gemini-helium-medium"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, lbl := ResolveAgyDefaultModel(agyDir, agy); id != "gemini-helium-medium" || lbl != "Gemini Helium (Medium)" {
		t.Fatalf("expected id match gemini-helium-medium, got id=%q lbl=%q", id, lbl)
	}

	grokRaw := "Default model: grok-4.7\n* grok-4.7 (default)\n- grok-4.7-fast\n"
	gids, gdef := ParseGrokModels(grokRaw)
	if len(gids) != 2 || gdef != "grok-4.7" {
		t.Fatalf("unexpected grok models: ids=%+v def=%q", gids, gdef)
	}

	// Mock Codex app-server supporting initialize, model/list, and config/read.
	dir := t.TempDir()
	mockCodex := filepath.Join(dir, "mock-codex")
	script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*) echo '{"id":1,"result":{}}' ;;
    *'"method":"model/list"'*) echo '{"id":2,"result":{"data":[{"model":"gpt-6-luna","displayName":"GPT-6 Luna","isDefault":true,"defaultReasoningEffort":"medium","supportedReasoningEfforts":[{"reasoningEffort":"medium"},{"reasoningEffort":"high"}]},{"model":"hidden-x","hidden":true}]}}' ;;
    *'"method":"config/read"'*) echo '{"id":3,"result":{"config":{"model":"gpt-6-luna","model_reasoning_effort":"high"}}}' ;;
  esac
done
`
	if err := os.WriteFile(mockCodex, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cat, err := DiscoverCodex(context.Background(), mockCodex, nil, "test")
	if err != nil {
		t.Fatalf("DiscoverCodex: %v", err)
	}
	if len(cat.Models) != 1 || cat.DefaultModel != "gpt-6-luna" || cat.DefaultEffort != "high" {
		t.Fatalf("unexpected codex catalog: %+v", cat)
	}
}

func TestRunTextTurnAndNDJSONParsers(t *testing.T) {
	if !IsNonFatalCodexNotice("This session was recorded with model gpt-5 is resuming with gpt-6") {
		t.Fatal("expected non-fatal codex resume notice")
	}
	if got := ParseAgyErrorField(json.RawMessage(`{"message":"quota exceeded"}`)); got != "quota exceeded" {
		t.Fatalf("ParseAgyErrorField = %q", got)
	}

	dir := t.TempDir()
	mockAgy := filepath.Join(dir, "mock-agy")
	script := `#!/bin/sh
echo '{"event":"init","conversation_id":"conv-123"}'
echo '{"event":"step_update","step_update":{"text_delta":"Hello "}}'
echo '{"event":"step_update","step_update":{"text_delta":"world"}}'
echo '{"event":"result","result":{"conversation_id":"conv-123","status":"SUCCESS"}}'
`
	if err := os.WriteFile(mockAgy, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	extID, err := RunTextTurn(context.Background(), TurnRequest{
		Backend:         "agy",
		Bin:             mockAgy,
		Cwd:             dir,
		Prompt:          "hi",
		Model:           "gemini-helium-medium",
		NoServer:        true,
		SkipPermissions: true,
	}, func(d string) { out.WriteString(d) })
	if err != nil {
		t.Fatalf("RunTextTurn agy: %v", err)
	}
	if extID != "conv-123" || out.String() != "Hello world" {
		t.Fatalf("got id=%q out=%q", extID, out.String())
	}

	// Codex fallback via --output-last-message when stdout has no agent_message item.
	mockCodex := filepath.Join(dir, "mock-codex")
	codexScript := `#!/bin/sh
last=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--output-last-message" ]; then last="$2"; shift 2; continue; fi
  shift
done
cat >/dev/null
echo '{"type":"thread.started","thread_id":"thr-9"}'
if [ -n "$last" ]; then printf 'Final fallback reply' > "$last"; fi
`
	if err := os.WriteFile(mockCodex, []byte(codexScript), 0o700); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	extID, err = RunTextTurn(context.Background(), TurnRequest{
		Backend: "codex",
		Bin:     mockCodex,
		Cwd:     dir,
		Prompt:  "hi",
		Model:   "gpt-6-luna",
		Effort:  "medium",
	}, func(d string) { out.WriteString(d) })
	if err != nil {
		t.Fatalf("RunTextTurn codex: %v", err)
	}
	if extID != "thr-9" || out.String() != "Final fallback reply" {
		t.Fatalf("codex got id=%q out=%q", extID, out.String())
	}
}

func TestSanitizeImagePaths(t *testing.T) {
	cwd := t.TempDir()
	outside := t.TempDir()
	okImg := filepath.Join(cwd, "a.png")
	badExt := filepath.Join(cwd, "b.svg")
	outImg := filepath.Join(outside, "c.png")
	_ = os.WriteFile(okImg, []byte("x"), 0o600)
	_ = os.WriteFile(badExt, []byte("x"), 0o600)
	_ = os.WriteFile(outImg, []byte("x"), 0o600)

	got := SanitizeImagePaths(cwd, []string{okImg, okImg, badExt, outImg, "a.png"}, 8)
	if len(got) != 1 || got[0] != okImg {
		t.Fatalf("got %v, want [%s]", got, okImg)
	}
}

func TestStructuredStatusEventsAndRunTurn(t *testing.T) {
	if got := FormatToolDisplay("read_file", `{"Path":"/tmp/dir/plan.md"}`); got != "read_file · plan.md" {
		t.Fatalf("FormatToolDisplay path = %q", got)
	}
	if got := FormatToolDisplay("run_command", `{"toolSummary":"Run unit tests","CommandLine":"go test ./..."}`); got != "run_command · Run unit tests" {
		t.Fatalf("FormatToolDisplay summary = %q", got)
	}
	if got := FormatToolDisplay("shell", "go test ./...\nsecond line"); got != "shell · go test ./..." {
		t.Fatalf("FormatToolDisplay plain = %q", got)
	}

	_, _, _, st := ParseAgyEvent(`{"event":"step_update","step_update":{"state":"RUNNING","tool_info":{"name":"read_file","parameters":{"Path":"/work/notes.md"}}}}`, false)
	if st == nil || st.Kind != "tool" || st.Name != "read_file" || st.Detail != "read_file · notes.md" || st.State != "running" {
		t.Fatalf("unexpected agy tool status: %+v", st)
	}
	_, _, _, st = ParseAgyEvent(`{"event":"step_update","step_update":{"state":"RUNNING","subagent_info":{"subagents":[{"role":"QA Auditor","type_name":"research"}]}}}`, false)
	if st == nil || st.Name != "invoke_subagent" || st.Detail != "invoke_subagent · QA Auditor" {
		t.Fatalf("unexpected agy subagent status: %+v", st)
	}

	_, _, _, st = ParseCodexEvent(`{"type":"item.started","item":{"type":"command_execution","command":"go test ./..."}}`)
	if st == nil || st.Kind != "tool" || st.Name != "shell" || st.Detail != "shell · go test ./..." || st.State != "running" {
		t.Fatalf("unexpected codex tool status: %+v", st)
	}
	_, _, _, st = ParseCodexEvent(`{"type":"item.completed","item":{"type":"web_search","query":"eu vat rules"}}`)
	if st == nil || st.Name != "web_search" || st.Detail != "web_search · eu vat rules" || st.State != "done" {
		t.Fatalf("unexpected codex web_search status: %+v", st)
	}

	_, _, _, st = ParseGrokEvent(`{"type":"tool_call","toolName":"read_file","status":"in_progress","rawInput":{"path":"docs/invoice.pdf"}}`)
	if st == nil || st.Kind != "tool" || st.Name != "read_file" || st.Detail != "read_file · invoice.pdf" || st.State != "running" {
		t.Fatalf("unexpected grok tool_call status: %+v", st)
	}

	dir := t.TempDir()
	mockAgy := filepath.Join(dir, "mock-agy-status")
	script := `#!/bin/sh
echo '{"event":"init","conversation_id":"conv-status"}'
echo '{"event":"step_update","step_update":{"state":"RUNNING","tool_info":{"name":"read_file","parameters":{"Path":"/work/receipt.pdf"}}}}'
echo '{"event":"step_update","step_update":{"text_delta":"Parsed receipt."}}'
echo '{"event":"result","result":{"conversation_id":"conv-status","status":"SUCCESS"}}'
`
	if err := os.WriteFile(mockAgy, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var gotStatuses []StatusEvent
	var gotText strings.Builder
	extID, err := RunTurn(context.Background(), TurnRequest{
		Backend: "agy",
		Bin:     mockAgy,
		Cwd:     dir,
		Prompt:  "check receipt",
	}, TurnCallbacks{
		OnDelta:  func(d string) { gotText.WriteString(d) },
		OnStatus: func(s StatusEvent) { gotStatuses = append(gotStatuses, s) },
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if extID != "conv-status" || gotText.String() != "Parsed receipt." {
		t.Fatalf("got id=%q text=%q", extID, gotText.String())
	}
	if len(gotStatuses) != 1 || gotStatuses[0].Detail != "read_file · receipt.pdf" {
		t.Fatalf("unexpected statuses: %+v", gotStatuses)
	}
}
