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
