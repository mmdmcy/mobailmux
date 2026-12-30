package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// SubagentInfo summarizes an Antigravity child/subagent conversation linked to a parent session.
type SubagentInfo struct {
	ID              string      `json:"id"`
	Role            string      `json:"role,omitempty"`
	TypeName        string      `json:"type_name,omitempty"`
	Model           string      `json:"model,omitempty"`
	Status          string      `json:"status"` // "running", "waiting", "done", "error", "cancelled"
	StartedAt       time.Time   `json:"started_at,omitempty"`
	UpdatedAt       time.Time   `json:"updated_at,omitempty"`
	ElapsedSec      int         `json:"elapsed_sec"`
	StepCount       int         `json:"step_count,omitempty"`
	CurrentActivity string      `json:"current_activity,omitempty"`
	Prompt          string      `json:"prompt,omitempty"`
	LatestOutput    string      `json:"latest_output,omitempty"`
	Error           string      `json:"error,omitempty"`
	Tools           []ToolEntry `json:"tools,omitempty"`
}

type parentSubagentLaunch struct {
	ID        string
	Role      string
	TypeName  string
	Model     string
	Prompt    string
	StartedAt time.Time
}

type pendingSubagentCall struct {
	role      string
	typeName  string
	model     string
	prompt    string
	createdAt time.Time
}

type parentSubagentCacheEntry struct {
	size     int64
	modNano  int64
	launches []parentSubagentLaunch
	pending  []pendingSubagentCall
}

type childTranscriptSummary struct {
	StartedAt       time.Time
	UpdatedAt       time.Time
	Model           string
	StepCount       int
	CurrentActivity string
	LatestOutput    string
	Error           string
	Tools           []ToolEntry
	PendingTool     bool
	LastRecordType  string
}

type childSummaryCacheEntry struct {
	size          int64
	modNano       int64
	summary       childTranscriptSummary
	allTools      []ToolEntry
	pendingStart  int
	lastThinking  string
	lastToolLabel string
}

var (
	parentSubagentCacheMu sync.Mutex
	parentSubagentCache   = make(map[string]parentSubagentCacheEntry)

	childSummaryCacheMu sync.Mutex
	childSummaryCache   = make(map[string]childSummaryCacheEntry)

	subagentSQLiteCacheMu sync.Mutex
	subagentSQLiteCache   = make(map[string][]dbSubagentRow)

	runningSubagentsCountCacheMu sync.Mutex
	runningSubagentsCountCache   = make(map[string]map[string]int)

	subagentConvIDRe = regexp.MustCompile(`"conversationId"\s*:\s*"([a-zA-Z0-9._-]+)"`)
)

func unquoteAgyArg(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		// Antigravity transcript args sometimes double-encode JSON strings (e.g. "\"research\"").
		inner := strings.TrimSpace(s)
		if len(inner) >= 2 && inner[0] == '"' && inner[len(inner)-1] == '"' {
			var s2 string
			if json.Unmarshal([]byte(inner), &s2) == nil {
				return strings.TrimSpace(s2)
			}
		}
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(string(trimmed))
}

func extractSubagentConvID(raw string) string {
	m := subagentConvIDRe.FindStringSubmatch(raw)
	if len(m) == 2 && safeIDRe.MatchString(m[1]) {
		return m[1]
	}
	return ""
}

func parseInvokeSubagentArgs(raw string) (role, typeName, model, prompt string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", "", ""
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return "", "", "", ""
	}
	for k, v := range obj {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "role":
			role = unquoteAgyArg(v)
		case "typename", "type_name":
			typeName = unquoteAgyArg(v)
		case "model":
			model = unquoteAgyArg(v)
		case "prompt":
			prompt = unquoteAgyArg(v)
		}
	}
	return role, typeName, model, prompt
}

// extractSubagentLaunchesFromTools inspects live ActiveRun tool entries for invoke_subagent calls.
func extractSubagentLaunchesFromTools(tools []ToolEntry, fallbackStart time.Time) []parentSubagentLaunch {
	var out []parentSubagentLaunch
	for _, t := range tools {
		name := strings.ToLower(strings.TrimSpace(t.Name))
		if !strings.Contains(name, "invoke_subagent") {
			continue
		}
		role, typeName, model, prompt := parseInvokeSubagentArgs(t.Input)
		// Output may contain one or multiple JSON objects with conversationId (from subagent_info or tool output).
		matches := subagentConvIDRe.FindAllStringSubmatch(t.Output, -1)
		if len(matches) == 0 {
			continue
		}
		lines := strings.Split(t.Output, "\n")
		for idx, m := range matches {
			if len(m) != 2 || !safeIDRe.MatchString(m[1]) {
				continue
			}
			cRole, cType := role, typeName
			if idx < len(lines) {
				var per struct {
					Role     string `json:"role"`
					TypeName string `json:"type_name"`
				}
				if json.Unmarshal([]byte(strings.TrimSpace(lines[idx])), &per) == nil {
					if per.Role != "" {
						cRole = per.Role
					}
					if per.TypeName != "" {
						cType = per.TypeName
					}
				}
			}
			out = append(out, parentSubagentLaunch{
				ID:        m[1],
				Role:      cRole,
				TypeName:  cType,
				Model:     model,
				Prompt:    truncateRaw(prompt, 400),
				StartedAt: fallbackStart,
			})
		}
	}
	return out
}

// readParentSubagentLaunches scans a parent agy transcript.jsonl for invoke_subagent
// tool calls and pairs them with the conversationId returned in following GENERIC steps.
func readParentSubagentLaunches(base, parentExternalID string) []parentSubagentLaunch {
	path, err := transcriptPathForBase(base, parentExternalID)
	if err != nil {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	size := info.Size()
	modNano := info.ModTime().UnixNano()

	var (
		offset   int64
		launches []parentSubagentLaunch
		pending  []pendingSubagentCall
	)
	parentSubagentCacheMu.Lock()
	if cached, ok := parentSubagentCache[path]; ok {
		if cached.size == size && cached.modNano == modNano {
			out := append([]parentSubagentLaunch(nil), cached.launches...)
			parentSubagentCacheMu.Unlock()
			return out
		}
		if size > cached.size && cached.size > 0 {
			offset = cached.size
			launches = append([]parentSubagentLaunch(nil), cached.launches...)
			pending = append([]pendingSubagentCall(nil), cached.pending...)
		}
	}
	parentSubagentCacheMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			offset = 0
			launches = nil
			pending = nil
		}
	}

	reader := bufio.NewReaderSize(f, 128*1024)
	for {
		raw, readErr := reader.ReadBytes('\n')
		hasNewline := len(raw) > 0 && raw[len(raw)-1] == '\n'
		// Never parse or advance past a partial trailing line being flushed concurrently.
		if readErr != nil && errors.Is(readErr, io.EOF) && !hasNewline {
			break
		}
		line := bytes.TrimSpace(raw)
		if len(line) > 0 {
			typ := extractTopLevelJSONString(line, "type")
			switch typ {
			case "PLANNER_RESPONSE":
				pending = nil
				if bytes.Contains(line, []byte("invoke_subagent")) {
					var rec struct {
						CreatedAt string `json:"created_at"`
						ToolCalls []struct {
							Name string          `json:"name"`
							Args json.RawMessage `json:"args"`
						} `json:"tool_calls"`
					}
					if json.Unmarshal(line, &rec) == nil {
						ts := parseAgyTime(rec.CreatedAt)
						for _, tc := range rec.ToolCalls {
							if strings.Contains(strings.ToLower(tc.Name), "invoke_subagent") {
								role, typeName, model, prompt := parseInvokeSubagentArgs(string(tc.Args))
								pending = append(pending, pendingSubagentCall{
									role:      role,
									typeName:  typeName,
									model:     model,
									prompt:    truncateRaw(prompt, 400),
									createdAt: ts,
								})
							}
						}
					}
				}
			case "GENERIC":
				if len(pending) > 0 && bytes.Contains(line, []byte("conversationId")) {
					var rec struct {
						CreatedAt string `json:"created_at"`
						Content   string `json:"content"`
					}
					if json.Unmarshal(line, &rec) == nil {
						if childID := extractSubagentConvID(rec.Content); childID != "" {
							call := pending[0]
							pending = pending[1:]
							started := parseAgyTime(rec.CreatedAt)
							if started.IsZero() {
								started = call.createdAt
							}
							launches = append(launches, parentSubagentLaunch{
								ID:        childID,
								Role:      call.role,
								TypeName:  call.typeName,
								Model:     call.model,
								Prompt:    call.prompt,
								StartedAt: started,
							})
						}
					}
				}
			case "USER_INPUT":
				pending = nil
			}
		}
		if hasNewline {
			offset += int64(len(raw))
		}
		if readErr != nil {
			break
		}
	}

	parentSubagentCacheMu.Lock()
	if len(parentSubagentCache) >= 64 {
		parentSubagentCache = make(map[string]parentSubagentCacheEntry)
	}
	parentSubagentCache[path] = parentSubagentCacheEntry{
		size:     offset,
		modNano:  modNano,
		launches: launches,
		pending:  pending,
	}
	parentSubagentCacheMu.Unlock()
	return append([]parentSubagentLaunch(nil), launches...)
}

type dbSubagentRow struct {
	ConversationID  string `json:"conversation_id"`
	Title           string `json:"title"`
	Preview         string `json:"preview"`
	AgentName       string `json:"agent_name"`
	Status          string `json:"status"`
	StepCount       int    `json:"step_count"`
	LastModified    string `json:"last_modified_time"`
	NotFullyIdle    int    `json:"not_fully_idle"`
	Killed          int    `json:"killed"`
	HasWaitingSteps int    `json:"has_waiting_steps"`
	ParentID        string `json:"parent_id"`
	SpawnerID       string `json:"spawner_id"`
}

func queryAgySubagentsSQLite(ctx context.Context, base, parentExternalID string) []dbSubagentRow {
	if base == "" || !safeIDRe.MatchString(parentExternalID) || strings.ContainsAny(parentExternalID, "'\"\\") {
		return nil
	}
	dbPath := filepath.Join(base, "conversation_summaries.db")
	dbKey, ok := sqliteDBStatKey(dbPath)
	if !ok {
		return nil
	}
	cacheKey := dbKey + "|" + parentExternalID
	subagentSQLiteCacheMu.Lock()
	if cached, hit := subagentSQLiteCache[cacheKey]; hit {
		subagentSQLiteCacheMu.Unlock()
		return append([]dbSubagentRow(nil), cached...)
	}
	subagentSQLiteCacheMu.Unlock()

	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		return nil
	}
	qctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()

	query := "SELECT conversation_id, COALESCE(title, '') AS title, COALESCE(preview, '') AS preview, " +
		"COALESCE(agent_name, '') AS agent_name, COALESCE(status, '') AS status, " +
		"COALESCE(step_count, 0) AS step_count, COALESCE(last_modified_time, '') AS last_modified_time, " +
		"COALESCE(CAST(not_fully_idle AS INTEGER), 0) AS not_fully_idle, " +
		"COALESCE(CAST(killed AS INTEGER), 0) AS killed, " +
		"COALESCE(CAST(has_waiting_steps AS INTEGER), 0) AS has_waiting_steps, " +
		"COALESCE(parent_conversation_id, '') AS parent_id, " +
		"COALESCE(spawner_conversation_id, '') AS spawner_id " +
		"FROM conversation_summaries " +
		"WHERE parent_conversation_id = '" + parentExternalID + "' OR spawner_conversation_id = '" + parentExternalID + "' " +
		"ORDER BY last_modified_time DESC LIMIT 50;"

	cmd := filteredCommand(qctx, sqliteBin, "-readonly", "-cmd", ".timeout 1000", "-json", dbPath, query)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var rows []dbSubagentRow
	if len(strings.TrimSpace(string(out))) > 0 {
		if err := json.Unmarshal(out, &rows); err != nil {
			return nil
		}
	}
	subagentSQLiteCacheMu.Lock()
	if len(subagentSQLiteCache) >= 64 {
		subagentSQLiteCache = make(map[string][]dbSubagentRow)
	}
	subagentSQLiteCache[cacheKey] = append([]dbSubagentRow(nil), rows...)
	subagentSQLiteCacheMu.Unlock()
	return rows
}

// countRunningAgySubagentsByParent returns a map of parent conversation ID -> count of
// currently active/running subagents for fast sidebar badges.
func countRunningAgySubagentsByParent(ctx context.Context, base string, procLocks map[string]bool) map[string]int {
	if base == "" {
		return nil
	}
	dbPath := filepath.Join(base, "conversation_summaries.db")
	dbKey, ok := sqliteDBStatKey(dbPath)
	if !ok {
		return nil
	}
	runningSubagentsCountCacheMu.Lock()
	if cached, hit := runningSubagentsCountCache[dbKey]; hit {
		runningSubagentsCountCacheMu.Unlock()
		if len(cached) == 0 {
			return nil
		}
		cp := make(map[string]int, len(cached))
		for k, v := range cached {
			cp[k] = v
		}
		return cp
	}
	runningSubagentsCountCacheMu.Unlock()

	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		return nil
	}
	qctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()

	query := "SELECT conversation_id, COALESCE(parent_conversation_id, '') AS parent_id, " +
		"COALESCE(spawner_conversation_id, '') AS spawner_id, COALESCE(status, '') AS status, " +
		"COALESCE(CAST(not_fully_idle AS INTEGER), 0) AS not_fully_idle, " +
		"COALESCE(CAST(killed AS INTEGER), 0) AS killed, " +
		"COALESCE(CAST(has_waiting_steps AS INTEGER), 0) AS has_waiting_steps " +
		"FROM conversation_summaries " +
		"WHERE (parent_conversation_id != '' OR spawner_conversation_id != '') " +
		"AND killed = 0 AND (not_fully_idle = 1 OR has_waiting_steps = 1 OR status IN ('CASCADE_RUN_STATUS_RUNNING', 'CASCADE_RUN_STATUS_BUSY'));"

	cmd := filteredCommand(qctx, sqliteBin, "-readonly", "-cmd", ".timeout 1000", "-json", dbPath, query)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	counts := make(map[string]int)
	if len(strings.TrimSpace(string(out))) > 0 {
		var rows []struct {
			ConversationID  string `json:"conversation_id"`
			ParentID        string `json:"parent_id"`
			SpawnerID       string `json:"spawner_id"`
			Status          string `json:"status"`
			NotFullyIdle    int    `json:"not_fully_idle"`
			Killed          int    `json:"killed"`
			HasWaitingSteps int    `json:"has_waiting_steps"`
		}
		if err := json.Unmarshal(out, &rows); err != nil {
			return nil
		}
		seen := make(map[string]bool)
		for _, r := range rows {
			if r.Killed != 0 || strings.Contains(strings.ToUpper(r.Status), "CANCEL") {
				continue
			}
			parent := r.ParentID
			if parent == "" {
				parent = r.SpawnerID
			}
			if parent == "" || !safeIDRe.MatchString(parent) {
				continue
			}
			key := parent + ":" + r.ConversationID
			if seen[key] {
				continue
			}
			seen[key] = true
			counts[parent]++
		}
	}
	runningSubagentsCountCacheMu.Lock()
	if len(runningSubagentsCountCache) >= 16 {
		runningSubagentsCountCache = make(map[string]map[string]int)
	}
	stored := make(map[string]int, len(counts))
	for k, v := range counts {
		stored[k] = v
	}
	runningSubagentsCountCache[dbKey] = stored
	runningSubagentsCountCacheMu.Unlock()
	if len(counts) == 0 {
		return nil
	}
	return counts
}

func formatSubagentToolInput(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "{}" {
		return ""
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		return truncateRaw(trimmed, 240)
	}
	cleaned := make(map[string]string, len(obj))
	for k, v := range obj {
		cleaned[k] = unquoteAgyArg(v)
	}
	b, err := json.Marshal(cleaned)
	if err != nil {
		return truncateRaw(trimmed, 240)
	}
	return truncateRaw(string(b), 400)
}

func readChildTranscriptSummary(base, childID string) (childTranscriptSummary, bool) {
	path, err := transcriptPathForBase(base, childID)
	if err != nil {
		return childTranscriptSummary{}, false
	}
	info, err := os.Stat(path)
	if err != nil {
		return childTranscriptSummary{}, false
	}
	size := info.Size()
	modNano := info.ModTime().UnixNano()

	var baseCached *childSummaryCacheEntry
	childSummaryCacheMu.Lock()
	if cached, ok := childSummaryCache[path]; ok {
		if cached.size == size && cached.modNano == modNano {
			sum := cached.summary
			if len(sum.Tools) > 0 {
				sum.Tools = append([]ToolEntry(nil), sum.Tools...)
			}
			childSummaryCacheMu.Unlock()
			return sum, true
		}
		if size > cached.size && modNano >= cached.modNano {
			cp := cached
			cp.allTools = append([]ToolEntry(nil), cached.allTools...)
			baseCached = &cp
		}
	}
	childSummaryCacheMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return childTranscriptSummary{}, false
	}
	defer f.Close()

	var (
		sum           childTranscriptSummary
		allTools      []ToolEntry
		pendingStart  int
		lastThinking  string
		lastToolLabel string
		offset        int64
	)
	if baseCached != nil {
		if _, serr := f.Seek(baseCached.size, io.SeekStart); serr == nil {
			sum = baseCached.summary
			sum.CurrentActivity = ""
			sum.Tools = nil
			allTools = baseCached.allTools
			pendingStart = baseCached.pendingStart
			lastThinking = baseCached.lastThinking
			lastToolLabel = baseCached.lastToolLabel
			offset = baseCached.size
		}
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		raw, totalLen, endedNL, tooLong, readErr := readBoundedLine(reader, maxJSONLLineBytes)
		if totalLen > 0 && readErr != nil && errors.Is(readErr, io.EOF) && !endedNL {
			break
		}
		lineOff := offset
		offset += totalLen
		if tooLong && totalLen > 0 {
			var head [4096]byte
			if n, _ := f.ReadAt(head[:], lineOff); n > 0 {
				trimmed := bytes.TrimSpace(head[:n])
				typ := extractTopLevelJSONString(trimmed, "type")
				if ts := parseAgyTime(extractTopLevelJSONString(trimmed, "created_at")); !ts.IsZero() {
					if sum.StartedAt.IsZero() {
						sum.StartedAt = ts
					}
					sum.UpdatedAt = ts
				}
				switch typ {
				case "GENERIC":
					if pendingStart < len(allTools) {
						allTools[pendingStart].Status = "done"
						allTools[pendingStart].Output = "[Output omitted: exceeded 4 MiB display limit]"
						pendingStart++
						sum.PendingTool = pendingStart < len(allTools)
					}
					sum.LastRecordType = typ
				case "PLANNER_RESPONSE":
					pendingStart = len(allTools)
					sum.PendingTool = false
					sum.LastRecordType = typ
				case "ERROR_MESSAGE":
					sum.PendingTool = false
					sum.LastRecordType = typ
				}
			}
		} else if !tooLong {
			line := bytes.TrimSpace(raw)
			if len(line) > 0 {
				typ := extractTopLevelJSONString(line, "type")
				switch typ {
				case "PLANNER_RESPONSE", "GENERIC", "ERROR_MESSAGE":
					var rec struct {
						StepIndex int             `json:"step_index"`
						CreatedAt string          `json:"created_at"`
						Model     string          `json:"model"`
						Content   string          `json:"content"`
						Thinking  string          `json:"thinking"`
						Error     json.RawMessage `json:"error"`
						ToolCalls []struct {
							Name string          `json:"name"`
							Args json.RawMessage `json:"args"`
						} `json:"tool_calls"`
					}
					if json.Unmarshal(line, &rec) == nil {
						ts := parseAgyTime(rec.CreatedAt)
						if !ts.IsZero() {
							if sum.StartedAt.IsZero() {
								sum.StartedAt = ts
							}
							sum.UpdatedAt = ts
						}
						if rec.StepIndex+1 > sum.StepCount {
							sum.StepCount = rec.StepIndex + 1
						}
						sum.LastRecordType = typ
						switch typ {
						case "PLANNER_RESPONSE":
							if rec.Model != "" {
								sum.Model = rec.Model
							}
							if strings.TrimSpace(rec.Thinking) != "" {
								lastThinking = firstLineTitle(rec.Thinking, 120)
							}
							if strings.TrimSpace(rec.Content) != "" {
								sum.LatestOutput = truncateRaw(rec.Content, 800)
							}
							pendingStart = len(allTools)
							for _, tc := range rec.ToolCalls {
								inStr := formatSubagentToolInput(tc.Args)
								if strings.EqualFold(tc.Name, "send_message") {
									var args map[string]json.RawMessage
									if json.Unmarshal(tc.Args, &args) == nil {
										if msg := unquoteAgyArg(args["Message"]); msg != "" {
											sum.LatestOutput = truncateRaw(msg, 800)
										}
									}
								}
								allTools = append(allTools, ToolEntry{
									Name:   tc.Name,
									Status: "running",
									Input:  inStr,
								})
								lastToolLabel = formatToolDisplay(tc.Name, inStr)
							}
							sum.PendingTool = len(rec.ToolCalls) > 0
							if len(rec.ToolCalls) == 0 {
								// Mark any earlier tools done.
								for i := range allTools {
									if !isTerminalToolStatus(allTools[i].Status) {
										allTools[i].Status = "done"
									}
								}
							}
						case "GENERIC":
							if pendingStart < len(allTools) {
								allTools[pendingStart].Status = "done"
								allTools[pendingStart].Output = truncateRaw(rec.Content, 300)
								pendingStart++
								sum.PendingTool = pendingStart < len(allTools)
							}
						case "ERROR_MESSAGE":
							if errText := parseAgyErrorField(rec.Error); errText != "" {
								sum.Error = truncateRaw(errText, 400)
							}
							sum.PendingTool = false
						}
					}
				default:
					// Lightweight parse for non-planner/generic lines (avoids allocating huge content fields).
					var meta struct {
						StepIndex int    `json:"step_index"`
						CreatedAt string `json:"created_at"`
					}
					if json.Unmarshal(line, &meta) == nil {
						ts := parseAgyTime(meta.CreatedAt)
						if !ts.IsZero() {
							if sum.StartedAt.IsZero() {
								sum.StartedAt = ts
							}
							sum.UpdatedAt = ts
						}
						if meta.StepIndex+1 > sum.StepCount {
							sum.StepCount = meta.StepIndex + 1
						}
						sum.LastRecordType = typ
					}
				}
			}
		}
		if readErr != nil {
			break
		}
	}

	if sum.UpdatedAt.IsZero() {
		sum.UpdatedAt = info.ModTime().UTC()
	}
	if sum.StartedAt.IsZero() {
		sum.StartedAt = sum.UpdatedAt
	}

	// Pick the best current activity description.
	if sum.PendingTool && pendingStart < len(allTools) {
		t := allTools[pendingStart]
		sum.CurrentActivity = formatToolDisplay(t.Name, t.Input)
	} else if sum.LastRecordType == "ERROR_MESSAGE" && sum.Error != "" {
		sum.CurrentActivity = "Error: " + firstLineTitle(sum.Error, 100)
	} else if lastToolLabel != "" && sum.LatestOutput == "" {
		sum.CurrentActivity = lastToolLabel
	} else if lastThinking != "" && sum.LatestOutput == "" {
		sum.CurrentActivity = lastThinking
	} else if sum.LatestOutput != "" {
		sum.CurrentActivity = firstLineTitle(sum.LatestOutput, 120)
	} else if lastToolLabel != "" {
		sum.CurrentActivity = lastToolLabel
	}

	const maxSubagentTools = 8
	if len(allTools) > maxSubagentTools {
		sum.Tools = append([]ToolEntry(nil), allTools[len(allTools)-maxSubagentTools:]...)
	} else if len(allTools) > 0 {
		sum.Tools = append([]ToolEntry(nil), allTools...)
	}

	childSummaryCacheMu.Lock()
	if len(childSummaryCache) >= 256 {
		dropped := 0
		for k := range childSummaryCache {
			if k == path {
				continue
			}
			delete(childSummaryCache, k)
			dropped++
			if dropped >= 128 {
				break
			}
		}
	}
	childSummaryCache[path] = childSummaryCacheEntry{
		size:          offset,
		modNano:       modNano,
		summary:       sum,
		allTools:      append([]ToolEntry(nil), allTools...),
		pendingStart:  pendingStart,
		lastThinking:  lastThinking,
		lastToolLabel: lastToolLabel,
	}
	childSummaryCacheMu.Unlock()
	if len(sum.Tools) > 0 {
		sum.Tools = append([]ToolEntry(nil), sum.Tools...)
	}
	return sum, true
}

func isDBStatusRunning(status string) bool {
	s := strings.ToUpper(strings.TrimSpace(status))
	return s == "CASCADE_RUN_STATUS_RUNNING" || s == "CASCADE_RUN_STATUS_BUSY"
}

func listAgySubagents(ctx context.Context, base, parentExternalID string, activeTools []ToolEntry, activeStart time.Time, procLocks map[string]bool) []SubagentInfo {
	if base == "" {
		return nil
	}
	type mergedChild struct {
		info        SubagentInfo
		order       int
		hasDB       bool
		dbStatus    string
		dbPreview   string
		dbNotIdle   bool
		dbKilled    bool
		dbWaiting   bool
		dbUpdatedAt time.Time
	}

	children := make(map[string]*mergedChild)
	nextOrder := 0
	ensure := func(id string) *mergedChild {
		if c, ok := children[id]; ok {
			return c
		}
		c := &mergedChild{
			info:  SubagentInfo{ID: id},
			order: nextOrder,
		}
		nextOrder++
		children[id] = c
		return c
	}

	// 1. Parent transcript launches (historical + current).
	if parentExternalID != "" {
		for _, l := range readParentSubagentLaunches(base, parentExternalID) {
			c := ensure(l.ID)
			if l.Role != "" {
				c.info.Role = l.Role
			}
			if l.TypeName != "" {
				c.info.TypeName = l.TypeName
			}
			if l.Model != "" {
				c.info.Model = l.Model
			}
			if l.Prompt != "" {
				c.info.Prompt = l.Prompt
			}
			if !l.StartedAt.IsZero() && c.info.StartedAt.IsZero() {
				c.info.StartedAt = l.StartedAt
			}
		}
	}

	// 2. Live ActiveRun invoke_subagent tool calls (catches freshly spawned subagents immediately).
	for _, l := range extractSubagentLaunchesFromTools(activeTools, activeStart) {
		c := ensure(l.ID)
		if l.Role != "" && c.info.Role == "" {
			c.info.Role = l.Role
		}
		if l.TypeName != "" && c.info.TypeName == "" {
			c.info.TypeName = l.TypeName
		}
		if l.Model != "" && c.info.Model == "" {
			c.info.Model = l.Model
		}
		if l.Prompt != "" && c.info.Prompt == "" {
			c.info.Prompt = l.Prompt
		}
		if !l.StartedAt.IsZero() && c.info.StartedAt.IsZero() {
			c.info.StartedAt = l.StartedAt
		}
	}

	// 3. SQLite conversation_summaries.db rows.
	if parentExternalID != "" {
		for _, r := range queryAgySubagentsSQLite(ctx, base, parentExternalID) {
			if !safeIDRe.MatchString(r.ConversationID) || strings.Contains(r.ConversationID, "..") || r.ConversationID == parentExternalID {
				continue
			}
			c := ensure(r.ConversationID)
			c.hasDB = true
			c.dbStatus = r.Status
			c.dbPreview = strings.TrimSpace(r.Preview)
			c.dbNotIdle = r.NotFullyIdle != 0
			c.dbKilled = r.Killed != 0
			c.dbWaiting = r.HasWaitingSteps != 0
			c.dbUpdatedAt = parseAgyTime(r.LastModified)
			if c.info.TypeName == "" && r.AgentName != "" {
				c.info.TypeName = r.AgentName
			}
			if c.info.Role == "" && !isGenericAgyTitle(r.Title) {
				c.info.Role = r.Title
			}
			if r.StepCount > c.info.StepCount {
				c.info.StepCount = r.StepCount
			}
		}
	}

	if len(children) == 0 {
		return nil
	}

	now := time.Now().UTC()
	out := make([]SubagentInfo, 0, len(children))
	ordered := make([]*mergedChild, 0, len(children))
	for _, c := range children {
		ordered = append(ordered, c)
	}
	effectiveTime := func(c *mergedChild) time.Time {
		if !c.info.StartedAt.IsZero() {
			return c.info.StartedAt
		}
		return c.dbUpdatedAt
	}
	sort.Slice(ordered, func(i, j int) bool {
		ti, tj := effectiveTime(ordered[i]), effectiveTime(ordered[j])
		if !ti.Equal(tj) {
			if ti.IsZero() {
				return true
			}
			if tj.IsZero() {
				return false
			}
			return ti.Before(tj)
		}
		return ordered[i].order < ordered[j].order
	})

	type childTranscriptResult struct {
		sum childTranscriptSummary
		ok  bool
	}
	transcriptRes := make([]childTranscriptResult, len(ordered))
	// Only read child transcript files on disk for running/waiting subagents,
	// subagents lacking DB metadata, or the 3 most recent historical children;
	// older finished children already have status/title/steps in SQLite and full
	// transcripts load on demand via GET /api/sessions/{id}/subagents/{subid}.
	recentCutoffIdx := len(ordered) - 3
	if recentCutoffIdx < 0 {
		recentCutoffIdx = 0
	}
	var toRead []int
	for idx, c := range ordered {
		locked := isAgySessionLockedInBaseWithLocks(base, c.info.ID, procLocks)
		dbActive := isDBStatusRunning(c.dbStatus) || c.dbNotIdle || c.dbWaiting || locked
		if !c.hasDB || dbActive || idx >= recentCutoffIdx {
			toRead = append(toRead, idx)
		}
	}
	if len(toRead) <= 1 {
		for _, idx := range toRead {
			sum, ok := readChildTranscriptSummary(base, ordered[idx].info.ID)
			transcriptRes[idx] = childTranscriptResult{sum: sum, ok: ok}
		}
	} else {
		workers := 4
		if len(toRead) < workers {
			workers = len(toRead)
		}
		jobs := make(chan int, len(toRead))
		for _, idx := range toRead {
			jobs <- idx
		}
		close(jobs)
		var rwg sync.WaitGroup
		rwg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer rwg.Done()
				for idx := range jobs {
					sum, ok := readChildTranscriptSummary(base, ordered[idx].info.ID)
					transcriptRes[idx] = childTranscriptResult{sum: sum, ok: ok}
				}
			}()
		}
		rwg.Wait()
	}

	for idx, c := range ordered {
		info := c.info
		sum, hasTranscript := transcriptRes[idx].sum, transcriptRes[idx].ok
		if hasTranscript {
			if !sum.StartedAt.IsZero() {
				info.StartedAt = sum.StartedAt
			}
			if !sum.UpdatedAt.IsZero() {
				info.UpdatedAt = sum.UpdatedAt
			}
			if sum.Model != "" {
				info.Model = sum.Model
			}
			if sum.StepCount > info.StepCount {
				info.StepCount = sum.StepCount
			}
			if sum.CurrentActivity != "" {
				info.CurrentActivity = sum.CurrentActivity
			}
			if sum.LatestOutput != "" {
				info.LatestOutput = sum.LatestOutput
			}
			if sum.Error != "" {
				info.Error = sum.Error
			}
			info.Tools = sum.Tools
		} else if c.dbPreview != "" && info.CurrentActivity == "" {
			info.CurrentActivity = firstLineTitle(c.dbPreview, 120)
		}
		if !c.dbUpdatedAt.IsZero() && (info.UpdatedAt.IsZero() || c.dbUpdatedAt.After(info.UpdatedAt)) {
			info.UpdatedAt = c.dbUpdatedAt
		}
		if info.StartedAt.IsZero() {
			info.StartedAt = info.UpdatedAt
		}

		locked := isAgySessionLockedInBaseWithLocks(base, info.ID, procLocks)

		switch {
		case c.dbKilled || strings.Contains(strings.ToUpper(c.dbStatus), "CANCEL"):
			info.Status = "cancelled"
		case isDBStatusRunning(c.dbStatus) || c.dbNotIdle || locked:
			info.Status = "running"
		case c.dbWaiting:
			info.Status = "waiting"
		case hasTranscript && sum.LastRecordType == "ERROR_MESSAGE" && info.Error != "":
			info.Status = "error"
		case !c.hasDB && (!hasTranscript || sum.StepCount == 0 || sum.LastRecordType == "" || sum.LastRecordType == "USER_INPUT" || sum.PendingTool):
			// Newly spawned subagent before DB row or first planner response flush.
			info.Status = "running"
		default:
			info.Status = "done"
		}

		// Keep parent session payloads lean: finished/cancelled subagents omit
		// detailed tool arrays here since full transcripts load on demand.
		if info.Status != "running" && info.Status != "waiting" {
			info.Tools = nil
			if len(info.Prompt) > 200 {
				info.Prompt = truncateRaw(info.Prompt, 200)
			}
			if len(info.LatestOutput) > 240 {
				info.LatestOutput = truncateRaw(info.LatestOutput, 240)
			}
		}

		if info.Role == "" {
			if info.TypeName != "" {
				info.Role = info.TypeName
			} else {
				shortID := info.ID
				if len(shortID) > 8 {
					shortID = shortID[:8]
				}
				info.Role = "Subagent " + shortID
			}
		}
		if info.CurrentActivity == "" {
			switch info.Status {
			case "running":
				info.CurrentActivity = "Starting…"
			case "waiting":
				info.CurrentActivity = "Waiting…"
			case "done":
				info.CurrentActivity = "Completed"
			case "cancelled":
				info.CurrentActivity = "Cancelled"
			case "error":
				info.CurrentActivity = "Failed"
			}
		}

		if !info.StartedAt.IsZero() {
			var dur time.Duration
			if info.Status == "running" || info.Status == "waiting" {
				dur = now.Sub(info.StartedAt)
			} else if !info.UpdatedAt.IsZero() && info.UpdatedAt.After(info.StartedAt) {
				dur = info.UpdatedAt.Sub(info.StartedAt)
			}
			if dur > 0 {
				info.ElapsedSec = int(dur.Seconds())
			}
		}

		out = append(out, info)
	}

	subagentRank := func(status string) int {
		switch status {
		case "running":
			return 0
		case "waiting":
			return 1
		case "error":
			return 2
		default:
			return 3
		}
	}
	subagentTime := func(s SubagentInfo) time.Time {
		if !s.UpdatedAt.IsZero() {
			return s.UpdatedAt
		}
		return s.StartedAt
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := subagentRank(out[i].Status), subagentRank(out[j].Status)
		if ri != rj {
			return ri < rj
		}
		ti, tj := subagentTime(out[i]), subagentTime(out[j])
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// subagentsMeaningfullyEqual compares two SubagentInfo slices ignoring ElapsedSec
// so SSE broadcasts only fire when subagent state, steps, or activity actually change.
func subagentsMeaningfullyEqual(a, b []SubagentInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.ID != y.ID || x.Role != y.Role || x.TypeName != y.TypeName ||
			x.Model != y.Model || x.Status != y.Status || x.StepCount != y.StepCount ||
			x.CurrentActivity != y.CurrentActivity || x.LatestOutput != y.LatestOutput ||
			x.Error != y.Error || len(x.Tools) != len(y.Tools) {
			return false
		}
		for j := range x.Tools {
			if x.Tools[j] != y.Tools[j] {
				return false
			}
		}
	}
	return true
}
