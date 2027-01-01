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

// StatusEvent describes a live tool call or reasoning activity emitted by a
// local CLI harness while a turn is running.
type StatusEvent struct {
	Kind   string `json:"kind"`            // "tool" | "thinking"
	Name   string `json:"name,omitempty"`  // tool name, e.g. "read_file", "shell"
	Detail string `json:"detail"`          // short human-readable activity label
	State  string `json:"state,omitempty"` // "running" | "done" | "error"
}

// TurnCallbacks receives streaming text deltas and optional live status events
// during a CLI turn.
type TurnCallbacks struct {
	OnDelta  func(string)
	OnStatus func(StatusEvent)
}

func rawOrString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return s
	}
	return string(trimmed)
}

func unquoteToolValue(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		var unq string
		if err := json.Unmarshal([]byte(s), &unq); err == nil {
			return strings.TrimSpace(unq)
		}
		return strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return strings.TrimSpace(string(r[:max-1])) + "…"
}

func firstLineTitle(s string, max int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return truncateRunes(strings.Join(strings.Fields(s), " "), max)
}

// ExtractToolTargetHint pulls a concise target label (summary, basename,
// command, or query) from a raw JSON or plain-text tool input string.
func ExtractToolTargetHint(input string) string {
	s := strings.TrimSpace(input)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(s), &obj); err == nil {
			for _, k := range []string{"toolSummary", "summary"} {
				if v, ok := obj[k].(string); ok {
					if u := unquoteToolValue(v); u != "" {
						return truncateRunes(u, 44)
					}
				}
			}
			for _, k := range []string{"Path", "path", "file_path", "target_file", "TargetFile", "target_directory", "relative_workspace_path", "DirectoryPath", "SearchPath"} {
				if v, ok := obj[k].(string); ok {
					if u := unquoteToolValue(v); u != "" {
						clean := strings.TrimRight(u, "/")
						if idx := strings.LastIndex(clean, "/"); idx >= 0 && idx+1 < len(clean) {
							clean = clean[idx+1:]
						}
						return truncateRunes(clean, 40)
					}
				}
			}
			for _, k := range []string{"CommandLine", "command", "cmd", "Query", "query", "Pattern", "pattern"} {
				if v, ok := obj[k].(string); ok {
					if u := unquoteToolValue(v); u != "" {
						return firstLineTitle(u, 44)
					}
				}
			}
		}
		return ""
	}
	return firstLineTitle(s, 44)
}

// FormatToolDisplay builds a concise "<name> · <hint>" activity label for UIs.
func FormatToolDisplay(name, input string) string {
	name = strings.TrimSpace(name)
	hint := ExtractToolTargetHint(input)
	if name == "" {
		return hint
	}
	if hint == "" {
		return name
	}
	return name + " · " + hint
}

func normalizeToolState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "in_progress", "pending", "running", "started", "updated":
		return "running"
	case "completed", "done", "success":
		return "done"
	case "failed", "error", "cancelled", "canceled":
		return "error"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// ParseAgyEvent parses one NDJSON line from `agy --output-format stream-json`,
// returning conversation ID, text delta, fatal error, and optional live tool/thinking status.
func ParseAgyEvent(line string, sawDelta bool) (convID, delta, errMsg string, status *StatusEvent) {
	var env struct {
		Event          string          `json:"event"`
		ConversationID string          `json:"conversation_id"`
		Error          json.RawMessage `json:"error"`
		StepUpdate     struct {
			ConversationID string          `json:"conversation_id"`
			State          string          `json:"state"`
			StepType       string          `json:"step_type"`
			TextDelta      string          `json:"text_delta"`
			ThinkingDelta  string          `json:"thinking_delta"`
			Thinking       string          `json:"thinking"`
			ToolName       string          `json:"tool_name"`
			Name           string          `json:"name"`
			Args           json.RawMessage `json:"args"`
			Input          json.RawMessage `json:"input"`
			Error          json.RawMessage `json:"error"`
			ToolInfo       *struct {
				Name       string          `json:"name"`
				Parameters json.RawMessage `json:"parameters"`
				Error      json.RawMessage `json:"error"`
			} `json:"tool_info"`
			SubagentInfo *struct {
				Subagents []struct {
					TypeName string `json:"type_name"`
					Role     string `json:"role"`
				} `json:"subagents"`
			} `json:"subagent_info"`
		} `json:"step_update"`
		Result struct {
			ConversationID string          `json:"conversation_id"`
			Status         string          `json:"status"`
			Response       string          `json:"response"`
			Error          json.RawMessage `json:"error"`
		} `json:"result"`
	}
	if json.Unmarshal([]byte(line), &env) != nil {
		return "", "", "", nil
	}
	switch env.Event {
	case "init":
		return env.ConversationID, "", "", nil
	case "step_update":
		su := env.StepUpdate
		toolName := strings.TrimSpace(su.ToolName)
		if toolName == "" {
			toolName = strings.TrimSpace(su.Name)
		}
		if toolName == "" && su.ToolInfo != nil {
			toolName = strings.TrimSpace(su.ToolInfo.Name)
		}
		if toolName == "" && su.SubagentInfo != nil && len(su.SubagentInfo.Subagents) > 0 {
			toolName = "invoke_subagent"
		}
		isTool := toolName != "" || su.ToolInfo != nil || (su.SubagentInfo != nil && len(su.SubagentInfo.Subagents) > 0) || strings.Contains(strings.ToLower(su.StepType), "tool")
		if isTool {
			if toolName == "" {
				toolName = strings.TrimSpace(su.StepType)
			}
			inStr := rawOrString(su.Args)
			if inStr == "" {
				inStr = rawOrString(su.Input)
			}
			if inStr == "" && su.ToolInfo != nil {
				inStr = rawOrString(su.ToolInfo.Parameters)
			}
			if inStr == "" && su.SubagentInfo != nil && len(su.SubagentInfo.Subagents) > 0 {
				var roles []string
				for _, sa := range su.SubagentInfo.Subagents {
					lbl := strings.TrimSpace(sa.Role)
					if lbl == "" {
						lbl = strings.TrimSpace(sa.TypeName)
					}
					if lbl != "" {
						roles = append(roles, lbl)
					}
				}
				inStr = strings.Join(roles, ", ")
			}
			state := normalizeToolState(su.State)
			if ParseAgyErrorField(su.Error) != "" || (su.ToolInfo != nil && ParseAgyErrorField(su.ToolInfo.Error) != "") {
				state = "error"
			}
			if detail := FormatToolDisplay(toolName, inStr); detail != "" {
				status = &StatusEvent{Kind: "tool", Name: toolName, Detail: detail, State: state}
			}
		} else if su.TextDelta == "" && (su.ThinkingDelta != "" || su.Thinking != "") {
			status = &StatusEvent{Kind: "thinking", Detail: "Thinking", State: "running"}
		}
		return su.ConversationID, su.TextDelta, "", status
	case "result":
		id := env.Result.ConversationID
		if !sawDelta && env.Result.Response != "" && (env.Result.Status == "" || strings.EqualFold(env.Result.Status, "SUCCESS")) {
			return id, env.Result.Response, "", nil
		}
		if env.Result.Status != "" && !strings.EqualFold(env.Result.Status, "SUCCESS") {
			msg := ParseAgyErrorField(env.Result.Error)
			if msg == "" {
				msg = "agy ended with status " + env.Result.Status
			}
			return id, "", msg, nil
		}
		return id, "", "", nil
	case "error":
		msg := ParseAgyErrorField(env.Error)
		if msg == "" {
			msg = "agy returned an error"
		}
		return env.ConversationID, "", msg, nil
	}
	return "", "", "", nil
}

// ParseAgyDelta parses one NDJSON line from `agy --output-format stream-json`.
func ParseAgyDelta(line string, sawDelta bool) (convID, delta, errMsg string) {
	convID, delta, errMsg, _ = ParseAgyEvent(line, sawDelta)
	return convID, delta, errMsg
}

// ParseCodexEvent parses one NDJSON line from `codex exec --json`,
// returning thread ID, text delta, fatal error, and optional live tool/thinking status.
func ParseCodexEvent(line string) (threadID, delta, errMsg string, status *StatusEvent) {
	var env struct {
		Type     string `json:"type"`
		ThreadID string `json:"thread_id"`
		Message  string `json:"message"`
		Error    struct {
			Message string `json:"message"`
		} `json:"error"`
		Item struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			Command   string          `json:"command"`
			Status    string          `json:"status"`
			Server    string          `json:"server"`
			Tool      string          `json:"tool"`
			Arguments json.RawMessage `json:"arguments"`
			Query     string          `json:"query"`
			Changes   json.RawMessage `json:"changes"`
		} `json:"item"`
	}
	if json.Unmarshal([]byte(line), &env) != nil {
		return "", "", "", nil
	}
	switch env.Type {
	case "thread.started":
		return env.ThreadID, "", "", nil
	case "item.started", "item.updated", "item.completed":
		it := env.Item
		state := normalizeToolState(strings.TrimPrefix(env.Type, "item."))
		if it.Status != "" {
			state = normalizeToolState(it.Status)
		}
		switch it.Type {
		case "agent_message":
			if env.Type == "item.completed" && it.Text != "" {
				return "", it.Text, "", nil
			}
		case "reasoning":
			return "", "", "", &StatusEvent{Kind: "thinking", Detail: "Thinking", State: state}
		case "command_execution":
			return "", "", "", &StatusEvent{
				Kind:   "tool",
				Name:   "shell",
				Detail: FormatToolDisplay("shell", it.Command),
				State:  state,
			}
		case "mcp_tool_call":
			name := strings.Trim(it.Server+"/"+it.Tool, "/")
			if name == "" {
				name = "mcp"
			}
			return "", "", "", &StatusEvent{
				Kind:   "tool",
				Name:   name,
				Detail: FormatToolDisplay(name, rawOrString(it.Arguments)),
				State:  state,
			}
		case "file_change":
			return "", "", "", &StatusEvent{
				Kind:   "tool",
				Name:   "file_change",
				Detail: FormatToolDisplay("file_change", rawOrString(it.Changes)),
				State:  state,
			}
		case "web_search":
			return "", "", "", &StatusEvent{
				Kind:   "tool",
				Name:   "web_search",
				Detail: FormatToolDisplay("web_search", it.Query),
				State:  state,
			}
		}
	case "error":
		msg := strings.TrimSpace(env.Message)
		if msg == "" {
			msg = strings.TrimSpace(env.Error.Message)
		}
		if IsNonFatalCodexNotice(msg) {
			return "", "", "", nil
		}
		return "", "", msg, nil
	case "turn.failed":
		msg := strings.TrimSpace(env.Error.Message)
		if msg == "" {
			msg = "codex turn failed"
		}
		return "", "", msg, nil
	}
	return "", "", "", nil
}

// ParseCodexDelta parses one NDJSON line from `codex exec --json`.
func ParseCodexDelta(line string) (threadID, delta, errMsg string) {
	threadID, delta, errMsg, _ = ParseCodexEvent(line)
	return threadID, delta, errMsg
}

// ParseGrokEvent parses one NDJSON line from `grok --output-format streaming-json`,
// returning session ID, text delta, fatal error, and optional live tool/thinking status.
func ParseGrokEvent(line string) (sessionID, delta, errMsg string, status *StatusEvent) {
	var env struct {
		Type       string          `json:"type"`
		Data       string          `json:"data"`
		Text       string          `json:"text"`
		ToolName   string          `json:"toolName"`
		Title      string          `json:"title"`
		Kind       string          `json:"kind"`
		Status     string          `json:"status"`
		RawInput   json.RawMessage `json:"rawInput"`
		SessionID  string          `json:"sessionId"`
		SessionID2 string          `json:"session_id"`
		StopReason string          `json:"stopReason"`
		Message    string          `json:"message"`
		Error      string          `json:"error"`
	}
	if json.Unmarshal([]byte(line), &env) != nil {
		return "", "", "", nil
	}
	switch env.Type {
	case "thought":
		if env.Data != "" {
			return "", "", "", &StatusEvent{Kind: "thinking", Detail: "Thinking", State: "running"}
		}
	case "text":
		return "", env.Data, "", nil
	case "tool_call", "tool_call_update":
		name := strings.TrimSpace(env.ToolName)
		if name == "" {
			name = strings.TrimSpace(env.Title)
		}
		if name == "" {
			name = strings.TrimSpace(env.Kind)
		}
		if name == "" && env.Type == "tool_call" {
			name = "tool"
		}
		input := strings.TrimSpace(rawOrString(env.RawInput))
		if input == "" || input == "{}" {
			input = strings.TrimSpace(env.Title)
		}
		if detail := FormatToolDisplay(name, input); detail != "" {
			return "", "", "", &StatusEvent{
				Kind:   "tool",
				Name:   name,
				Detail: detail,
				State:  normalizeToolState(env.Status),
			}
		}
	case "end":
		sid := strings.TrimSpace(env.SessionID)
		if sid == "" {
			sid = strings.TrimSpace(env.SessionID2)
		}
		if msg := strings.TrimSpace(env.Error); msg != "" {
			return sid, "", msg, nil
		}
		if sr := strings.ToLower(strings.TrimSpace(env.StopReason)); sr != "" && sr != "end_turn" {
			return sid, "", "grok stopped early: " + sr, nil
		}
		return sid, "", "", nil
	case "error":
		msg := strings.TrimSpace(env.Message)
		if msg == "" {
			msg = strings.TrimSpace(env.Error)
		}
		return "", env.Text, msg, nil
	}
	return "", "", "", nil
}

// ParseGrokDelta parses one NDJSON line from `grok --output-format streaming-json`.
func ParseGrokDelta(line string) (sessionID, delta, errMsg string) {
	sessionID, delta, errMsg, _ = ParseGrokEvent(line)
	return sessionID, delta, errMsg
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
	return RunTurn(ctx, req, TurnCallbacks{OnDelta: onDelta})
}

// RunTurn runs one headless CLI turn with process-group cleanup, streams text
// deltas and structured tool/thinking status events via cb, and returns the
// external conversation/thread/session ID.
func RunTurn(ctx context.Context, req TurnRequest, cb TurnCallbacks) (string, error) {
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
		var (
			id, delta, errMsg string
			status            *StatusEvent
		)
		switch req.Backend {
		case "agy":
			id, delta, errMsg, status = ParseAgyEvent(line, sawDelta)
		case "codex":
			id, delta, errMsg, status = ParseCodexEvent(line)
		case "grok":
			id, delta, errMsg, status = ParseGrokEvent(line)
		}
		if id != "" {
			capturedID = id
		}
		if status != nil && cb.OnStatus != nil {
			cb.OnStatus(*status)
		}
		if delta != "" {
			sawDelta = true
			if cb.OnDelta != nil {
				cb.OnDelta(delta)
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
				if cb.OnDelta != nil {
					cb.OnDelta(fallback)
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
