package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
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
	"sync"
	"syscall"
	"time"
)

const (
	agySessionPrefix        = "agy-"
	untitledSessionTitle    = "Untitled session"
	maxAutoTitleLen         = 64
	defaultMessageLimit     = 40
	maxMessageLimit         = 500
	defaultMinProseMessages = 3
	maxAutoExpandMessages   = 200
)

type messageWindow struct {
	Messages   []Message
	Total      int
	HasMore    bool
	NextBefore int
	Start      int
	End        int
	Model      string
}

func computeWindowBounds(total, limit int, hasBefore bool, before int) (start, end int, hasMore bool, nextBefore int) {
	if limit <= 0 {
		limit = defaultMessageLimit
	}
	if limit > maxMessageLimit {
		limit = maxMessageLimit
	}
	end = total
	if hasBefore {
		end = before
		if end < 0 {
			end = 0
		}
		if end > total {
			end = total
		}
	}
	start = end - limit
	if start < 0 {
		start = 0
	}
	return start, end, start > 0, start
}

// expandWindowStartForProse walks start backwards from [start, end) so the
// returned window includes at least minProse actual non-tool messages (and at
// least 1 assistant prose message when available within maxAutoExpandMessages).
// If the soft cap is reached with 0 prose messages, it keeps scanning up to
// maxMessageLimit so at least 1 actual message is shown instead of a wall of
// collapsed tool runs.
func expandWindowStartForProse(start, end, minProse int, hasProse func(i int) (prose, assistantProse bool)) int {
	if minProse <= 0 || start <= 0 || start >= end {
		return start
	}
	proseCount := 0
	assistantCount := 0
	for i := start; i < end; i++ {
		p, a := hasProse(i)
		if p {
			proseCount++
		}
		if a {
			assistantCount++
		}
	}
	if proseCount >= minProse && assistantCount >= 1 {
		return start
	}
	softFloor := end - maxAutoExpandMessages
	if softFloor < 0 {
		softFloor = 0
	}
	hardFloor := end - maxMessageLimit
	if hardFloor < 0 {
		hardFloor = 0
	}
	for start > hardFloor {
		if proseCount >= minProse && assistantCount >= 1 {
			break
		}
		if start <= softFloor && proseCount >= 1 {
			break
		}
		start--
		p, a := hasProse(start)
		if p {
			proseCount++
		}
		if a {
			assistantCount++
		}
	}
	return start
}

type byteSpan struct {
	off    int64
	length int
}

type transcriptMsgSpan struct {
	userAt          int64
	createdAt       int64
	promptHash      uint64
	local           bool
	hasText         bool
	isAssistantText bool
	isStopped       bool
	oversized       bool
	main            byteSpan
	generics        []byteSpan
}

func cloneTranscriptSpans(src []transcriptMsgSpan) []transcriptMsgSpan {
	dst := make([]transcriptMsgSpan, len(src))
	for i, sp := range src {
		sp.generics = append([]byteSpan(nil), sp.generics...)
		dst[i] = sp
	}
	return dst
}

type transcriptIndexEntry struct {
	path         string
	size         int64
	modNano      int64
	lastHasTools bool
	spans        []transcriptMsgSpan
}

type promptCacheEntry struct {
	size    int64
	modNano int64
	prompt  string
}

type annotationTitleCacheEntry struct {
	size    int64
	modNano int64
	title   string
}

var (
	transcriptCacheMu sync.Mutex
	transcriptCache   []transcriptIndexEntry

	firstPromptCacheMu sync.Mutex
	firstPromptCache   = make(map[string]promptCacheEntry)

	annotationTitleCacheMu sync.Mutex
	annotationTitleCache   = make(map[string]annotationTitleCacheEntry)

	sqliteSummariesCacheMu sync.Mutex
	sqliteSummariesCache   = make(map[string][]agySummaryRow)

	lockedParentsCacheMu sync.Mutex
	lockedParentsCache   = make(map[string]map[string]bool)

	agyServiceHTTPClient = &http.Client{
		Timeout: 1500 * time.Millisecond,
		Transport: &http.Transport{
			MaxIdleConns:        4,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     60 * time.Second,
		},
	}
)

// sqliteDBStatKey returns a cache key reflecting both the SQLite database file
// and its companion WAL file (if present) so cached query results invalidate
// immediately on any write without spawning sqlite3 on unchanged data.
func sqliteDBStatKey(dbPath string) (string, bool) {
	info, err := os.Stat(dbPath)
	if err != nil {
		return "", false
	}
	var walSize, walMod int64
	if walInfo, werr := os.Stat(dbPath + "-wal"); werr == nil {
		walSize = walInfo.Size()
		walMod = walInfo.ModTime().UnixNano()
	}
	return fmt.Sprintf("%s|%d|%d|%d|%d", dbPath, info.Size(), info.ModTime().UnixNano(), walSize, walMod), true
}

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

	res, err := agyServiceHTTPClient.Do(req)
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
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	size := info.Size()
	modNano := info.ModTime().UnixNano()

	annotationTitleCacheMu.Lock()
	if cached, ok := annotationTitleCache[path]; ok && cached.size == size && cached.modNano == modNano {
		annotationTitleCacheMu.Unlock()
		return cached.title
	}
	annotationTitleCacheMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 64*1024))
	if err != nil {
		return ""
	}
	title := parsePbtxtTitle(string(raw))

	annotationTitleCacheMu.Lock()
	if len(annotationTitleCache) >= 512 {
		dropped := 0
		for k := range annotationTitleCache {
			if k == path {
				continue
			}
			delete(annotationTitleCache, k)
			dropped++
			if dropped >= 256 {
				break
			}
		}
	}
	annotationTitleCache[path] = annotationTitleCacheEntry{
		size:    size,
		modNano: modNano,
		title:   title,
	}
	annotationTitleCacheMu.Unlock()
	return title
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

func linuxDevMajor(dev uint64) uint64 {
	return ((dev >> 8) & 0xfff) | ((dev >> 32) &^ 0xfff)
}

func linuxDevMinor(dev uint64) uint64 {
	return (dev & 0xff) | ((dev >> 12) &^ 0xff)
}

func devInodeKey(dev, ino uint64) string {
	return fmt.Sprintf("%02x:%02x:%d", linuxDevMajor(dev), linuxDevMinor(dev), ino)
}

// procStatParentAndGroup returns (ppid, pgrp, ok) from Linux /proc/<pid>/stat.
func procStatParentAndGroup(pid int) (int, int, bool) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, false
	}
	// comm field is wrapped in parentheses and may contain spaces/parens.
	endComm := bytes.LastIndexByte(raw, ')')
	if endComm < 0 || endComm+2 >= len(raw) {
		return 0, 0, false
	}
	rest := strings.Fields(string(raw[endComm+2:]))
	// After ") ": state(0), ppid(1), pgrp(2), ...
	if len(rest) < 3 {
		return 0, 0, false
	}
	ppid, err1 := strconv.Atoi(rest[1])
	pgrp, err2 := strconv.Atoi(rest[2])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return ppid, pgrp, true
}

func isIgnoredProcLockPID(pid int, ignorePIDs map[int]bool) bool {
	if len(ignorePIDs) == 0 {
		return false
	}
	if ignorePIDs[pid] {
		return true
	}
	if ppid, pgrp, ok := procStatParentAndGroup(pid); ok {
		if ignorePIDs[ppid] || ignorePIDs[pgrp] {
			return true
		}
	}
	return false
}

// parseProcLocksWithHolders parses Linux /proc/locks content and returns:
//   - active: inode keys locked by any PID not ignored by ignorePIDs
//   - ignoredOnly: inode keys locked ONLY by ignored PIDs (excluding os.Getpid())
func parseProcLocksWithHolders(raw []byte, ignorePIDs map[int]bool) (active map[string]bool, ignoredOnly map[string]bool) {
	selfPID := os.Getpid()
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		// Format: "88: POSIX ADVISORY READ 3445297 08:02:9994201 1073741826 1073742335"
		if len(fields) < 6 {
			continue
		}
		pid, err := strconv.Atoi(fields[4])
		if err != nil || pid <= 0 {
			continue
		}
		inodeSpec := fields[5]
		if strings.Count(inodeSpec, ":") != 2 {
			continue
		}
		if isIgnoredProcLockPID(pid, ignorePIDs) {
			if pid != selfPID {
				if ignoredOnly == nil {
					ignoredOnly = make(map[string]bool)
				}
				ignoredOnly[inodeSpec] = true
			}
			continue
		}
		if active == nil {
			active = make(map[string]bool)
		}
		active[inodeSpec] = true
	}
	for k := range active {
		delete(ignoredOnly, k)
	}
	return active, ignoredOnly
}

// parseProcLocks parses Linux /proc/locks content and returns a set of
// "MM:mm:inode" keys currently locked by any PID not in ignorePIDs.
func parseProcLocks(raw []byte, ignorePIDs map[int]bool) map[string]bool {
	active, _ := parseProcLocksWithHolders(raw, ignorePIDs)
	return active
}

func readProcLocks(ignorePIDs map[int]bool) map[string]bool {
	raw, err := os.ReadFile("/proc/locks")
	if err != nil {
		return nil
	}
	return parseProcLocks(raw, ignorePIDs)
}

func readProcLocksDetailed(ignorePIDs map[int]bool) (active map[string]bool, ignoredOnly map[string]bool) {
	raw, err := os.ReadFile("/proc/locks")
	if err != nil {
		return nil, nil
	}
	return parseProcLocksWithHolders(raw, ignorePIDs)
}

func isAgyDBLockedInProcLocks(base, externalID string, lockedInodes map[string]bool) bool {
	if base == "" || len(lockedInodes) == 0 || !safeIDRe.MatchString(externalID) || strings.Contains(externalID, "..") {
		return false
	}
	convDir := filepath.Join(base, "conversations")
	dbPath := filepath.Join(convDir, externalID+".db")
	if !pathWithin(dbPath, convDir) {
		return false
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return false
	}
	return lockedInodes[devInodeKey(uint64(st.Dev), uint64(st.Ino))]
}

// lockedAgyParentIDs finds any conversation IDs in <base>/conversations/*.db
// currently locked in procLocks and returns their parent/spawner conversation
// IDs from conversation_summaries.db so a parent conversation waiting on a live
// terminal subagent also reports open_in_terminal=true.
func lockedAgyParentIDs(ctx context.Context, base string, procLocks map[string]bool) map[string]bool {
	if base == "" || len(procLocks) == 0 {
		return nil
	}
	convDir := filepath.Join(base, "conversations")
	entries, err := os.ReadDir(convDir)
	if err != nil {
		return nil
	}
	var lockedIDs []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".db") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".db")
		if !safeIDRe.MatchString(id) || strings.ContainsAny(id, "'\"\\") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st == nil {
			continue
		}
		if procLocks[devInodeKey(uint64(st.Dev), uint64(st.Ino))] {
			lockedIDs = append(lockedIDs, id)
		}
	}
	if len(lockedIDs) == 0 {
		return nil
	}
	sort.Strings(lockedIDs)
	dbPath := filepath.Join(base, "conversation_summaries.db")
	dbKey, ok := sqliteDBStatKey(dbPath)
	if !ok {
		return nil
	}
	cacheKey := dbKey + "|" + strings.Join(lockedIDs, ",")
	lockedParentsCacheMu.Lock()
	if cached, hit := lockedParentsCache[cacheKey]; hit {
		lockedParentsCacheMu.Unlock()
		if len(cached) == 0 {
			return nil
		}
		cp := make(map[string]bool, len(cached))
		for k, v := range cached {
			cp[k] = v
		}
		return cp
	}
	lockedParentsCacheMu.Unlock()

	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		return nil
	}
	quoted := make([]string, 0, len(lockedIDs))
	for _, id := range lockedIDs {
		quoted = append(quoted, "'"+id+"'")
	}
	qctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	query := "SELECT COALESCE(parent_conversation_id, '') AS parent_id, " +
		"COALESCE(spawner_conversation_id, '') AS spawner_id " +
		"FROM conversation_summaries WHERE conversation_id IN (" + strings.Join(quoted, ",") + ");"
	cmd := filteredCommand(qctx, sqliteBin, "-readonly", "-cmd", ".timeout 1000", "-json", dbPath, query)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	parents := make(map[string]bool)
	if len(strings.TrimSpace(string(out))) > 0 {
		var rows []struct {
			ParentID  string `json:"parent_id"`
			SpawnerID string `json:"spawner_id"`
		}
		if err := json.Unmarshal(out, &rows); err != nil {
			return nil
		}
		for _, r := range rows {
			if safeIDRe.MatchString(r.ParentID) {
				parents[r.ParentID] = true
			}
			if safeIDRe.MatchString(r.SpawnerID) {
				parents[r.SpawnerID] = true
			}
		}
	}
	lockedParentsCacheMu.Lock()
	if len(lockedParentsCache) >= 32 {
		lockedParentsCache = make(map[string]map[string]bool)
	}
	stored := make(map[string]bool, len(parents))
	for k, v := range parents {
		stored[k] = v
	}
	lockedParentsCache[cacheKey] = stored
	lockedParentsCacheMu.Unlock()
	if len(parents) == 0 {
		return nil
	}
	return parents
}

// isAgySessionLocked reports whether a live CLI process currently holds an
// exclusive advisory flock on presence/<id>.lock or a POSIX advisory lock on
// conversations/<id>.db in /proc/locks.
func isAgySessionLocked(externalID string) bool {
	return isAgySessionLockedInBase(agyBaseDir(), externalID)
}

func isAgySessionLockedInBase(base, externalID string) bool {
	return isAgySessionLockedInBaseWithLocks(base, externalID, nil)
}

func isAgySessionLockedInBaseWithLocks(base, externalID string, procLocks map[string]bool) bool {
	return isAgySessionLockedDetailed(base, externalID, procLocks, nil)
}

func isAgySessionLockedDetailed(base, externalID string, procLocks, ignoredOnlyLocks map[string]bool) bool {
	if base == "" || !safeIDRe.MatchString(externalID) || strings.Contains(externalID, "..") {
		return false
	}
	presenceDir := filepath.Join(base, "presence")
	lockPath := filepath.Join(presenceDir, externalID+".lock")
	if pathWithin(lockPath, presenceDir) {
		skipFlock := false
		if len(ignoredOnlyLocks) > 0 {
			if info, err := os.Stat(lockPath); err == nil {
				if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
					if ignoredOnlyLocks[devInodeKey(uint64(st.Dev), uint64(st.Ino))] {
						skipFlock = true
					}
				}
			}
		}
		if !skipFlock {
			if f, err := os.Open(lockPath); err == nil {
				err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
				if err != nil {
					_ = f.Close()
					if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
						return true
					}
				} else {
					_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
					_ = f.Close()
				}
			}
		}
	}
	if procLocks == nil && ignoredOnlyLocks == nil {
		procLocks = readProcLocks(map[int]bool{os.Getpid(): true})
	}
	return isAgyDBLockedInProcLocks(base, externalID, procLocks)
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
			var activeAt *time.Time
			if userAt := validAgyTimestamp(r.LastUserInput); !userAt.IsZero() {
				activeAt = &userAt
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
				ActiveAt:   activeAt,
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
	LastUserInput string `json:"last_user_input_time"`
}

func validAgyTimestamp(raw string) time.Time {
	t := parseAgyTime(raw)
	if t.IsZero() || t.Year() <= 1 {
		return time.Time{}
	}
	return t
}

func runAgySummarySQLiteQuery(ctx context.Context, sqliteBin, dbPath, queryWithUserInput, queryLegacy string) ([]agySummaryRow, bool) {
	for _, query := range []string{queryWithUserInput, queryLegacy} {
		cmd := filteredCommand(ctx, sqliteBin, "-readonly", "-cmd", ".timeout 1000", "-json", dbPath, query)
		out, err := cmd.Output()
		if err != nil {
			continue
		}
		if len(strings.TrimSpace(string(out))) == 0 {
			return nil, false
		}
		var rows []agySummaryRow
		if err := json.Unmarshal(out, &rows); err != nil {
			return nil, false
		}
		return rows, true
	}
	return nil, false
}

func queryAgySummariesSQLite(ctx context.Context, base string, limit int) ([]agySummaryRow, bool) {
	dbPath := filepath.Join(base, "conversation_summaries.db")
	dbKey, ok := sqliteDBStatKey(dbPath)
	if !ok {
		return nil, false
	}
	cacheKey := dbKey + "|" + itoa(limit)
	sqliteSummariesCacheMu.Lock()
	if cached, hit := sqliteSummariesCache[cacheKey]; hit {
		sqliteSummariesCacheMu.Unlock()
		return append([]agySummaryRow(nil), cached...), true
	}
	sqliteSummariesCacheMu.Unlock()

	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		return nil, false
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	whereSuffix := "FROM conversation_summaries " +
		"WHERE COALESCE(non_top_level, 0) = 0 " +
		"AND COALESCE(nesting_depth, 0) = 0 " +
		"AND COALESCE(parent_conversation_id, '') = '' " +
		"AND COALESCE(spawner_conversation_id, '') = '' " +
		"AND COALESCE(killed, 0) = 0 " +
		"ORDER BY last_modified_time DESC LIMIT " + itoa(limit) + ";"
	queryWithUserInput := "SELECT conversation_id AS id, " +
		"COALESCE(title, '') AS title, " +
		"COALESCE(preview, '') AS preview, " +
		"COALESCE(workspace_uris, '') AS workspace_uris, " +
		"COALESCE(last_modified_time, '') AS last_modified_time, " +
		"COALESCE(last_user_input_time, '') AS last_user_input_time " +
		whereSuffix
	queryLegacy := "SELECT conversation_id AS id, " +
		"COALESCE(title, '') AS title, " +
		"COALESCE(preview, '') AS preview, " +
		"COALESCE(workspace_uris, '') AS workspace_uris, " +
		"COALESCE(last_modified_time, '') AS last_modified_time " +
		whereSuffix
	rows, ok := runAgySummarySQLiteQuery(qctx, sqliteBin, dbPath, queryWithUserInput, queryLegacy)
	if !ok {
		return nil, false
	}
	sqliteSummariesCacheMu.Lock()
	if len(sqliteSummariesCache) >= 16 {
		sqliteSummariesCache = make(map[string][]agySummaryRow)
	}
	sqliteSummariesCache[cacheKey] = append([]agySummaryRow(nil), rows...)
	sqliteSummariesCacheMu.Unlock()
	return rows, true
}

var (
	sqliteSummaryByIDCacheMu sync.Mutex
	sqliteSummaryByIDCache   = make(map[string]agySummaryRow)
)

// lookupAgySummaryByID looks up a single conversation's summary row without
// scanning all 50 conversations in SQLite or reading unrelated annotations.
func lookupAgySummaryByID(ctx context.Context, base, extID string, svcTitles map[string]agyServiceMeta) (Session, bool) {
	if base == "" || !safeIDRe.MatchString(extID) || strings.ContainsAny(extID, "'\"\\") {
		return Session{}, false
	}
	dbPath := filepath.Join(base, "conversation_summaries.db")
	dbKey, ok := sqliteDBStatKey(dbPath)
	if !ok {
		return Session{}, false
	}
	toSession := func(r agySummaryRow) Session {
		title := resolveAgyTitleWithService(base, r.ID, r.Title, r.Preview, svcTitles)
		cwd := parseFirstWorkspaceURI(r.WorkspaceURIs)
		ts := parseAgyTime(r.Modified)
		if ts.IsZero() {
			if sm, ok := svcTitles[r.ID]; ok && !sm.UpdatedAt.IsZero() {
				ts = sm.UpdatedAt
			}
		}
		var activeAt *time.Time
		if userAt := validAgyTimestamp(r.LastUserInput); !userAt.IsZero() {
			activeAt = &userAt
		}
		return Session{
			ID:         agySessionPrefix + r.ID,
			Harness:    "agy",
			ExternalID: r.ID,
			Cwd:        cwd,
			Title:      title,
			Source:     "agy-db",
			CreatedAt:  ts,
			UpdatedAt:  ts,
			ActiveAt:   activeAt,
		}
	}

	cacheKey := dbKey + "|" + extID
	sqliteSummaryByIDCacheMu.Lock()
	if cached, hit := sqliteSummaryByIDCache[cacheKey]; hit {
		sqliteSummaryByIDCacheMu.Unlock()
		return toSession(cached), true
	}
	sqliteSummaryByIDCacheMu.Unlock()

	// Reuse any already-cached list rows for this exact DB version before spawning sqlite3.
	sqliteSummariesCacheMu.Lock()
	for k, rows := range sqliteSummariesCache {
		if strings.HasPrefix(k, dbKey+"|") {
			for _, r := range rows {
				if r.ID == extID {
					sqliteSummariesCacheMu.Unlock()
					sqliteSummaryByIDCacheMu.Lock()
					if len(sqliteSummaryByIDCache) >= 128 {
						sqliteSummaryByIDCache = make(map[string]agySummaryRow)
					}
					sqliteSummaryByIDCache[cacheKey] = r
					sqliteSummaryByIDCacheMu.Unlock()
					return toSession(r), true
				}
			}
		}
	}
	sqliteSummariesCacheMu.Unlock()

	if sqliteBin, err := exec.LookPath("sqlite3"); err == nil {
		qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		whereSuffix := "FROM conversation_summaries WHERE conversation_id = '" + extID + "' LIMIT 1;"
		queryWithUserInput := "SELECT conversation_id AS id, " +
			"COALESCE(title, '') AS title, " +
			"COALESCE(preview, '') AS preview, " +
			"COALESCE(workspace_uris, '') AS workspace_uris, " +
			"COALESCE(last_modified_time, '') AS last_modified_time, " +
			"COALESCE(last_user_input_time, '') AS last_user_input_time " +
			whereSuffix
		queryLegacy := "SELECT conversation_id AS id, " +
			"COALESCE(title, '') AS title, " +
			"COALESCE(preview, '') AS preview, " +
			"COALESCE(workspace_uris, '') AS workspace_uris, " +
			"COALESCE(last_modified_time, '') AS last_modified_time " +
			whereSuffix
		if rows, ok := runAgySummarySQLiteQuery(qctx, sqliteBin, dbPath, queryWithUserInput, queryLegacy); ok && len(rows) > 0 {
			r := rows[0]
			sqliteSummaryByIDCacheMu.Lock()
			if len(sqliteSummaryByIDCache) >= 128 {
				sqliteSummaryByIDCache = make(map[string]agySummaryRow)
			}
			sqliteSummaryByIDCache[cacheKey] = r
			sqliteSummaryByIDCacheMu.Unlock()
			return toSession(r), true
		}
	}
	return Session{}, false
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
	type candidate struct {
		id string
		ts time.Time
	}
	cands := make([]candidate, 0, len(seen))
	for id, ts := range seen {
		cands = append(cands, candidate{id: id, ts: ts})
	}
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].ts.Equal(cands[j].ts) {
			return cands[i].ts.After(cands[j].ts)
		}
		return cands[i].id < cands[j].id
	})
	capOut := limit
	if capOut <= 0 || capOut > len(cands) {
		capOut = len(cands)
	}
	result := make([]Session, 0, capOut)
	for _, c := range cands {
		if limit > 0 && len(result) >= limit {
			break
		}
		// Only include conversations with an annotation title, service entry, or transcript.
		title := resolveAgyTitleWithService(base, c.id, "", "", svcTitles)
		if title == untitledSessionTitle {
			if _, ok := svcTitles[c.id]; !ok {
				continue
			}
		}
		result = append(result, Session{
			ID:         agySessionPrefix + c.id,
			Harness:    "agy",
			ExternalID: c.id,
			Title:      title,
			Source:     "agy-db",
			CreatedAt:  c.ts,
			UpdatedAt:  c.ts,
		})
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

const maxJSONLLineBytes = 4 * 1024 * 1024

// readBoundedLine reads one '\n'-terminated record from r without allocating
// more than maxBytes. Lines exceeding maxBytes are drained while preserving
// totalLen and endedNL so callers keep accurate byte offsets.
func readBoundedLine(r *bufio.Reader, maxBytes int) (line []byte, totalLen int64, endedNL bool, tooLong bool, err error) {
	var buf []byte
	for {
		frag, readErr := r.ReadSlice('\n')
		totalLen += int64(len(frag))
		if len(frag) > 0 && frag[len(frag)-1] == '\n' {
			endedNL = true
		}
		if !tooLong {
			if len(buf)+len(frag) > maxBytes {
				tooLong = true
				buf = nil
			} else if readErr == nil && len(buf) == 0 {
				buf = make([]byte, len(frag))
				copy(buf, frag)
			} else if len(frag) > 0 {
				buf = append(buf, frag...)
			}
		}
		if readErr == bufio.ErrBufferFull {
			continue
		}
		if tooLong {
			return nil, totalLen, endedNL, true, readErr
		}
		return buf, totalLen, endedNL, false, readErr
	}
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
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	modNano := info.ModTime().UnixNano()
	firstPromptCacheMu.Lock()
	if cached, ok := firstPromptCache[path]; ok && cached.size == info.Size() && cached.modNano == modNano {
		firstPromptCacheMu.Unlock()
		return cached.prompt
	}
	firstPromptCacheMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	var found string
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		raw, _, _, tooLong, readErr := readBoundedLine(reader, maxJSONLLineBytes)
		if !tooLong {
			line := bytes.TrimSpace(raw)
			if len(line) > 0 && extractTopLevelJSONString(line, "type") == "USER_INPUT" {
				var rec struct {
					Content string `json:"content"`
				}
				if json.Unmarshal(line, &rec) == nil {
					if text := unwrapUserRequest(rec.Content); text != "" {
						clean, imgs := extractAttachedUploads(text)
						if clean != "" {
							found = clean
						} else if len(imgs) > 0 {
							found = "Attached image"
						} else {
							found = text
						}
						break
					}
				}
			}
		}
		if readErr != nil {
			break
		}
	}

	firstPromptCacheMu.Lock()
	if len(firstPromptCache) >= 128 {
		firstPromptCache = make(map[string]promptCacheEntry)
	}
	firstPromptCache[path] = promptCacheEntry{
		size:    info.Size(),
		modNano: modNano,
		prompt:  found,
	}
	firstPromptCacheMu.Unlock()
	return found
}

// extractTopLevelJSONString scans a single JSON object line at depth 1 for a
// string field named wantKey without decoding nested objects or large values
// that appear after wantKey. Returns "" if missing or non-string.
func extractTopLevelJSONString(line []byte, wantKey string) string {
	n := len(line)
	i := 0
	for i < n && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= n || line[i] != '{' {
		return ""
	}
	i++
	for i < n {
		for i < n && (line[i] == ' ' || line[i] == '\t' || line[i] == ',') {
			i++
		}
		if i >= n || line[i] == '}' {
			return ""
		}
		if line[i] != '"' {
			return ""
		}
		keyStart := i + 1
		i++
		keyEsc := false
		for i < n {
			if line[i] == '\\' {
				keyEsc = true
				i += 2
				continue
			}
			if line[i] == '"' {
				break
			}
			i++
		}
		if i >= n {
			return ""
		}
		keyEnd := i
		i++ // skip closing quote
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n || line[i] != ':' {
			return ""
		}
		i++
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n {
			return ""
		}
		matched := !keyEsc && keyEnd-keyStart == len(wantKey) && string(line[keyStart:keyEnd]) == wantKey
		if line[i] == '"' {
			valStart := i + 1
			i++
			valEsc := false
			for i < n {
				if line[i] == '\\' {
					valEsc = true
					i += 2
					continue
				}
				if line[i] == '"' {
					break
				}
				i++
			}
			if i >= n {
				return ""
			}
			valEnd := i
			i++
			if matched {
				if !valEsc {
					return string(line[valStart:valEnd])
				}
				var decoded string
				if json.Unmarshal(line[valStart-1:valEnd+1], &decoded) == nil {
					return decoded
				}
				return ""
			}
			continue
		}
		if matched {
			return ""
		}
		// Skip non-string value (object, array, number, bool, null).
		if line[i] == '{' || line[i] == '[' {
			depth := 1
			i++
			for i < n && depth > 0 {
				switch line[i] {
				case '"':
					i++
					for i < n {
						if line[i] == '\\' {
							i += 2
							continue
						}
						if line[i] == '"' {
							break
						}
						i++
					}
				case '{', '[':
					depth++
				case '}', ']':
					depth--
				}
				i++
			}
		} else {
			for i < n && line[i] != ',' && line[i] != '}' {
				i++
			}
		}
	}
	return ""
}

func transcriptPathForBase(base, conversationID string) (string, error) {
	if !safeIDRe.MatchString(conversationID) || strings.Contains(conversationID, "..") {
		return "", errors.New("invalid conversation id")
	}
	if base == "" {
		return "", errors.New("home directory unavailable")
	}
	brainDir := filepath.Join(base, "brain")
	path := filepath.Join(brainDir, conversationID, ".system_generated", "logs", "transcript.jsonl")
	if !pathWithin(path, brainDir) {
		return "", errors.New("invalid transcript path")
	}
	return path, nil
}

func fullTranscriptPathForBase(base, conversationID string) (string, error) {
	compact, err := transcriptPathForBase(base, conversationID)
	if err != nil {
		return "", err
	}
	full := filepath.Join(filepath.Dir(compact), "transcript_full.jsonl")
	if info, serr := os.Stat(full); serr == nil && !info.IsDir() && info.Size() > 0 {
		return full, nil
	}
	return compact, nil
}

func getOrBuildTranscriptIndex(path string) ([]transcriptMsgSpan, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	size := info.Size()
	modNano := info.ModTime().UnixNano()

	var baseEntry *transcriptIndexEntry
	transcriptCacheMu.Lock()
	for idx, entry := range transcriptCache {
		if entry.path == path {
			if entry.size == size && entry.modNano == modNano {
				if idx > 0 {
					copy(transcriptCache[1:idx+1], transcriptCache[0:idx])
					transcriptCache[0] = entry
				}
				spans := append([]transcriptMsgSpan(nil), entry.spans...)
				transcriptCacheMu.Unlock()
				return spans, nil
			}
			if size > entry.size && modNano >= entry.modNano {
				// Append-only growth: clone existing spans and scan only the appended tail.
				baseEntry = &transcriptIndexEntry{
					path:         entry.path,
					size:         entry.size,
					modNano:      entry.modNano,
					lastHasTools: entry.lastHasTools,
					spans:        cloneTranscriptSpans(entry.spans),
				}
			}
			break
		}
	}
	transcriptCacheMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var (
		offset       int64
		spans        []transcriptMsgSpan
		lastHasTools bool
	)
	if baseEntry != nil {
		if _, serr := f.Seek(baseEntry.size, io.SeekStart); serr == nil {
			offset = baseEntry.size
			spans = baseEntry.spans
			lastHasTools = baseEntry.lastHasTools
		}
	}
	reader := bufio.NewReaderSize(f, 128*1024)
	for {
		raw, totalLen, endedNL, tooLong, readErr := readBoundedLine(reader, maxJSONLLineBytes)
		if totalLen > 0 {
			// Never advance cached offset past a partial trailing line being flushed concurrently.
			if readErr != nil && errors.Is(readErr, io.EOF) && !endedNL {
				break
			}
			if tooLong {
				var head [4096]byte
				if n, _ := f.ReadAt(head[:], offset); n > 0 {
					typ := extractTopLevelJSONString(bytes.TrimSpace(head[:n]), "type")
					switch typ {
					case "GENERIC":
						if lastHasTools && len(spans) > 0 {
							spans[len(spans)-1].generics = append(spans[len(spans)-1].generics, byteSpan{
								off:    offset,
								length: -1, // sentinel: oversized GENERIC placeholder
							})
						}
					case "USER_INPUT", "PLANNER_RESPONSE", "ERROR_MESSAGE":
						lastHasTools = false
					}
				}
			} else {
				lineLen := int(totalLen)
				trimmed := bytes.TrimSpace(raw)
				if len(trimmed) > 0 {
					typ := extractTopLevelJSONString(trimmed, "type")
					switch typ {
					case "USER_INPUT":
						var rec struct {
							CreatedAt string `json:"created_at"`
							Content   string `json:"content"`
						}
						if json.Unmarshal(trimmed, &rec) == nil && strings.TrimSpace(unwrapUserRequest(rec.Content)) != "" {
							ts := parseAgyUnixNano(rec.CreatedAt)
							spans = append(spans, transcriptMsgSpan{
								promptHash: agyPromptHash(unwrapUserRequest(rec.Content)),
								userAt:     ts,
								createdAt:  ts,
								hasText:    true,
								main:       byteSpan{off: offset, length: lineLen},
							})
							lastHasTools = false
						}
					case "PLANNER_RESPONSE":
						var rec struct {
							CreatedAt string            `json:"created_at"`
							Content   string            `json:"content"`
							Thinking  string            `json:"thinking"`
							ToolCalls []json.RawMessage `json:"tool_calls"`
						}
						if json.Unmarshal(trimmed, &rec) == nil && (rec.Content != "" || rec.Thinking != "" || len(rec.ToolCalls) > 0) {
							hasText := strings.TrimSpace(rec.Content) != ""
							spans = append(spans, transcriptMsgSpan{
								createdAt:       parseAgyUnixNano(rec.CreatedAt),
								hasText:         hasText,
								isAssistantText: hasText,
								main:            byteSpan{off: offset, length: lineLen},
							})
							lastHasTools = len(rec.ToolCalls) > 0
						}
					case "GENERIC":
						if lastHasTools && len(spans) > 0 {
							spans[len(spans)-1].generics = append(spans[len(spans)-1].generics, byteSpan{
								off:    offset,
								length: lineLen,
							})
						}
					case "ERROR_MESSAGE":
						var rec struct {
							CreatedAt string          `json:"created_at"`
							Error     json.RawMessage `json:"error"`
						}
						if json.Unmarshal(trimmed, &rec) == nil && parseAgyErrorField(rec.Error) != "" {
							spans = append(spans, transcriptMsgSpan{
								createdAt: parseAgyUnixNano(rec.CreatedAt),
								hasText:   true,
								main:      byteSpan{off: offset, length: lineLen},
							})
							lastHasTools = false
						}
					}
				}
			}
			offset += totalLen
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, readErr
		}
	}

	transcriptCacheMu.Lock()
	// Replace any existing entry for path or insert at front (max 16 cached files).
	entry := transcriptIndexEntry{
		path:         path,
		size:         offset,
		modNano:      modNano,
		lastHasTools: lastHasTools,
		spans:        cloneTranscriptSpans(spans),
	}
	replaced := false
	for i := range transcriptCache {
		if transcriptCache[i].path == path {
			transcriptCache[i] = entry
			if i > 0 {
				copy(transcriptCache[1:i+1], transcriptCache[0:i])
				transcriptCache[0] = entry
			}
			replaced = true
			break
		}
	}
	if !replaced {
		const maxCachedTranscripts = 16
		if len(transcriptCache) >= maxCachedTranscripts {
			transcriptCache = append([]transcriptIndexEntry{entry}, transcriptCache[:maxCachedTranscripts-1]...)
		} else {
			transcriptCache = append([]transcriptIndexEntry{entry}, transcriptCache...)
		}
	}
	transcriptCacheMu.Unlock()
	return spans, nil
}

func decodeTranscriptSpan(f *os.File, sp transcriptMsgSpan, buf *[]byte) (Message, string, bool, error) {
	readSpan := func(b byteSpan) ([]byte, error) {
		if cap(*buf) < b.length {
			*buf = make([]byte, b.length)
		}
		slice := (*buf)[:b.length]
		n, err := f.ReadAt(slice, b.off)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		return bytes.TrimSpace(slice[:n]), nil
	}

	raw, err := readSpan(sp.main)
	if err != nil || len(raw) == 0 {
		return Message{}, "", false, err
	}
	var rec struct {
		StepIndex       int             `json:"step_index"`
		Source          string          `json:"source"`
		Type            string          `json:"type"`
		CreatedAt       string          `json:"created_at"`
		Model           string          `json:"model"`
		Content         string          `json:"content"`
		Thinking        string          `json:"thinking"`
		Error           json.RawMessage `json:"error"`
		InputTokens     int64           `json:"input_tokens"`
		OutputTokens    int64           `json:"output_tokens"`
		CacheReadTokens int64           `json:"cache_read_tokens"`
		ToolCalls       []struct {
			Name string          `json:"name"`
			Args json.RawMessage `json:"args"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return Message{}, "", false, nil
	}
	ts := parseAgyTime(rec.CreatedAt)
	switch rec.Type {
	case "USER_INPUT":
		text, images := extractAttachedUploads(unwrapUserRequest(rec.Content))
		if strings.TrimSpace(text) == "" && len(images) == 0 {
			return Message{}, "", false, nil
		}
		return Message{
			ID:        "step-" + itoa(rec.StepIndex),
			Role:      "user",
			Text:      text,
			Images:    images,
			CreatedAt: ts,
		}, "", true, nil
	case "PLANNER_RESPONSE":
		model := strings.TrimSpace(rec.Model)
		var tools []ToolEntry
		for _, tc := range rec.ToolCalls {
			tools = append(tools, ToolEntry{
				Name:   tc.Name,
				Status: "done",
				Input:  truncateRaw(string(tc.Args), 600),
			})
		}
		var usage *Usage
		if rec.InputTokens > 0 || rec.OutputTokens > 0 || rec.CacheReadTokens > 0 {
			usage = &Usage{
				ContextTokens:   rec.InputTokens + rec.CacheReadTokens,
				InputTokens:     rec.InputTokens,
				OutputTokens:    rec.OutputTokens,
				CacheReadTokens: rec.CacheReadTokens,
				TotalTokens:     rec.InputTokens + rec.OutputTokens,
			}
		}
		if rec.Content == "" && rec.Thinking == "" && len(tools) == 0 {
			return Message{}, model, false, nil
		}
		if len(tools) > 0 && len(sp.generics) > 0 {
			toolIdx := 0
			for _, gsp := range sp.generics {
				if toolIdx >= len(tools) {
					break
				}
				if gsp.length < 0 {
					tools[toolIdx].Output = "[Output omitted: exceeded 4 MiB display limit]"
					toolIdx++
					continue
				}
				graw, gerr := readSpan(gsp)
				if gerr != nil || len(graw) == 0 {
					toolIdx++
					continue
				}
				var grec struct {
					Content string `json:"content"`
				}
				if json.Unmarshal(graw, &grec) != nil {
					toolIdx++
					continue
				}
				tools[toolIdx].Output = truncateRaw(grec.Content, 800)
				toolIdx++
			}
		}
		return Message{
			ID:        "step-" + itoa(rec.StepIndex),
			Role:      "assistant",
			Text:      rec.Content,
			Thinking:  rec.Thinking,
			Tools:     tools,
			Usage:     usage,
			CreatedAt: ts,
		}, model, true, nil
	case "ERROR_MESSAGE":
		errText := parseAgyErrorField(rec.Error)
		if errText == "" {
			return Message{}, "", false, nil
		}
		return Message{
			ID:        "step-" + itoa(rec.StepIndex),
			Role:      "error",
			Text:      errText,
			CreatedAt: ts,
		}, "", true, nil
	}
	return Message{}, "", false, nil
}

func readAgyTranscriptWindowFromBase(base, conversationID string, limit int, hasBefore bool, before int) (messageWindow, error) {
	return readManagedAgyWindowWithOptions(base, conversationID, limit, hasBefore, before, 0, time.Time{}, "", nil)
}

func readAgyTranscriptWindowWithProse(base, conversationID string, limit int, hasBefore bool, before int, minProse int) (messageWindow, error) {
	return readManagedAgyWindowWithOptions(base, conversationID, limit, hasBefore, before, minProse, time.Time{}, "", nil)
}

// Match prompts in the two in-memory indexes without retaining their text.
var promptSeed = maphash.MakeSeed()

func agyPromptHash(text string) uint64 {
	clean, _ := extractAttachedUploads(text)
	clean, _, _ = strings.Cut(clean, "Attached image file(s) — inspect using read_file:")
	clean, _, _ = strings.Cut(clean, "Attached document/file(s) — inspect using read_file:")
	return maphash.String(promptSeed, strings.TrimSpace(clean))
}

// The CLI may omit an interrupted turn entirely, or leave partial steps
// without a stop marker. Merge before pagination so page offsets stay stable.
// Keep other CLI turns, including work done outside the web app.
func mergeStoppedTurns(agy []transcriptMsgSpan, history []historySpan) []transcriptMsgSpan {
	var merged []transcriptMsgSpan
	pos := 0
	for i, sp := range history {
		if i == 0 || sp.stoppedAt == 0 || history[i-1].userAt == 0 {
			continue
		}
		start := history[i-1].userAt
		for pos < len(agy) && agy[pos].userAt <= sp.stoppedAt {
			// Other clients can add a prompt while this turn is running.
			// Replace only our own interrupted prompt and its partial steps.
			if agy[pos].userAt >= start && agy[pos].promptHash == history[i-1].promptHash {
				pos++
				for pos < len(agy) && agy[pos].userAt == 0 {
					pos++
				}
				break
			}
			merged = append(merged, agy[pos])
			pos++
		}
		end := i + 1
		if pos == len(agy) {
			// The transcript has not caught up with a correction yet.
			end = len(history)
		}
		for _, h := range history[i-1 : end] {
			merged = append(merged, transcriptMsgSpan{
				main:            h.byteSpan,
				local:           true,
				userAt:          h.userAt,
				createdAt:       h.createdAt,
				hasText:         h.hasText,
				isAssistantText: h.isAssistantText,
				isStopped:       h.stoppedAt != 0 || h.isStopped,
				oversized:       h.oversized,
			})
		}
		if end == len(history) {
			break
		}
	}
	if merged == nil {
		return agy
	}
	return append(merged, agy[pos:]...)
}

func trimInProgressAgySpans(spans []transcriptMsgSpan, cutoff time.Time) []transcriptMsgSpan {
	if cutoff.IsZero() || len(spans) == 0 {
		return spans
	}
	cutoffNano := cutoff.UnixNano()
	end := len(spans)
	for end > 0 {
		sp := spans[end-1]
		if sp.userAt != 0 || sp.isStopped {
			break
		}
		if sp.createdAt != 0 && sp.createdAt < cutoffNano {
			break
		}
		end--
	}
	return spans[:end]
}

// appendPendingLocalUserSpan appends the just-sent local user prompt while an
// active mbx-web turn is starting up and agy has not written USER_INPUT to
// transcript.jsonl yet. Once agy records the matching tail USER_INPUT, this is
// a no-op so the user message is never duplicated.
func appendPendingLocalUserSpan(spans []transcriptMsgSpan, history []historySpan, cutoff time.Time) []transcriptMsgSpan {
	if cutoff.IsZero() || len(history) == 0 {
		return spans
	}
	last := history[len(history)-1]
	cutoffNano := cutoff.UnixNano()
	if last.userAt == 0 || last.userAt < cutoffNano {
		return spans
	}
	if len(spans) > 0 {
		tail := spans[len(spans)-1]
		if tail.userAt >= cutoffNano && (tail.local || (last.promptHash != 0 && tail.promptHash == last.promptHash) || tail.userAt >= last.userAt) {
			return spans
		}
	}
	return append(spans, transcriptMsgSpan{
		main:       last.byteSpan,
		local:      true,
		userAt:     last.userAt,
		createdAt:  last.createdAt,
		promptHash: last.promptHash,
		hasText:    true,
		oversized:  last.oversized,
	})
}

func readManagedAgyWindow(base, conversationID string, limit int, hasBefore bool, before int, localPath string, history []historySpan) (messageWindow, error) {
	return readManagedAgyWindowWithOptions(base, conversationID, limit, hasBefore, before, 0, time.Time{}, localPath, history)
}

// latestAgyContextTokensAtOrBefore finds the most recent per-call PLANNER_RESPONSE
// context size (input_tokens + cache_read_tokens) in transcript_full.jsonl at or
// before maxNano (or the latest call when maxNano == 0).
func latestAgyContextTokensAtOrBefore(f *os.File, spans []transcriptMsgSpan, maxNano int64, buf *[]byte) int64 {
	for i := len(spans) - 1; i >= 0; i-- {
		sp := spans[i]
		if sp.local || sp.userAt != 0 {
			continue
		}
		if maxNano > 0 && sp.createdAt > maxNano {
			continue
		}
		msg, _, ok, err := decodeTranscriptSpan(f, sp, buf)
		if err != nil {
			return 0
		}
		if ok && msg.Role == "assistant" && msg.Usage != nil && msg.Usage.ContextTokens > 0 {
			return msg.Usage.ContextTokens
		}
	}
	return 0
}

// attachAgyContext resolves cumulative stream-json usage totals to the true
// single-call context size from the conversation's transcript_full.jsonl.
func attachAgyContext(base, externalID string, u *Usage) {
	if base == "" || externalID == "" || u == nil || u.ContextTokens > 0 {
		return
	}
	path, err := fullTranscriptPathForBase(base, externalID)
	if err != nil {
		return
	}
	spans, err := getOrBuildTranscriptIndex(path)
	if err != nil || len(spans) == 0 {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	var buf []byte
	if ctxTok := latestAgyContextTokensAtOrBefore(f, spans, 0, &buf); ctxTok > 0 {
		u.ContextTokens = ctxTok
	}
}

func readManagedAgyWindowWithOptions(base, conversationID string, limit int, hasBefore bool, before int, minProse int, inProgressCutoff time.Time, localPath string, history []historySpan) (messageWindow, error) {
	path, err := fullTranscriptPathForBase(base, conversationID)
	if err != nil {
		return messageWindow{}, err
	}
	rawSpans, err := getOrBuildTranscriptIndex(path)
	if err != nil {
		return messageWindow{}, err
	}
	spans := mergeStoppedTurns(rawSpans, history)
	if !hasBefore && !inProgressCutoff.IsZero() {
		spans = trimInProgressAgySpans(spans, inProgressCutoff)
		spans = appendPendingLocalUserSpan(spans, history, inProgressCutoff)
	}
	total := len(spans)
	start, end, _, _ := computeWindowBounds(total, limit, hasBefore, before)
	start = expandWindowStartForProse(start, end, minProse, func(i int) (bool, bool) {
		return spans[i].hasText, spans[i].isAssistantText
	})
	hasMore := start > 0
	nextBefore := start
	win := messageWindow{
		Messages:   make([]Message, 0, end-start),
		Total:      total,
		HasMore:    hasMore,
		NextBefore: nextBefore,
		Start:      start,
		End:        end,
	}
	if start >= end {
		return win, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return messageWindow{}, err
	}
	defer f.Close()

	var local *os.File
	var buf []byte
	for i := start; i < end; i++ {
		if spans[i].local {
			if local == nil {
				local, err = os.Open(localPath)
				if err != nil {
					return win, err
				}
				defer local.Close()
			}
			var msg Message
			sp := spans[i].main
			if spans[i].oversized {
				win.Messages = append(win.Messages, readOversizedHistoryPlaceholder(local, sp.off))
				continue
			}
			if err = json.NewDecoder(io.NewSectionReader(local, sp.off, int64(sp.length))).Decode(&msg); err != nil {
				return win, err
			}
			if msg.Role == "assistant" && msg.Usage != nil && msg.Usage.ContextTokens == 0 {
				var maxNano int64
				if !msg.CreatedAt.IsZero() {
					maxNano = msg.CreatedAt.Add(2 * time.Second).UnixNano()
				}
				if ctxTok := latestAgyContextTokensAtOrBefore(f, rawSpans, maxNano, &buf); ctxTok > 0 {
					msg.Usage.ContextTokens = ctxTok
				}
			}
			win.Messages = append(win.Messages, msg)
			continue
		}
		msg, model, ok, err := decodeTranscriptSpan(f, spans[i], &buf)
		if err != nil {
			return win, err
		}
		if model != "" {
			win.Model = model
		}
		if ok {
			win.Messages = append(win.Messages, msg)
		}
	}
	if win.Model == "" && start > 0 {
		for i := start - 1; i >= 0; i-- {
			if spans[i].local {
				continue
			}
			_, model, _, err := decodeTranscriptSpan(f, spans[i], &buf)
			if err != nil {
				break
			}
			if model != "" {
				win.Model = model
				break
			}
		}
	}
	return win, nil
}

func readAgyTranscriptLatestModelFromBase(base, conversationID string) string {
	path, err := fullTranscriptPathForBase(base, conversationID)
	if err != nil {
		return ""
	}
	spans, err := getOrBuildTranscriptIndex(path)
	if err != nil || len(spans) == 0 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var buf []byte
	for i := len(spans) - 1; i >= 0; i-- {
		_, model, _, err := decodeTranscriptSpan(f, spans[i], &buf)
		if err != nil {
			return ""
		}
		if model != "" {
			return model
		}
	}
	return ""
}

func readAgyTranscript(conversationID string) ([]Message, error) {
	return readAgyTranscriptFromBase(agyBaseDir(), conversationID)
}

func readAgyTranscriptFromBase(base, conversationID string) ([]Message, error) {
	path, err := transcriptPathForBase(base, conversationID)
	if err != nil {
		return nil, err
	}
	spans, err := getOrBuildTranscriptIndex(path)
	if err != nil {
		return nil, err
	}
	if len(spans) == 0 {
		return []Message{}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	msgs := make([]Message, 0, len(spans))
	var buf []byte
	for _, sp := range spans {
		msg, _, ok, err := decodeTranscriptSpan(f, sp, &buf)
		if err != nil {
			return msgs, err
		}
		if ok {
			msgs = append(msgs, msg)
		}
	}
	return msgs, nil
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

// extractAttachedUploads strips trailing canonical attachment sections written
// by FormatAttachmentPrompt from a USER_INPUT transcript entry and rebuilds
// ImageRef entries pointing at /api/uploads/{id} so user messages render as
// thumbnails/chips after a page reload instead of raw file paths.
func extractAttachedUploads(raw string) (string, []ImageRef) {
	const (
		imgHeader = "Attached image file(s) — inspect using read_file:"
		docHeader = "Attached document/file(s) — inspect using read_file:"
	)
	parseTailSection := func(text, header string) (string, []ImageRef, bool) {
		trimmed := strings.TrimRight(text, " \t\r\n")
		idx := strings.LastIndex(trimmed, header)
		if idx < 0 {
			return text, nil, false
		}
		// Header must start at line boundary.
		if idx > 0 && trimmed[idx-1] != '\n' {
			return text, nil, false
		}
		rest := trimmed[idx+len(header):]
		if rest == "" || (rest[0] != '\n' && rest[0] != '\r') {
			return text, nil, false
		}
		lines := strings.Split(strings.TrimSpace(rest), "\n")
		refs := make([]ImageRef, 0, len(lines))
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if !strings.HasPrefix(line, "- ") {
				return text, nil, false
			}
			p := strings.TrimSpace(strings.TrimPrefix(line, "- "))
			if p == "" || strings.ContainsAny(p, " \t") {
				return text, nil, false
			}
			id := filepath.Base(p)
			if filepath.Base(filepath.Dir(p)) != "uploads" || !uploadIDRe.MatchString(id) {
				return text, nil, false
			}
			refs = append(refs, ImageRef{
				ID:   id,
				URL:  "/api/uploads/" + id,
				Name: id,
				Mime: mimeForUploadID(id),
			})
		}
		if len(refs) == 0 {
			return text, nil, false
		}
		return strings.TrimRight(trimmed[:idx], " \t\r\n"), refs, true
	}

	cur := strings.TrimSpace(raw)
	var docRefs, imgRefs []ImageRef
	if next, refs, ok := parseTailSection(cur, docHeader); ok {
		cur = next
		docRefs = refs
	}
	if next, refs, ok := parseTailSection(cur, imgHeader); ok {
		cur = next
		imgRefs = refs
	}
	if len(imgRefs) == 0 && len(docRefs) == 0 {
		return cur, nil
	}
	all := make([]ImageRef, 0, len(imgRefs)+len(docRefs))
	all = append(all, imgRefs...)
	all = append(all, docRefs...)
	return cur, all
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

func parseAgyUnixNano(raw string) int64 {
	t := parseAgyTime(raw)
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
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
