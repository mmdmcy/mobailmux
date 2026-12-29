package main

import (
	"fmt"
	"testing"
)

func TestRecoverFinalReply(t *testing.T) {
	for _, h := range []string{"agy", "codex"} {
		for _, tc := range []struct {
			name, progress, final, want string
			fail                        bool
		}{
			{"progress", "Checking", "Ready", "Checking\n\nReady", false},
			{"partial", "Rea", "Ready", "Ready", false},
			{"duplicate", "Ready", "Ready", "Ready", false},
			{"suffix", "Not ready", "ready", "Not ready\n\nready", false},
			{"failure", "Checking", "Ready", "Checking", true},
		} {
			t.Run(h+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				script := fmt.Sprintf(`
echo '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":"%s"}}'
echo '{"event":"result","result":{"status":"%s","response":"%s"}}'
`, tc.progress, map[bool]string{true: "FAILED", false: "SUCCESS"}[tc.fail], tc.final)
				if h == "codex" {
					script = fmt.Sprintf(`
while [ "$#" -gt 0 ]; do
 if [ "$1" = "--output-last-message" ]; then printf '%%s' '%s' > "$2"; break; fi
 shift
done
echo '{"type":"item.completed","item":{"type":"agent_message","text":"%s"}}'
exit %d
`, tc.final, tc.progress, map[bool]int{true: 1, false: 0}[tc.fail])
				}
				bin := writeScript(t, dir, "provider", script)
				var text string
				var failed bool
				executeTurn(t.Context(), newActiveRun(func() {}), RunRequest{SessionID: "sample", Harness: h, Binary: bin, Cwd: dir, Prompt: "test"}, func(e StreamEvent) {
					if e.Type == "delta" {
						text += e.Text
					}
					if e.Type == "error" {
						failed = true
					}
				})
				if text != tc.want || failed != tc.fail {
					t.Fatalf("text=%q failed=%t", text, failed)
				}
			})
		}
	}
}

func TestAgyTerminalSnapshot(t *testing.T) {
	for _, tc := range []struct{ name, extra, want string }{
		{"abnormal exit", "exit 1", "Checking\n\nRea"},
		{"tool then partial", "", "Checking\n\nReady"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := writeScript(t, dir, "provider", `
echo '{"event":"step_update","step_update":{"text_delta":"Checking"}}'
echo '{"event":"step_update","step_update":{"step_type":"tool","tool_name":"run_command","step_index":1}}'
echo '{"event":"step_update","step_update":{"text_delta":"Rea"}}'
echo '{"event":"result","result":{"status":"SUCCESS","response":"Ready"}}'
`+tc.extra)
			run := newActiveRun(func() {})
			executeTurn(t.Context(), run, RunRequest{SessionID: "sample", Harness: "agy", Binary: bin, Cwd: dir, Prompt: "test"}, run.recordEvent)
			text, _, _, _ := run.finalize(false)
			if text != tc.want {
				t.Fatalf("text=%q want %q", text, tc.want)
			}
		})
	}
}
