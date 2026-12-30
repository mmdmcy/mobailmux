package main

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Installing the user slice opts this host in, including on an in-place reload.
func workerSliceInstalled(configHome string) bool {
	if runtime.GOOS != "linux" || configHome == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(configHome, "systemd", "user", "mbxagents.slice"))
	return err == nil && info.Mode().IsRegular()
}

// A scope retains the caller's environment, working directory, pipes and PID.
// Use a random unit per turn so a delayed stop cannot affect the next turn.
func workerCommand(ctx context.Context, req RunRequest, args []string) (*exec.Cmd, string) {
	binary := req.Binary
	scope := ""
	env := filteredEnv()
	if req.Harness == "grok" {
		env = append(env, "GROK_DISABLE_AUTOUPDATER=1")
	}
	if len(req.ExtraEnv) > 0 {
		env = append(env, req.ExtraEnv...)
	}
	if req.AgentScopes {
		scope = "mbx-turn-" + newID() + ".scope"
		args = append([]string{
			"--user", "--scope", "--quiet", "--collect", "--expand-environment=no",
			"--description=Mobailmux agent", "--slice=mbxagents.slice", "--unit=" + scope,
			"-p", "CPUWeight=100", "-p", "TimeoutStopSec=3s", "-p", "KillMode=control-group",
			"--", binary,
		}, args...)
		binary = "systemd-run"
		// Avoid each concurrent test suite scheduling a full machine of jobs.
		// The shared slice budget also applies to tools ignoring these defaults.
		for _, key := range []string{"GOMAXPROCS", "CARGO_BUILD_JOBS", "RUST_TEST_THREADS"} {
			if os.Getenv(key) == "" {
				env = append(env, key+"=2")
			}
		}
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = req.Cwd
	cmd.Env = env
	return cmd, scope
}

func stopWorkerScope(unit string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", "--user", "--no-block", "stop", unit)
	cmd.Env = filteredEnv()
	if err := cmd.Run(); err != nil {
		log.Printf("stop worker scope %s: %v", unit, err)
	}
}

// TurnResources is a point-in-time measurement, never saved to chat history.
type TurnResources struct {
	CPUPercent  *float64 `json:"cpu_percent,omitempty"`
	MemoryBytes int64    `json:"memory_bytes"`
	Processes   int      `json:"processes"`
	InputWait   bool     `json:"input_wait,omitempty"`
	Isolated    bool     `json:"isolated"`
}

type TurnActivity struct {
	Phase       string         `json:"phase"`
	CurrentTool string         `json:"current_tool,omitempty"`
	StartedAt   *time.Time     `json:"started_at,omitempty"`
	ElapsedSec  int            `json:"elapsed_sec"`
	QuietSec    int            `json:"quiet_sec"`
	ToolCount   int            `json:"tool_count"`
	Resources   *TurnResources `json:"resources,omitempty"`
}

func (m *RunManager) activity(id string) *TurnActivity {
	m.mu.Lock()
	run := m.runs[id]
	m.mu.Unlock()
	if run == nil {
		return nil
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	last := run.lastProgress
	if last.IsZero() {
		last = run.started
	}
	startedAt := run.activeSince
	if startedAt.IsZero() {
		startedAt = run.started
	}
	a := &TurnActivity{
		Phase: run.phase, ToolCount: len(run.tools), Resources: run.resources,
		StartedAt: &startedAt,
		ElapsedSec: int(time.Since(run.started).Seconds()), QuietSec: int(time.Since(last).Seconds()),
	}
	// The session list needs only a name. Never include a command or tool input.
	if run.phase == "tool" {
		for i := len(run.tools) - 1; i >= 0; i-- {
			if !isTerminalToolStatus(run.tools[i].Status) {
				a.CurrentTool = truncateText(strings.TrimSpace(run.tools[i].Name), 48)
				break
			}
		}
	}
	return a
}

// Sample away from HTTP handlers and outside locks. Readers share one immutable
// snapshot per turn, regardless of how many clients are polling the list.
func (r *ActiveRun) monitor(ctx context.Context, pid int, scope string) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	var prev *turnSample
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			next, stats := sampleTurn(pid, scope, prev)
			prev = next
			r.mu.Lock()
			r.resources = stats
			r.mu.Unlock()
		}
	}
}
