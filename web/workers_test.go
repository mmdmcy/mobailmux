package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestWorkerDefaults(t *testing.T) {
	dir := t.TempDir()
	if workerSliceInstalled(dir) || workerSliceInstalled("") {
		t.Fatal("enabled without an installed slice")
	}
	user := filepath.Join(dir, "systemd", "user")
	if err := os.MkdirAll(user, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(user, "mbxagents.slice"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if workerSliceInstalled(dir) != (runtime.GOOS == "linux") {
		t.Fatal("unexpected scope default")
	}
	t.Setenv("CARGO_BUILD_JOBS", "1")
	t.Setenv("RUST_TEST_THREADS", "")
	req := RunRequest{Binary: "/bin/echo", Cwd: dir}
	args := []string{"--model", "example", "-p", "$USER"}
	plain, scope := workerCommand(t.Context(), req, args)
	if scope != "" || plain.Args[0] != req.Binary || len(plain.Args) != 5 {
		t.Fatal("unconfigured launch changed")
	}
	req.AgentScopes = true
	cmd, scope := workerCommand(t.Context(), req, args)
	_, second := workerCommand(t.Context(), req, args)
	if scope == "" || scope == second || !strings.HasSuffix(strings.Join(cmd.Args, " "), "-- /bin/echo --model example -p $USER") {
		t.Fatal("turn scope or arguments not isolated")
	}
	env := strings.Join(cmd.Env, "\n")
	if !strings.Contains(env, "CARGO_BUILD_JOBS=1") || strings.Contains(env, "CARGO_BUILD_JOBS=2") || !strings.Contains(env, "RUST_TEST_THREADS=2") {
		t.Fatal("build defaults failed to respect explicit settings")
	}
}

func TestTurnActivityInList(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, _, token, root, _ := newTestServer(t, "/bin/true", "/bin/true")
	sess, err := srv.sessions.create("agy", root, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	run, err := srv.runs.start(sess.ID, func() {})
	if err != nil {
		t.Fatal(err)
	}
	run.started = time.Now().Add(-time.Minute)
	run.recordEvent(StreamEvent{Type: "tool", Tool: &ToolEntry{ID: "first", Name: "Build", Input: "private target", Status: "running"}})
	run.resources = &TurnResources{MemoryBytes: 1234, Processes: 3, InputWait: true}
	res := authedRequest(t, srv, token, http.MethodGet, "/api/sessions", nil)
	srv.runs.finish(sess.ID, run)
	var data struct {
		Sessions []Session `json:"sessions"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &data); err != nil || len(data.Sessions) != 1 || strings.Contains(res.Body.String(), "private target") {
		t.Fatalf("invalid session list %s", res.Body)
	}
	a := data.Sessions[0].Activity
	if a == nil || a.Phase != "tool" || a.CurrentTool != "Build" || a.ToolCount != 1 || a.ElapsedSec < 60 || a.QuietSec >= 60 || a.Resources == nil || !a.Resources.InputWait || a.Resources.MemoryBytes != 1234 {
		t.Fatalf("activity: %+v", a)
	}
	if srv.runs.activity(sess.ID) != nil || srv.sessions.list()[0].Activity != nil {
		t.Fatal("stale activity after turn")
	}
}

// MBX_SCOPE_TEST=1 requires a Linux user manager and systemd-run with
// --expand-environment=no. Exercise a real detached child, not a live agent.
func TestWorkerScopeCancellation(t *testing.T) {
	if os.Getenv("MBX_SCOPE_TEST") != "1" || runtime.GOOS != "linux" {
		t.Skip("opt-in systemd scope test")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	rm := newRunManager()
	start := func(id string) <-chan struct{} {
		dir := t.TempDir()
		bin := writeScript(t, dir, "agent", `set -eu
for arg; do last="$arg"; done
[ "$last" = '$USER' ] || exit 11
echo '{"event":"init","conversation_id":"worker"}'
setsid sh -c 'echo ready > child; exec sleep 15' &
wait`)
		runCtx, stop := context.WithCancel(ctx)
		run, err := rm.start(id, stop)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			defer stop()
			defer rm.finish(id, run)
			executeTurn(runCtx, run, RunRequest{AgentScopes: true, Harness: "agy", Binary: bin, Cwd: dir, Prompt: "$USER"}, func(ev StreamEvent) {
				if ev.Type == "error" {
					t.Errorf("worker: %s", ev.Error)
				}
			})
		}()
		t.Cleanup(func() { rm.cancel(id); <-run.done })
		for {
			if _, err := os.Stat(filepath.Join(dir, "child")); err == nil {
				break
			}
			select {
			case <-run.done:
				t.Fatal("worker exited early")
			case <-ctx.Done():
				t.Fatal("worker launch timeout")
			case <-time.After(25 * time.Millisecond):
			}
		}
		run.mu.Lock()
		unit := run.scope
		run.mu.Unlock()
		desc, err := exec.CommandContext(ctx, "systemctl", "--user", "show", unit, "-p", "Description", "--value").Output()
		if err != nil || strings.TrimSpace(string(desc)) != "Mobailmux agent" {
			t.Fatal("unsafe unit description")
		}
		return run.done
	}
	a, b := start("a"), start("b")
	for {
		r := rm.activity("a")
		if r != nil && r.Resources != nil && r.Resources.CPUPercent != nil && r.Resources.Isolated && r.Resources.Processes >= 2 {
			break
		}
		select {
		case <-a:
			t.Fatal("no worker samples")
		case <-ctx.Done():
			t.Fatal("metrics timeout")
		case <-time.After(100 * time.Millisecond):
		}
	}
	rm.cancel("a")
	select {
	case <-a:
	case <-time.After(5 * time.Second):
		t.Fatal("detached child held stream open")
	}
	select {
	case <-b:
		t.Fatal("stopped the other turn")
	default:
	}
	rm.cancel("b")
	select {
	case <-b:
	case <-time.After(5 * time.Second):
		t.Fatal("second stop timed out")
	}
}
