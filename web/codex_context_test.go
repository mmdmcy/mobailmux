package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCodexContext(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	const id = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	dir := filepath.Join(home, "sessions", "2026", "01", "01")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-test-"+id+".jsonl")
	data := `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":11892595,"output_tokens":23087},"last_token_usage":{"total_tokens":130207}}}}
{"type":"event_msg","payload":{"type":"token_count","info":null}}
`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	u := Usage{InputTokens: 11892595, OutputTokens: 23087}
	attachCodexContext(id, &u)
	if u.ContextTokens != 130207 || u.InputTokens != 11892595 {
		t.Fatal(u)
	}
	stale := Usage{InputTokens: u.InputTokens, OutputTokens: 23088}
	attachCodexContext(id, &stale)
	if stale.ContextTokens != 0 {
		t.Fatal(stale)
	}
}
