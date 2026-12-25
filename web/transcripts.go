package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	agySessionPrefix     = "agy-"
	untitledSessionTitle = "Untitled session"
	maxAutoTitleLen      = 64
)

func agyBaseDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity-cli")
}

// isAgySessionLocked reports whether a live CLI process currently holds an
// exclusive advisory flock on the agy presence lock file for externalID.
func isAgySessionLocked(externalID string) bool {
	return isAgySessionLockedInBase(agyBaseDir(), externalID)
}

func isAgySessionLockedInBase(base, externalID string) bool {
	if base == "" || !safeIDRe.MatchString(externalID) || strings.Contains(externalID, "..") {
		return false
	}
	presenceDir := filepath.Join(base, "presence")
	lockPath := filepath.Join(presenceDir, externalID+".lock")
	if !pathWithin(lockPath, presenceDir) {
		return false
	}
	f, err := os.Open(lockPath)
	if err != nil {
		return false
	}
	defer f.Close()

	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// listAgySummaries performs an optional read-only query of agy's summaries DB.
func listAgySummaries(ctx context.Context, limit int) []Session {
	return listAgySummariesFromBase(ctx, agyBaseDir(), limit)
}

func listAgySummariesFromBase(ctx context.Context, base string, limit int) []Session {
	if base == "" {
		return nil
	}
	dbPath := filepath.Join(base, "conversation_summaries.db")
	if _, err := os.Stat(dbPath); err != nil {
		return nil
	}
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		return nil
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if limit <= 0 || limit > 50 {
		limit = 25
	}
	query := "SELECT conversation_id AS id, " +
		"COALESCE(title, '') AS title, " +
		"COALESCE(preview, '') AS preview, " +
		"COALESCE(workspace_uris, '') AS workspace_uris, " +
		"COALESCE(last_modified_time, '') AS last_modified_time " +
		"FROM conversation_summaries " +
		"WHERE COALESCE(non_top_level, 0) = 0 " +
		"AND COALESCE(nesting_depth, 0) = 0 " +
		"AND COALESCE(parent_conversation_id, '') = '' " +
		"AND COALESCE(spawner_conversation_id, '') = '' " +
		"AND COALESCE(killed, 0) = 0 " +
		"ORDER BY last_modified_time DESC LIMIT " + itoa(limit) + ";"
	cmd := exec.CommandContext(qctx, sqliteBin, "-readonly", "-cmd", ".timeout 1000", "-json", dbPath, query)
	out, err := cmd.Output()
	if err != nil || len(strings.TrimSpace(string(out))) == 0 {
		return nil
	}
	var rows []struct {
		ID            string `json:"id"`
		Title         string `json:"title"`
		Preview       string `json:"preview"`
		WorkspaceURIs string `json:"workspace_uris"`
		Modified      string `json:"last_modified_time"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil
	}
	result := make([]Session, 0, len(rows))
	for _, r := range rows {
		if !safeIDRe.MatchString(r.ID) {
			continue
		}
		title := resolveAgyTitle(base, r.ID, r.Title, r.Preview)
		cwd := parseFirstWorkspaceURI(r.WorkspaceURIs)
		ts := parseAgyTime(r.Modified)
		result = append(result, Session{
			ID:         agySessionPrefix + r.ID,
			Harness:    "agy",
			ExternalID: r.ID,
			Cwd:        cwd,
			Title:      title,
			Source:     "agy-db",
			CreatedAt:  ts,
			UpdatedAt:  ts,
		})
	}
	return result
}

func resolveAgyTitle(base, conversationID, title, preview string) string {
	if clean := strings.Join(strings.Fields(strings.TrimSpace(title)), " "); clean != "" {
		return clean
	}
	if clean := firstLineTitle(preview, maxAutoTitleLen); clean != "" {
		return clean
	}
	if prompt := readFirstAgyPromptFromBase(base, conversationID); prompt != "" {
		if clean := firstLineTitle(prompt, maxAutoTitleLen); clean != "" {
			return clean
		}
	}
	return untitledSessionTitle
}

func readFirstAgyPromptFromBase(base, conversationID string) string {
	if base == "" || !safeIDRe.MatchString(conversationID) || strings.Contains(conversationID, "..") {
		return ""
	}
	brainDir := filepath.Join(base, "brain")
	path := filepath.Join(brainDir, conversationID, ".system_generated", "logs", "transcript.jsonl")
	if !pathWithin(path, brainDir) {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec struct {
			Type    string `json:"type"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec.Type == "USER_INPUT" {
			if text := unwrapUserRequest(rec.Content); text != "" {
				return text
			}
		}
	}
	return ""
}

func readAgyTranscript(conversationID string) ([]Message, error) {
	return readAgyTranscriptFromBase(agyBaseDir(), conversationID)
}

func readAgyTranscriptFromBase(base, conversationID string) ([]Message, error) {
	if !safeIDRe.MatchString(conversationID) || strings.Contains(conversationID, "..") {
		return nil, errors.New("invalid conversation id")
	}
	if base == "" {
		return nil, errors.New("home directory unavailable")
	}
	brainDir := filepath.Join(base, "brain")
	path := filepath.Join(brainDir, conversationID, ".system_generated", "logs", "transcript.jsonl")
	if !pathWithin(path, brainDir) {
		return nil, errors.New("invalid transcript path")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var msgs []Message
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec struct {
			StepIndex       int    `json:"step_index"`
			Source          string `json:"source"`
			Type            string `json:"type"`
			CreatedAt       string `json:"created_at"`
			Content         string `json:"content"`
			Thinking        string `json:"thinking"`
			Error           string `json:"error"`
			InputTokens     int64  `json:"input_tokens"`
			OutputTokens    int64  `json:"output_tokens"`
			CacheReadTokens int64  `json:"cache_read_tokens"`
			ToolCalls       []struct {
				Name string          `json:"name"`
				Args json.RawMessage `json:"args"`
			} `json:"tool_calls"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		ts := parseAgyTime(rec.CreatedAt)
		switch rec.Type {
		case "USER_INPUT":
			text := unwrapUserRequest(rec.Content)
			if strings.TrimSpace(text) != "" {
				msgs = append(msgs, Message{
					ID:        "step-" + itoa(rec.StepIndex),
					Role:      "user",
					Text:      text,
					CreatedAt: ts,
				})
			}
		case "PLANNER_RESPONSE":
			var tools []ToolEntry
			for _, tc := range rec.ToolCalls {
				tools = append(tools, ToolEntry{
					Name:   tc.Name,
					Status: "done",
					Input:  truncateRaw(string(tc.Args), 600),
				})
			}
			var usage *Usage
			if rec.InputTokens > 0 || rec.OutputTokens > 0 {
				usage = &Usage{
					InputTokens:     rec.InputTokens,
					OutputTokens:    rec.OutputTokens,
					CacheReadTokens: rec.CacheReadTokens,
					TotalTokens:     rec.InputTokens + rec.OutputTokens,
				}
			}
			if rec.Content == "" && rec.Thinking == "" && len(tools) == 0 {
				continue
			}
			msgs = append(msgs, Message{
				ID:        "step-" + itoa(rec.StepIndex),
				Role:      "assistant",
				Text:      rec.Content,
				Thinking:  rec.Thinking,
				Tools:     tools,
				Usage:     usage,
				CreatedAt: ts,
			})
		case "GENERIC":
			if len(msgs) > 0 && msgs[len(msgs)-1].Role == "assistant" && len(msgs[len(msgs)-1].Tools) > 0 {
				last := &msgs[len(msgs)-1]
				for i := range last.Tools {
					if last.Tools[i].Output == "" {
						last.Tools[i].Output = truncateRaw(rec.Content, 800)
						break
					}
				}
			}
		case "ERROR_MESSAGE":
			if rec.Error != "" {
				msgs = append(msgs, Message{
					ID:        "step-" + itoa(rec.StepIndex),
					Role:      "error",
					Text:      rec.Error,
					CreatedAt: ts,
				})
			}
		}
	}
	if msgs == nil {
		msgs = []Message{}
	}
	return msgs, scanner.Err()
}

func unwrapUserRequest(s string) string {
	const startTag = "<USER_REQUEST>"
	const endTag = "</USER_REQUEST>"
	i := strings.Index(s, startTag)
	j := strings.Index(s, endTag)
	if i >= 0 && j > i+len(startTag) {
		return strings.TrimSpace(s[i+len(startTag) : j])
	}
	return strings.TrimSpace(s)
}

func parseFirstWorkspaceURI(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var uris []string
	if err := json.Unmarshal([]byte(raw), &uris); err != nil {
		var single string
		if err2 := json.Unmarshal([]byte(raw), &single); err2 == nil {
			uris = []string{single}
		} else if strings.HasPrefix(raw, "file://") || filepath.IsAbs(raw) {
			uris = []string{raw}
		}
	}
	for _, u := range uris {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if parsed, err := url.Parse(u); err == nil && parsed.Scheme == "file" && parsed.Path != "" {
			if parsed.Path != "/" {
				return strings.TrimRight(parsed.Path, "/")
			}
			return parsed.Path
		}
		if filepath.IsAbs(u) {
			if u != "/" {
				return strings.TrimRight(u, "/")
			}
			return u
		}
	}
	return ""
}

func parseAgyTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func truncateRaw(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
