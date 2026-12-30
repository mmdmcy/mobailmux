package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestTurnSamples(t *testing.T) {
	root := t.TempDir()
	write := func(name, value string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	sample := func(sec int, prev *turnSample) (*turnSample, *TurnResources) {
		return sampleLinuxTurn(root, root, 21, "turn.scope", prev, now.Add(time.Duration(sec)*time.Second))
	}
	if _, got := sample(0, nil); got != nil {
		t.Fatalf("missing process: %+v", got)
	}
	write("21/stat", "21 (a ) b) S 1 0 0 0 0 0 0 0 0 0 40 10 5 5 0 0 0 0 5 0 100")
	write("21/task/21/children", "22 23")
	write("22/stat", "22 (child) S 21 0 0 0 0 0 0 0 0 0 80 20 0 0 0 0 0 0 6 0 123")
	write("22/task/24/syscall", fmt.Sprintf("%d 0x7 0x0", syscall.SYS_READ))
	write("22/task/24/fd/0", "")
	if err := os.Symlink("/dev/tty", filepath.Join(root, "22/task/24/fd/7")); err != nil {
		t.Fatal(err)
	}
	write("21/cgroup", "0::/shared.scope\n")
	s, got := sample(0, nil)
	if got == nil || got.Isolated || got.Processes != 2 || got.MemoryBytes != 223*int64(os.Getpagesize()) || got.CPUPercent != nil || got.InputWait || s.cpuUsec != 1600000 {
		t.Fatalf("tree: %+v %+v", s, got)
	}
	s, got = sample(10, s)
	if got.InputWait {
		t.Fatal("premature warning")
	}
	s, got = sample(15, s)
	if !got.InputWait {
		t.Fatal("missing tty warning")
	}
	write("22/task/24/syscall", fmt.Sprintf("%d 0x0", syscall.SYS_READ))
	s, got = sample(18, s)
	if got.InputWait {
		t.Fatal("retained warning for read from a different fd")
	}
	write("22/task/24/syscall", "running")
	write("22/task/24/wchan", "poll_schedule_timeout.constprop.0")
	s, _ = sample(21, s)
	s, got = sample(36, s)
	if !got.InputWait {
		t.Fatal("missing poll warning")
	}
	write("22/task/24/wchan", "futex_do_wait")
	write("21/cgroup", "0::/slice/turn.scope\n")
	write("slice/turn.scope/memory.current", "1050624\n")
	write("slice/turn.scope/cpu.stat", "usage_usec 4000000\nuser_usec 12345")
	write("slice/turn.scope/cgroup.procs", "21\n22\n")
	s, got = sample(39, s)
	if !got.Isolated || got.CPUPercent != nil || got.MemoryBytes != 1050624 || got.Processes != 2 || got.InputWait {
		t.Fatalf("scope change: %+v", got)
	}
	// Non-terminal wchan (e.g. pipe_read) must short-circuit before inspecting syscall.
	write("22/task/24/wchan", "pipe_read")
	write("22/task/24/syscall", fmt.Sprintf("%d 0x7 0x0", syscall.SYS_READ))
	if terminalReader(filepath.Join(root, "22/task/24")) {
		t.Fatal("pipe_read wchan should skip syscall/tty inspection")
	}
	write("22/task/24/wchan", "wait_woken")
	if !terminalReader(filepath.Join(root, "22/task/24")) {
		t.Fatal("wait_woken wchan with tty read syscall should detect terminal wait")
	}
	write("22/task/24/wchan", "futex_do_wait")
	write("slice/turn.scope/cpu.stat", "usage_usec 8500000\n")
	_, got = sample(42, s)
	if got.CPUPercent == nil || *got.CPUPercent != 150 {
		t.Fatalf("scope CPU: %+v", got)
	}
}

// A private pseudoterminal simulates an agent command waiting for a prompt.
// No test touches the developer's terminal or reads any user input.
func TestTurnTerminalWait(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 unavailable")
	}
	cmd := exec.Command(python, "-I", "-c", `
import os, pty
master, slave = pty.openpty()
os.read(slave, 1)
`)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill()
		cmd.Wait()
	}()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		s, _ := sampleTurn(cmd.Process.Pid, "", nil)
		if s != nil && len(s.readers) > 0 {
			for k, since := range s.readers {
				s.readers[k] = since.Add(-16 * time.Second)
			}
			_, got := sampleTurn(cmd.Process.Pid, "", s)
			if got != nil && got.InputWait {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("blocked terminal read was not detected")
}
