//go:build unix

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type healthResponse struct {
	OK            bool   `json:"ok"`
	Shell         string `json:"shell"`
	Version       string `json:"version"`
	ActiveTurns   int    `json:"active_turns"`
	ReloadPending bool   `json:"reload_pending"`
}

func reserveLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func buildTempMBXWeb(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "mbx-web")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build mbx-web failed: %v\n%s", err, out)
	}
	return binPath
}

func replaceBinaryAtomically(t *testing.T, path string) uint64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read binary: %v", err)
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, 0o755); err != nil {
		t.Fatalf("write replacement binary: %v", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("rename replacement binary: %v", err)
	}
	return fileInode(t, path)
}

func fileInode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return st.Ino
}

func procExeInode(pid int) (uint64, bool) {
	info, err := os.Stat(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Ino, true
}

func fetchHealth(baseURL string) (healthResponse, error) {
	client := &http.Client{Timeout: 500 * time.Millisecond}
	resp, err := client.Get(baseURL + "/api/health")
	if err != nil {
		return healthResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return healthResponse{}, fmt.Errorf("status %d", resp.StatusCode)
	}
	var out healthResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return healthResponse{}, err
	}
	return out, nil
}

func waitForHealth(t *testing.T, baseURL string, timeout time.Duration, pred func(healthResponse) bool) healthResponse {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last healthResponse
	var lastErr error
	for time.Now().Before(deadline) {
		h, err := fetchHealth(baseURL)
		if err == nil {
			last = h
			lastErr = nil
			if pred(h) {
				return h
			}
		} else {
			lastErr = err
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for health condition (last=%+v err=%v)", last, lastErr)
	return last
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func startMBXWebSubprocess(t *testing.T, binPath, fakeAgy string) (*exec.Cmd, *syncBuffer, string, string, string) {
	t.Helper()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	rootDir := filepath.Join(tmp, "workspace")
	tokFile := filepath.Join(tmp, "web.token")
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tok := "test-token-for-graceful-reload-012345"
	if err := os.WriteFile(tokFile, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	addr := reserveLoopbackAddr(t)
	baseURL := "http://" + addr

	cmd := exec.Command(binPath,
		"--listen", addr,
		"--token-file", tokFile,
		"--data-dir", dataDir,
		"--roots", rootDir,
		"--agy-bin", fakeAgy,
		"--codex-bin", filepath.Join(tmp, "missing-codex"),
	)
	logs := &syncBuffer{}
	cmd.Stdout = logs
	cmd.Stderr = logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start mbx-web: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		_ = cmd.Wait()
	})

	waitForHealth(t, baseURL, 5*time.Second, func(h healthResponse) bool { return h.OK })
	return cmd, logs, baseURL, tok, rootDir
}

func TestGracefulReloadWhileTurnStreaming(t *testing.T) {
	binPath := buildTempMBXWeb(t)
	oldInode := fileInode(t, binPath)

	fakeAgy := writeScript(t, t.TempDir(), "fake-agy-slow", `
if [ "$1" = "models" ]; then
  exit 0
fi
echo '{"event":"init","conversation_id":"agy-reload-1"}'
echo '{"event":"step_update","step_update":{"conversation_id":"agy-reload-1","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"hello "}}'
sleep 1.2
echo '{"event":"step_update","step_update":{"conversation_id":"agy-reload-1","step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"world","usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}'
echo '{"event":"result","result":{"conversation_id":"agy-reload-1","status":"SUCCESS","response":"hello world","usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}'
`)

	cmd, logs, baseURL, tok, rootDir := startMBXWebSubprocess(t, binPath, fakeAgy)
	pid := cmd.Process.Pid

	// Replace binary on disk while the old process is running.
	newInode := replaceBinaryAtomically(t, binPath)
	if oldInode != 0 && newInode == oldInode {
		t.Fatalf("expected replacement binary to have a new inode, both were %d", oldInode)
	}

	// Create a session.
	createBody, _ := json.Marshal(map[string]string{"harness": "agy", "cwd": rootDir})
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions", bytes.NewReader(createBody))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	var sess struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&sess); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("decode session: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || sess.ID == "" {
		t.Fatalf("unexpected create session response: status=%d id=%q", resp.StatusCode, sess.ID)
	}

	// Start a streaming turn in the background.
	type streamResult struct {
		text      string
		sawDone   bool
		cancelled bool
		sawError  bool
		err       error
	}
	firstChunkCh := make(chan struct{}, 1)
	streamDone := make(chan streamResult, 1)

	go func() {
		sendBody, _ := json.Marshal(map[string]string{"text": "say hello world"})
		sReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions/"+sess.ID+"/send", bytes.NewReader(sendBody))
		sReq.Header.Set("Authorization", "Bearer "+tok)
		sReq.Header.Set("Content-Type", "application/json")
		client := &http.Client{Timeout: 10 * time.Second}
		sResp, err := client.Do(sReq)
		if err != nil {
			streamDone <- streamResult{err: err}
			return
		}
		defer sResp.Body.Close()
		if sResp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(sResp.Body)
			streamDone <- streamResult{err: fmt.Errorf("status %d: %s", sResp.StatusCode, raw)}
			return
		}

		var res streamResult
		scanner := bufio.NewScanner(sResp.Body)
		var evName, dataLine string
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
				var payload map[string]any
				if json.Unmarshal([]byte(dataLine), &payload) == nil {
					switch evName {
					case "delta":
						if txt, ok := payload["text"].(string); ok {
							res.text += txt
							select {
							case firstChunkCh <- struct{}{}:
							default:
							}
						}
					case "error":
						res.sawError = true
					case "done":
						res.sawDone = true
						if c, ok := payload["cancelled"].(bool); ok {
							res.cancelled = c
						}
					}
				}
				evName = ""
				dataLine = ""
			}
		}
		res.err = scanner.Err()
		streamDone <- res
	}()

	// Wait until chunk 1 is actively streaming.
	select {
	case <-firstChunkCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for first SSE delta; logs:\n%s", logs.String())
	}

	hBefore := waitForHealth(t, baseURL, 2*time.Second, func(h healthResponse) bool {
		return h.ActiveTurns == 1 && !h.ReloadPending
	})
	if hBefore.ActiveTurns != 1 || hBefore.ReloadPending {
		t.Fatalf("unexpected pre-signal health: %+v", hBefore)
	}

	// Send SIGUSR1 mid-stream.
	if err := syscall.Kill(pid, syscall.SIGUSR1); err != nil {
		t.Fatalf("kill SIGUSR1: %v", err)
	}

	// Verify /api/health reports reload_pending=true and active_turns=1 while draining.
	waitForHealth(t, baseURL, 2*time.Second, func(h healthResponse) bool {
		return h.ReloadPending && h.ActiveTurns == 1
	})

	// SSE stream must finish 100% intact with no error or server_restart.
	var sr streamResult
	select {
	case sr = <-streamDone:
	case <-time.After(6 * time.Second):
		t.Fatalf("timed out waiting for SSE stream completion; logs:\n%s", logs.String())
	}
	if sr.err != nil {
		t.Fatalf("SSE stream error: %v", sr.err)
	}
	if sr.sawError || sr.cancelled || !sr.sawDone || sr.text != "hello world" {
		t.Fatalf("unexpected SSE stream result: %+v\nlogs:\n%s", sr, logs.String())
	}

	// After drain + 350ms grace, the exact same PID re-execs the new binary.
	waitForCondition(t, 5*time.Second, "re-exec log and second startup", func() bool {
		s := logs.String()
		return strings.Contains(s, fmt.Sprintf("re-executing %s in place (pid=%d)", binPath, pid)) &&
			strings.Count(s, "mbx-web listening on http://") >= 2
	})
	hAfter := waitForHealth(t, baseURL, 5*time.Second, func(h healthResponse) bool {
		return h.OK && !h.ReloadPending && h.ActiveTurns == 0
	})
	if hAfter.ReloadPending || hAfter.ActiveTurns != 0 {
		t.Fatalf("unexpected post-reload health: %+v", hAfter)
	}

	if newInode != 0 {
		if exeIno, ok := procExeInode(pid); ok && exeIno != newInode {
			t.Fatalf("expected /proc/%d/exe inode %d after re-exec, got %d", pid, newInode, exeIno)
		}
	}

	// Verify persisted transcript has the complete message and no server_restart error.
	gReq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/sessions/"+sess.ID, nil)
	gReq.Header.Set("Authorization", "Bearer "+tok)
	gResp, err := http.DefaultClient.Do(gReq)
	if err != nil {
		t.Fatalf("get session after reload: %v", err)
	}
	defer gResp.Body.Close()
	var detail struct {
		Messages []Message `json:"messages"`
	}
	if err := json.NewDecoder(gResp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode session detail: %v", err)
	}
	var sawAssistant bool
	for _, m := range detail.Messages {
		if m.Role == "error" || m.StopReason == "server_restart" {
			t.Fatalf("unexpected error/restart message persisted: %+v", detail.Messages)
		}
		if m.Role == "assistant" && m.Text == "hello world" {
			sawAssistant = true
		}
	}
	if !sawAssistant {
		t.Fatalf("expected complete assistant message after reload, got %+v", detail.Messages)
	}
}

func TestGracefulReloadWhileIdle(t *testing.T) {
	binPath := buildTempMBXWeb(t)
	fakeAgy := writeScript(t, t.TempDir(), "fake-agy-idle", `exit 0`)

	cmd, logs, baseURL, _, _ := startMBXWebSubprocess(t, binPath, fakeAgy)
	pid := cmd.Process.Pid
	newInode := replaceBinaryAtomically(t, binPath)

	if err := syscall.Kill(pid, syscall.SIGUSR1); err != nil {
		t.Fatalf("kill SIGUSR1: %v", err)
	}

	waitForCondition(t, 5*time.Second, "idle re-exec log and second startup", func() bool {
		s := logs.String()
		return strings.Contains(s, "reloading immediately (idle)") &&
			strings.Contains(s, fmt.Sprintf("re-executing %s in place (pid=%d)", binPath, pid)) &&
			strings.Count(s, "mbx-web listening on http://") >= 2
	})
	waitForHealth(t, baseURL, 5*time.Second, func(h healthResponse) bool {
		return h.OK && !h.ReloadPending && h.ActiveTurns == 0
	})
	if newInode != 0 {
		if exeIno, ok := procExeInode(pid); ok && exeIno != newInode {
			t.Fatalf("expected /proc/%d/exe inode %d after idle re-exec, got %d", pid, newInode, exeIno)
		}
	}
}

func TestGracefulReloadFollowsUpdatedSymlink(t *testing.T) {
	dir := t.TempDir()
	optV1 := filepath.Join(dir, "opt", "v1", "mbx-web")
	optV2 := filepath.Join(dir, "opt", "v2", "mbx-web")
	binLink := filepath.Join(dir, "bin", "mbx-web")
	for _, p := range []string{filepath.Dir(optV1), filepath.Dir(optV2), filepath.Dir(binLink)} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	built := buildTempMBXWeb(t)
	data, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(optV1, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(optV2, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(optV1, binLink); err != nil {
		t.Fatal(err)
	}
	v1Inode := fileInode(t, optV1)
	v2Inode := fileInode(t, optV2)
	if v1Inode == v2Inode {
		t.Fatalf("expected distinct inodes for v1 and v2 binaries")
	}

	fakeAgy := writeScript(t, dir, "fake-agy-symlink", `exit 0`)
	cmd, logs, baseURL, _, _ := startMBXWebSubprocess(t, binLink, fakeAgy)
	pid := cmd.Process.Pid

	// Simulate tool update replacing the launcher symlink with a new binary (or symlink to v2).
	tmpLink := binLink + ".new"
	if err := os.Symlink(optV2, tmpLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpLink, binLink); err != nil {
		t.Fatal(err)
	}

	if err := syscall.Kill(pid, syscall.SIGUSR1); err != nil {
		t.Fatalf("kill SIGUSR1: %v", err)
	}

	waitForCondition(t, 5*time.Second, "symlink re-exec log and second startup", func() bool {
		s := logs.String()
		return strings.Contains(s, fmt.Sprintf("re-executing %s in place (pid=%d)", binLink, pid)) &&
			strings.Count(s, "mbx-web listening on http://") >= 2
	})
	waitForHealth(t, baseURL, 5*time.Second, func(h healthResponse) bool {
		return h.OK && !h.ReloadPending && h.ActiveTurns == 0
	})
	if v2Inode != 0 {
		if exeIno, ok := procExeInode(pid); ok && exeIno != v2Inode {
			t.Fatalf("expected /proc/%d/exe inode %d (v2) after symlink reload, got %d (v1=%d)", pid, v2Inode, exeIno, v1Inode)
		}
	}
}

func TestSIGTERMOverridesPendingSIGUSR1Reload(t *testing.T) {
	binPath := buildTempMBXWeb(t)
	fakeAgy := writeScript(t, t.TempDir(), "fake-agy-block", `
if [ "$1" = "models" ]; then
  exit 0
fi
echo '{"event":"init","conversation_id":"agy-abort-1"}'
echo '{"event":"step_update","step_update":{"conversation_id":"agy-abort-1","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"working"}}'
sleep 30
`)

	cmd, logs, baseURL, tok, rootDir := startMBXWebSubprocess(t, binPath, fakeAgy)
	pid := cmd.Process.Pid

	createBody, _ := json.Marshal(map[string]string{"harness": "agy", "cwd": rootDir})
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions", bytes.NewReader(createBody))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	var sess struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&sess)
	_ = resp.Body.Close()

	go func() {
		sendBody, _ := json.Marshal(map[string]string{"text": "block"})
		sReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/sessions/"+sess.ID+"/send", bytes.NewReader(sendBody))
		sReq.Header.Set("Authorization", "Bearer "+tok)
		sReq.Header.Set("Content-Type", "application/json")
		if sResp, err := http.DefaultClient.Do(sReq); err == nil {
			_, _ = io.Copy(io.Discard, sResp.Body)
			_ = sResp.Body.Close()
		}
	}()

	waitForHealth(t, baseURL, 5*time.Second, func(h healthResponse) bool { return h.ActiveTurns == 1 })
	if err := syscall.Kill(pid, syscall.SIGUSR1); err != nil {
		t.Fatalf("kill SIGUSR1: %v", err)
	}
	waitForHealth(t, baseURL, 2*time.Second, func(h healthResponse) bool { return h.ReloadPending && h.ActiveTurns == 1 })

	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatalf("kill SIGTERM: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("expected clean exit on SIGTERM during reload drain, got %v\nlogs:\n%s", err, logs.String())
		}
	case <-time.After(6 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("process did not exit on SIGTERM during reload drain; logs:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "re-executing") {
		t.Fatalf("expected SIGTERM to abort re-exec, logs:\n%s", logs.String())
	}
}
