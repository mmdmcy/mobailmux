package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	agySessionPrefix     = "agy-"
	untitledSessionTitle = "Untitled session"
	maxAutoTitleLen      = 64
)

var genericAgyTitleRe = regexp.MustCompile(`(?i)^conversation[\s_-]+[0-9a-f-]+$`)

type agyServiceMeta struct {
	Title     string
	Summary   string
	UpdatedAt time.Time
}

func isGenericAgyTitle(s string) bool {
	clean := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if clean == "" {
		return true
	}
	if strings.EqualFold(clean, "New conversation") || strings.EqualFold(clean, untitledSessionTitle) {
		return true
	}
	return genericAgyTitleRe.MatchString(clean)
}

func isLocalServiceAddr(addr string) bool {
	addr = strings.TrimSpace(addr)
	if addr == "" || strings.ContainsAny(addr, " \t\r\n/@\\") {
		return false
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return false
	}
	if _, err := strconv.Atoi(port); err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// fetchAgyServiceTitles performs an optional read-only Connect HTTP+JSON
// ListConversations call against the local Antigravity language server.
func fetchAgyServiceTitles(ctx context.Context, addr, csrfToken string) map[string]agyServiceMeta {
	addr = strings.TrimSpace(addr)
	csrfToken = strings.TrimSpace(csrfToken)
	if !isLocalServiceAddr(addr) || csrfToken == "" {
		return nil
	}
	qctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()

	endpoint := "http://" + addr + "/product.v1.ConversationService/ListConversations"
	req, err := http.NewRequestWithContext(qctx, http.MethodPost, endpoint, strings.NewReader(`{"pageSize":100,"includeArchived":false}`))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("x-antigravity-csrf-token", csrfToken)

	client := &http.Client{Timeout: 1500 * time.Millisecond}
	res, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 2*1024*1024))
	if err != nil {
		return nil
	}
	var payload struct {
		Conversations []struct {
			ID          string `json:"id"`
			Annotations struct {
				Title string `json:"title"`
			} `json:"annotations"`
			State struct {
				Summary    string `json:"summary"`
				UpdateTime string `json:"updateTime"`
			} `json:"state"`
		} `json:"conversations"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil
	}
	out := make(map[string]agyServiceMeta, len(payload.Conversations))
	for _, c := range payload.Conversations {
		if !safeIDRe.MatchString(c.ID) {
			continue
		}
		out[c.ID] = agyServiceMeta{
			Title:     strings.Join(strings.Fields(strings.TrimSpace(c.Annotations.Title)), " "),
			Summary:   strings.TrimSpace(c.State.Summary),
			UpdatedAt: parseAgyTime(c.State.UpdateTime),
		}
	}
	return out
}

// readAgyAnnotationTitle reads a conversation's title from
// <base>/annotations/<conversationID>.pbtxt without external dependencies.
func readAgyAnnotationTitle(base, conversationID string) string {
	if base == "" || !safeIDRe.MatchString(conversationID) || strings.Contains(conversationID, "..") {
		return ""
	}
	annDir := filepath.Join(base, "annotations")
	path := filepath.Join(annDir, conversationID+".pbtxt")
	if !pathWithin(path, annDir) {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 64*1024))
	if err != nil {
		return ""
	}
	return parsePbtxtTitle(string(raw))
}

func parsePbtxtTitle(raw string) string {
	const key = "title"
	for i := 0; i < len(raw); i++ {
		if !strings.HasPrefix(raw[i:], key) {
			continue
		}
		if i > 0 {
			prev := raw[i-1]
			if (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') || prev == '_' {
				continue
			}
		}
		j := i + len(key)
		for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t') {
			j++
		}
		if j >= len(raw) || raw[j] != ':' {
			continue
		}
		j++
		for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t') {
			j++
		}
		if j >= len(raw) || raw[j] != '"' {
			continue
		}
		// Scan double-quoted string literal respecting escapes.
		start := j
		j++
		escaped := false
		for j < len(raw) {
			ch := raw[j]
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				quoted := raw[start : j+1]
				if unquoted, err := strconv.Unquote(quoted); err == nil {
					return strings.Join(strings.Fields(strings.TrimSpace(unquoted)), " ")
				}
				// Fallback manual unescape for protobuf octal/escaped sequences.
				inner := bytes.NewBuffer(nil)
				for k := start + 1; k < j; k++ {
					if raw[k] == '\\' && k+1 < j {
						k++
						switch raw[k] {
						case 'n':
							inner.WriteByte(' ')
						case 'r', 't':
							inner.WriteByte(' ')
						case '"', '\\':
							inner.WriteByte(raw[k])
						default:
							inner.WriteByte(raw[k])
						}
					} else {
						inner.WriteByte(raw[k])
					}
				}
				return strings.Join(strings.Fields(strings.TrimSpace(inner.String())), " ")
			}
			j++
		}
	}
	return ""
}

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
	return listAgySummariesFromBaseWithService(ctx, base, limit, nil)
}

func listAgySummariesFromBaseWithService(ctx context.Context, base string, limit int, svcTitles map[string]agyServiceMeta) []Session {
	if base == "" {
		return nil
	}
	if limit <= 0 || limit > 50 {
		limit = 25
	}
	if rows, ok := queryAgySummariesSQLite(ctx, base, limit); ok {
		result := make([]Session, 0, len(rows))
		for _, r := range rows {
			if !safeIDRe.MatchString(r.ID) {
				continue
			}
			title := resolveAgyTitleWithService(base, r.ID, r.Title, r.Preview, svcTitles)
			cwd := parseFirstWorkspaceURI(r.WorkspaceURIs)
			ts := parseAgyTime(r.Modified)
			if ts.IsZero() {
				if sm, ok := svcTitles[r.ID]; ok && !sm.UpdatedAt.IsZero() {
					ts = sm.UpdatedAt
				}
			}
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
	return listAgySummariesFromFiles(base, limit, svcTitles)
}

type agySummaryRow struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	Preview       string `json:"preview"`
	WorkspaceURIs string `json:"workspace_uris"`
	Modified      string `json:"last_modified_time"`
}

func queryAgySummariesSQLite(ctx context.Context, base string, limit int) ([]agySummaryRow, bool) {
	dbPath := filepath.Join(base, "conversation_summaries.db")
	if _, err := os.Stat(dbPath); err != nil {
		return nil, false
	}
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		return nil, false
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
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
		return nil, false
	}
	var rows []agySummaryRow
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, false
	}
	return rows, true
}

// listAgySummariesFromFiles provides a pure-Go fallback when sqlite3 or the
// summaries DB is unavailable, combining ConversationService metadata,
// annotations/*.pbtxt, and brain/<id>/ transcripts.
func listAgySummariesFromFiles(base string, limit int, svcTitles map[string]agyServiceMeta) []Session {
	seen := make(map[string]time.Time)
	for id, sm := range svcTitles {
		if safeIDRe.MatchString(id) {
			seen[id] = sm.UpdatedAt
		}
	}
	if entries, err := os.ReadDir(filepath.Join(base, "annotations")); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".pbtxt") {
				continue
			}
			id := strings.TrimSuffix(e.Name(), ".pbtxt")
			if !safeIDRe.MatchString(id) {
				continue
			}
			if _, ok := seen[id]; !ok {
				if info, err := e.Info(); err == nil {
					seen[id] = info.ModTime().UTC()
				}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	result := make([]Session, 0, len(seen))
	for id, ts := range seen {
		// Only include conversations with an annotation title, service entry, or transcript.
		title := resolveAgyTitleWithService(base, id, "", "", svcTitles)
		if title == untitledSessionTitle {
			if _, ok := svcTitles[id]; !ok {
				continue
			}
		}
		result = append(result, Session{
			ID:         agySessionPrefix + id,
			Harness:    "agy",
			ExternalID: id,
			Title:      title,
			Source:     "agy-db",
			CreatedAt:  ts,
			UpdatedAt:  ts,
		})
	}
	sort.Slice(result, func(i, j int) bool {
		if !result[i].UpdatedAt.Equal(result[j].UpdatedAt) {
			return result[i].UpdatedAt.After(result[j].UpdatedAt)
		}
		return result[i].ExternalID < result[j].ExternalID
	})
	if len(result) > limit {
		result = result[:limit]
	}
	return result
}

func resolveAgyTitle(base, conversationID, title, preview string) string {
	return resolveAgyTitleWithService(base, conversationID, title, preview, nil)
}

func resolveAgyTitleWithService(base, conversationID, title, preview string, svcTitles map[string]agyServiceMeta) string {
	if sm, ok := svcTitles[conversationID]; ok {
		if clean := strings.Join(strings.Fields(strings.TrimSpace(sm.Title)), " "); !isGenericAgyTitle(clean) {
			return clean
		}
	}
	if annTitle := readAgyAnnotationTitle(base, conversationID); !isGenericAgyTitle(annTitle) {
		return annTitle
	}
	if clean := strings.Join(strings.Fields(strings.TrimSpace(title)), " "); !isGenericAgyTitle(clean) {
		return clean
	}
	if sm, ok := svcTitles[conversationID]; ok {
		if clean := firstLineTitle(sm.Summary, maxAutoTitleLen); !isGenericAgyTitle(clean) {
			return clean
		}
	}
	if clean := firstLineTitle(preview, maxAutoTitleLen); !isGenericAgyTitle(clean) {
		return clean
	}
	if prompt := readFirstAgyPromptFromBase(base, conversationID); prompt != "" {
		if clean := firstLineTitle(prompt, maxAutoTitleLen); !isGenericAgyTitle(clean) {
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
