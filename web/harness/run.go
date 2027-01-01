package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// TurnRequest configures one CLI turn against agy, codex, or grok.
type TurnRequest struct {
	Backend         string // "agy" | "codex" | "grok"
	Bin             string
	Cwd             string
	Prompt          string
	Model           string
	Effort          string
	ResumeID        string
	Env             []string
	ImagePaths      []string
	ExtraArgs       []string
	NoServer        bool // agy: pass --no-server
	SkipPermissions bool // agy: pass --dangerously-skip-permissions
	AlwaysApprove   bool // grok: pass --always-approve
}

// BuildAgyArgs builds CLI flags for `agy` stream-json turns.
func BuildAgyArgs(req TurnRequest) []string {
	var args []string
	if req.NoServer {
		args = append(args, "--no-server")
	}
	args = append(args, "--output-format", "stream-json")
	if req.SkipPermissions {
		args = append(args, "--dangerously-skip-permissions")
	}
	if model := strings.TrimSpace(req.Model); IsSafeModelID(model) {
		args = append(args, "--model", model)
	}
	if req.ResumeID != "" {
		args = append(args, "--resume", req.ResumeID)
	}
	if len(req.ExtraArgs) > 0 {
		args = append(args, req.ExtraArgs...)
	}
	args = append(args, "-p", req.Prompt)
	return args
}

// BuildGrokArgs builds CLI flags for `grok` streaming-json turns (prompt on stdin).
func BuildGrokArgs(req TurnRequest) []string {
	args := []string{"--output-format", "streaming-json", "--cwd", req.Cwd}
	if req.AlwaysApprove {
		args = append(args, "--always-approve")
	}
	if model := strings.TrimSpace(req.Model); IsSafeModelID(model) {
		args = append(args, "--model", model)
	}
	if effort := strings.TrimSpace(req.Effort); IsSafeEffortID(effort) {
		args = append(args, "--effort", effort)
	}
	if req.ResumeID != "" {
		args = append(args, "--resume", req.ResumeID)
	}
	if len(req.ExtraArgs) > 0 {
		args = append(args, req.ExtraArgs...)
	}
	args = append(args, "-p")
	return args
}

// BuildCodexArgs builds CLI flags for `codex exec` / `codex exec resume` (prompt on stdin).
func BuildCodexArgs(req TurnRequest, lastMsgPath string) []string {
	var args []string
	if req.ResumeID != "" {
		args = append(args, "exec", "resume", "--json", "--skip-git-repo-check")
	} else {
		args = append(args, "exec", "--json", "-C", req.Cwd, "--skip-git-repo-check")
	}
	if lastMsgPath != "" {
		args = append(args, "--output-last-message", lastMsgPath)
	}
	if model := strings.TrimSpace(req.Model); IsSafeModelID(model) {
		args = append(args, "--model", model)
	}
	if effort := strings.TrimSpace(req.Effort); IsSafeEffortID(effort) {
		args = append(args, "-c", "model_reasoning_effort="+effort)
	}
	for _, img := range req.ImagePaths {
		args = append(args, "-i", img)
	}
	if len(req.ExtraArgs) > 0 {
		args = append(args, req.ExtraArgs...)
	}
	args = append(args, "--")
	if req.ResumeID != "" {
		args = append(args, req.ResumeID)
	}
	args = append(args, "-")
	return args
}

// ParseAgyErrorField extracts a readable error message from an agy JSON error field.
func ParseAgyErrorField(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var asString string
	if err := json.Unmarshal(trimmed, &asString); err == nil {
		return strings.TrimSpace(asString)
	}
	var asObj struct {
		Message string `json:"message"`
		Error   string `json:"error"`
		Detail  string `json:"detail"`
	}
	if err := json.Unmarshal(trimmed, &asObj); err == nil {
		switch {
		case strings.TrimSpace(asObj.Message) != "":
			return strings.TrimSpace(asObj.Message)
		case strings.TrimSpace(asObj.Error) != "":
			return strings.TrimSpace(asObj.Error)
		case strings.TrimSpace(asObj.Detail) != "":
			return strings.TrimSpace(asObj.Detail)
		}
	}
	return string(trimmed)
}

// IsNonFatalCodexNotice reports whether a Codex error event is a benign resume notice.
func IsNonFatalCodexNotice(msg string) bool {
	return strings.HasPrefix(msg, "This session was recorded with model ") &&
		strings.Contains(msg, "is resuming with")
}

// ParseAgyDelta parses one NDJSON line from `agy --output-format stream-json`.
func ParseAgyDelta(line string, sawDelta bool) (convID, delta, errMsg string) {
	var env struct {
		Event          string          `json:"event"`
		ConversationID string          `json:"conversation_id"`
		Error          json.RawMessage `json:"error"`
		StepUpdate     struct {
			ConversationID string          `json:"conversation_id"`
			TextDelta      string          `json:"text_delta"`
			Error          json.RawMessage `json:"error"`
		} `json:"step_update"`
		Result struct {
			ConversationID string          `json:"conversation_id"`
			Status         string          `json:"status"`
			Response       string          `json:"response"`
			Error          json.RawMessage `json:"error"`
		} `json:"result"`
	}
	if json.Unmarshal([]byte(line), &env) != nil {
		return "", "", ""
	}
	switch env.Event {
	case "init":
		return env.ConversationID, "", ""
	case "step_update":
		return env.StepUpdate.ConversationID, env.StepUpdate.TextDelta, ""
	case "result":
		id := env.Result.ConversationID
		if !sawDelta && env.Result.Response != "" && (env.Result.Status == "" || strings.EqualFold(env.Result.Status, "SUCCESS")) {
			return id, env.Result.Response, ""
		}
		if env.Result.Status != "" && !strings.EqualFold(env.Result.Status, "SUCCESS") {
			msg := ParseAgyErrorField(env.Result.Error)
			if msg == "" {
				msg = "agy ended with status " + env.Result.Status
			}
			return id, "", msg
		}
		return id, "", ""
	case "error":
		msg := ParseAgyErrorField(env.Error)
		if msg == "" {
			msg = "agy returned an error"
		}
		return env.ConversationID, "", msg
	}
	return "", "", ""
}

// ParseCodexDelta parses one NDJSON line from `codex exec --json`.
func ParseCodexDelta(line string) (threadID, delta, errMsg string) {
	var env struct {
		Type     string `json:"type"`
		ThreadID string `json:"thread_id"`
		Message  string `json:"message"`
		Error    struct {
			Message string `json:"message"`
		} `json:"error"`
		Item struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"item"`
	}
	if json.Unmarshal([]byte(line), &env) != nil {
		return "", "", ""
	}
	switch env.Type {
	case "thread.started":
		return env.ThreadID, "", ""
	case "item.completed":
		if env.Item.Type == "agent_message" && env.Item.Text != "" {
			return "", env.Item.Text, ""
		}
	case "error":
		msg := strings.TrimSpace(env.Message)
		if msg == "" {
			msg = strings.TrimSpace(env.Error.Message)
		}
		if IsNonFatalCodexNotice(msg) {
			return "", "", ""
		}
		return "", "", msg
	case "turn.failed":
		msg := strings.TrimSpace(env.Error.Message)
		if msg == "" {
			msg = "codex turn failed"
		}
		return "", "", msg
	}
	return "", "", ""
}

// ParseGrokDelta parses one NDJSON line from `grok --output-format streaming-json`.
func ParseGrokDelta(line string) (sessionID, delta, errMsg string) {
	var env struct {
		Type       string `json:"type"`
		Data       string `json:"data"`
		Text       string `json:"text"`
		SessionID  string `json:"sessionId"`
		SessionID2 string `json:"session_id"`
		StopReason string `json:"stopReason"`
		Message    string `json:"message"`
		Error      string `json:"error"`
	}
	if json.Unmarshal([]byte(line), &env) != nil {
		return "", "", ""
	}
	switch env.Type {
	case "text":
		return "", env.Data, ""
	case "end":
		sid := strings.TrimSpace(env.SessionID)
		if sid == "" {
			sid = strings.TrimSpace(env.SessionID2)
		}
		if msg := strings.TrimSpace(env.Error); msg != "" {
			return sid, "", msg
		}
		if sr := strings.ToLower(strings.TrimSpace(env.StopReason)); sr != "" && sr != "end_turn" {
			return sid, "", "grok stopped early: " + sr
		}
		return sid, "", ""
	case "error":
		msg := strings.TrimSpace(env.Message)
		if msg == "" {
			msg = strings.TrimSpace(env.Error)
		}
		return "", env.Text, msg
	}
	return "", "", ""
}

type cappedWriter struct {
	w   *bytes.Buffer
	max int
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	rem := c.max - c.w.Len()
	if rem > 0 {
		if len(p) > rem {
			c.w.Write(p[:rem])
		} else {
			c.w.Write(p)
		}
	}
	return len(p), nil
}

// RunTextTurn runs one headless CLI turn with process-group cleanup, streams text
// deltas to onDelta, and returns the external conversation/thread/session ID.
func RunTextTurn(ctx context.Context, req TurnRequest, onDelta func(string)) (string, error) {
	var (
		args        []string
		stdinPrompt string
		lastMsgFile string
	)
	switch req.Backend {
	case "agy":
		args = BuildAgyArgs(req)
	case "codex":
		if f, err := os.CreateTemp("", "aiview-codex-*.txt"); err == nil {
			lastMsgFile = f.Name()
			_ = f.Close()
			defer os.Remove(lastMsgFile)
		}
		args = BuildCodexArgs(req, lastMsgFile)
		stdinPrompt = req.Prompt
	case "grok":
		args = BuildGrokArgs(req)
		stdinPrompt = req.Prompt
	default:
		return "", fmt.Errorf("unknown cli backend %q", req.Backend)
	}

	cmd := exec.Command(req.Bin, args...)
	if req.Cwd != "" {
		cmd.Dir = req.Cwd
	}
	if len(req.Env) > 0 {
		cmd.Env = req.Env
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if stdinPrompt != "" {
		cmd.Stdin = strings.NewReader(stdinPrompt + "\n")
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &cappedWriter{w: &stderrBuf, max: 8192}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start %s: %w", req.Backend, err)
	}

	pgid := cmd.Process.Pid
	doneWait := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = syscall.Kill(-pgid, syscall.SIGTERM)
			select {
			case <-doneWait:
			case <-time.After(3 * time.Second):
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		case <-doneWait:
		}
	}()

	var (
		capturedID string
		sawDelta   bool
		streamErr  string
	)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var id, delta, errMsg string
		switch req.Backend {
		case "agy":
			id, delta, errMsg = ParseAgyDelta(line, sawDelta)
		case "codex":
			id, delta, errMsg = ParseCodexDelta(line)
		case "grok":
			id, delta, errMsg = ParseGrokDelta(line)
		}
		if id != "" {
			capturedID = id
		}
		if delta != "" {
			sawDelta = true
			if onDelta != nil {
				onDelta(delta)
			}
		}
		if errMsg != "" {
			streamErr = errMsg
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	close(doneWait)

	if ctx.Err() != nil {
		return capturedID, ctx.Err()
	}
	if req.Backend == "codex" && !sawDelta && lastMsgFile != "" {
		if raw, err := os.ReadFile(lastMsgFile); err == nil {
			if fallback := strings.TrimSpace(string(raw)); fallback != "" {
				sawDelta = true
				if onDelta != nil {
					onDelta(fallback)
				}
			}
		}
	}
	if streamErr != "" && !sawDelta {
		return capturedID, errors.New(streamErr)
	}
	if waitErr != nil && !sawDelta {
		msg := strings.TrimSpace(stderrBuf.String())
		if msg == "" {
			msg = waitErr.Error()
		}
		return capturedID, errors.New(msg)
	}
	if scanErr != nil && !sawDelta {
		return capturedID, scanErr
	}
	if !sawDelta {
		return capturedID, fmt.Errorf("%s finished without a response", req.Backend)
	}
	return capturedID, nil
}

// SanitizeImagePaths resolves candidate image paths via EvalSymlinks, keeping
// only existing regular raster image files strictly inside cwd (up to max).
func SanitizeImagePaths(cwd string, paths []string, max int) []string {
	if len(paths) == 0 || strings.TrimSpace(cwd) == "" {
		return nil
	}
	if max <= 0 {
		max = 8
	}
	cwdReal, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil
	}
	cwdReal = filepath.Clean(cwdReal)
	var out []string
	seen := make(map[string]bool, len(paths))
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwdReal, p)
		}
		realPath, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		realPath = filepath.Clean(realPath)
		if !strings.HasPrefix(realPath, cwdReal+string(filepath.Separator)) {
			continue
		}
		info, err := os.Stat(realPath)
		if err != nil || info.IsDir() {
			continue
		}
		switch strings.ToLower(filepath.Ext(realPath)) {
		case ".jpg", ".jpeg", ".png", ".webp", ".gif":
		default:
			continue
		}
		if seen[realPath] {
			continue
		}
		seen[realPath] = true
		out = append(out, realPath)
		if len(out) >= max {
			break
		}
	}
	return out
}
