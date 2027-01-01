package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	safeIDRe    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	safeModelRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,127}$`)
)

type modelOption struct {
	ID            string        `json:"id"`
	Label         string        `json:"label"`
	Efforts       []modelOption `json:"efforts,omitempty"`
	DefaultEffort string        `json:"default_effort,omitempty"`
}

func validateModelAndEffort(harness, model, effort string) (string, string, error) {
	model = strings.TrimSpace(model)
	effort = strings.TrimSpace(effort)
	switch harness {
	case "codex", "grok":
		if model != "" && !safeModelRe.MatchString(model) {
			return "", "", errors.New("invalid " + harness + " model")
		}
		if effort != "" && !safeIDRe.MatchString(effort) {
			return "", "", errors.New("invalid " + harness + " reasoning effort")
		}
		return model, effort, nil
	case "agy":
		if model != "" && (strings.HasPrefix(model, "-") || !safeModelRe.MatchString(model)) {
			return "", "", errors.New("invalid model")
		}
		if effort != "" {
			return "", "", errors.New("reasoning effort is only supported for codex and grok")
		}
		return model, "", nil
	default:
		return "", "", errors.New("harness must be agy, codex, or grok")
	}
}

func normalizeModelLabel(rawModel string, known []modelOption) string {
	raw := strings.TrimSpace(rawModel)
	if raw == "" {
		return ""
	}
	for _, opt := range known {
		if strings.EqualFold(opt.ID, raw) || strings.EqualFold(opt.Label, raw) {
			if strings.TrimSpace(opt.Label) != "" {
				return opt.Label
			}
			return opt.ID
		}
	}
	return raw
}

// Session tracks a local mbx-web chat thread and its CLI resume ID.
type Session struct {
	Activity         *TurnActivity `json:"activity,omitempty"`
	ID               string        `json:"id"`
	Harness          string        `json:"harness"` // "agy", "codex", or "grok"
	ExternalID       string        `json:"external_id,omitempty"`
	Cwd              string        `json:"cwd"`
	RepoRoot         string        `json:"repo_root,omitempty"`
	WorktreeBranch   string        `json:"worktree_branch,omitempty"`
	WorktreeRemoved  bool          `json:"worktree_removed,omitempty"`
	Model            string        `json:"model,omitempty"`
	ModelLabel       string        `json:"model_label,omitempty"`
	Effort           string        `json:"effort,omitempty"`
	Title            string        `json:"title"`
	Source           string        `json:"source,omitempty"` // "managed" or "agy-db"
	Archived         bool          `json:"archived,omitempty"`
	Empty            bool          `json:"empty,omitempty"`
	CreatedAt        time.Time     `json:"created_at"`
	UpdatedAt        time.Time     `json:"updated_at"`
	ActiveAt         *time.Time    `json:"active_at,omitempty"`
	Active           bool          `json:"active,omitempty"`
	OpenInTerminal   bool          `json:"open_in_terminal,omitempty"`
	QueuePaused      bool          `json:"queue_paused,omitempty"`
	QueuedCount      int           `json:"queued_count,omitempty"`
	RunningSubagents int           `json:"running_subagents,omitempty"`
}

// QueuedMessage holds a follow-up user turn queued behind an active run.
type QueuedMessage struct {
	ID        string     `json:"id"`
	Text      string     `json:"text"`
	ImageIDs  []string   `json:"image_ids,omitempty"`
	Images    []ImageRef `json:"images,omitempty"`
	Model     string     `json:"model,omitempty"`
	Effort    string     `json:"effort,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
}

// Usage captures token counts reported by a CLI harness.
type Usage struct {
	ContextTokens   int64 `json:"context_tokens,omitempty"`
	InputTokens     int64 `json:"input_tokens,omitempty"`
	OutputTokens    int64 `json:"output_tokens,omitempty"`
	ThinkingTokens  int64 `json:"thinking_tokens,omitempty"`
	CacheReadTokens int64 `json:"cache_read_tokens,omitempty"`
	TotalTokens     int64 `json:"total_tokens,omitempty"`
}

// ToolEntry records a single tool call or command summary inside a turn.
type ToolEntry struct {
	ID     string `json:"id,omitempty"`
	Name   string `json:"name"`
	Status string `json:"status,omitempty"`
	Input  string `json:"input,omitempty"`
	Output string `json:"output,omitempty"`
}

// ImageRef references an uploaded image attached to a user turn.
type ImageRef struct {
	ID   string `json:"id"`
	URL  string `json:"url"`
	Name string `json:"name,omitempty"`
	Mime string `json:"mime,omitempty"`
}

// Message is a persisted user, assistant, or error entry in history JSONL.
type Message struct {
	ID         string      `json:"id"`
	Role       string      `json:"role"` // "user", "assistant", "error"
	Text       string      `json:"text"`
	Thinking   string      `json:"thinking,omitempty"`
	Tools      []ToolEntry `json:"tools,omitempty"`
	Images     []ImageRef  `json:"images,omitempty"`
	Usage      *Usage      `json:"usage,omitempty"`
	StopReason string      `json:"stop_reason,omitempty"` // "cancelled", "server_restart"
	CreatedAt  time.Time   `json:"created_at"`
}

const maxHistoryLineBytes = 32 * 1024 * 1024

type historySpan struct {
	byteSpan
	userAt, stoppedAt int64 // Unix nanoseconds for merging stopped turns into AGY history.
	createdAt         int64
	promptHash        uint64
	hasText           bool
	isAssistantText   bool
	isStopped         bool
	oversized         bool
}

func readOversizedHistoryPlaceholder(f *os.File, off int64) Message {
	var head [4096]byte
	msg := Message{
		Role: "assistant",
		Text: "[Message omitted: exceeded 32 MiB display limit]",
	}
	if n, _ := f.ReadAt(head[:], off); n > 0 {
		trimmed := bytes.TrimSpace(head[:n])
		if id := extractTopLevelJSONString(trimmed, "id"); id != "" {
			msg.ID = id
		}
		if role := extractTopLevelJSONString(trimmed, "role"); role == "user" || role == "assistant" || role == "error" {
			msg.Role = role
		}
	}
	return msg
}

type historyIndexEntry struct {
	size          int64
	modNano       int64
	spans         []historySpan
	subagentTools []ToolEntry
}

// WorkspaceShortcut is a named direct workspace directory pinned in New chat
// without exposing its subdirectories as separate workspaces.
type WorkspaceShortcut struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// SessionStore persists sessions.json and per-session history JSONL files.
type SessionStore struct {
	mu              sync.RWMutex
	dataDir         string
	sessions        map[string]*Session
	allowedRoot     []string
	staticShortcuts []WorkspaceShortcut
	shortcutsFile   string

	histMu    sync.Mutex
	histIndex map[string]*historyIndexEntry
}

func parseWorkspacesFlag(raw string) ([]WorkspaceShortcut, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var out []WorkspaceShortcut
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, p, ok := strings.Cut(part, "=")
		name, p = strings.TrimSpace(name), strings.TrimSpace(p)
		if !ok || name == "" || p == "" {
			return nil, fmt.Errorf("expected name=path entry, got %q", part)
		}
		out = append(out, WorkspaceShortcut{Name: name, Path: p})
	}
	return out, nil
}

func loadWorkspacesFile(path string) ([]WorkspaceShortcut, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var list []WorkspaceShortcut
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	out := make([]WorkspaceShortcut, 0, len(list))
	for _, item := range list {
		name := strings.TrimSpace(item.Name)
		p := strings.TrimSpace(item.Path)
		if name == "" || p == "" {
			continue
		}
		out = append(out, WorkspaceShortcut{Name: name, Path: p})
	}
	return out, nil
}

func (s *SessionStore) setShortcuts(static []WorkspaceShortcut, file string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.staticShortcuts = append([]WorkspaceShortcut(nil), static...)
	s.shortcutsFile = strings.TrimSpace(file)
}

func (s *SessionStore) activeShortcuts() []WorkspaceShortcut {
	s.mu.RLock()
	static := append([]WorkspaceShortcut(nil), s.staticShortcuts...)
	file := s.shortcutsFile
	s.mu.RUnlock()

	combined := make([]WorkspaceShortcut, 0, len(static))
	combined = append(combined, static...)
	if file != "" {
		if fromFile, err := loadWorkspacesFile(file); err == nil {
			combined = append(combined, fromFile...)
		}
	}
	seen := make(map[string]bool, len(combined))
	out := make([]WorkspaceShortcut, 0, len(combined))
	for _, sc := range combined {
		abs, err := canonicalPath(sc.Path)
		if err != nil {
			continue
		}
		info, err := os.Stat(abs)
		if err != nil || !info.IsDir() {
			continue
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		out = append(out, WorkspaceShortcut{Name: sc.Name, Path: abs})
	}
	return out
}

func (s *SessionStore) shortcutPaths() []string {
	list := s.activeShortcuts()
	out := make([]string, 0, len(list))
	for _, sc := range list {
		out = append(out, sc.Path)
	}
	return out
}

func newSessionStore(dataDir string, roots []string) (*SessionStore, error) {
	if err := os.MkdirAll(filepath.Join(dataDir, "history"), 0o700); err != nil {
		return nil, err
	}
	cleanRoots := make([]string, 0, len(roots))
	seen := make(map[string]bool)
	for _, r := range roots {
		abs, err := canonicalPath(r)
		if err != nil {
			continue
		}
		if info, err := os.Stat(abs); err != nil || !info.IsDir() {
			continue
		}
		if !seen[abs] {
			seen[abs] = true
			cleanRoots = append(cleanRoots, abs)
		}
	}
	s := &SessionStore{
		dataDir:     dataDir,
		sessions:    make(map[string]*Session),
		allowedRoot: cleanRoots,
		histIndex:   make(map[string]*historyIndexEntry),
	}
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func canonicalPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", errors.New("empty path")
	}
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[2:])
	} else if p == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = home
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
}

func (s *SessionStore) roots() []string {
	out := make([]string, len(s.allowedRoot))
	copy(out, s.allowedRoot)
	return out
}

func (s *SessionStore) worktreeFallbackRoot() string {
	parent := filepath.Dir(s.dataDir)
	if resolved, err := filepath.EvalSymlinks(parent); err == nil {
		parent = resolved
	}
	return filepath.Join(parent, "mbx-web-worktrees")
}

func (s *SessionStore) validateCwd(raw string) (string, error) {
	if len(s.allowedRoot) == 0 {
		return "", errors.New("no allowed workspace roots configured")
	}
	abs, err := canonicalPath(raw)
	if err != nil {
		return "", fmt.Errorf("invalid directory: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return "", errors.New("workspace directory does not exist")
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", errors.New("workspace directory could not be resolved")
	}
	for _, root := range s.allowedRoot {
		if pathWithin(resolved, root) {
			return resolved, nil
		}
	}
	for _, sc := range s.shortcutPaths() {
		if pathWithin(resolved, sc) {
			return resolved, nil
		}
	}
	if fb := s.worktreeFallbackRoot(); fb != "" {
		if fbResolved, ferr := filepath.EvalSymlinks(fb); ferr == nil && pathWithin(resolved, fbResolved) {
			return resolved, nil
		}
	}
	return "", errors.New("workspace directory is outside allowed roots")
}

func pathWithin(target, root string) bool {
	if target == root {
		return true
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// WorkspaceItem describes a single selectable workspace directory.
type WorkspaceItem struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Group  string `json:"group"`
	IsRoot bool   `json:"is_root,omitempty"`
	IsGit  bool   `json:"is_git,omitempty"`
}

// WorkspaceGroup clusters selectable workspaces under one configured root.
type WorkspaceGroup struct {
	Label string          `json:"label"`
	Root  string          `json:"root"`
	Items []WorkspaceItem `json:"items"`
}

const maxDiscoveredWorkspaces = 500

func isClutterDirName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") {
		return true
	}
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".bak") || strings.Contains(lower, ".bak-")
}

func workspaceGroupLabels(roots []string) map[string]string {
	baseCounts := make(map[string]int, len(roots))
	for _, r := range roots {
		base := filepath.Base(r)
		baseCounts[base]++
	}
	labels := make(map[string]string, len(roots))
	labelCounts := make(map[string]int, len(roots))
	for _, r := range roots {
		base := filepath.Base(r)
		lbl := base
		if baseCounts[base] > 1 {
			parent := filepath.Base(filepath.Dir(r))
			if parent != "" && parent != "." && parent != string(filepath.Separator) {
				lbl = parent + "/" + base
			}
		}
		labels[r] = lbl
		labelCounts[lbl]++
	}
	for _, r := range roots {
		if labelCounts[labels[r]] > 1 {
			labels[r] = r
		}
	}
	return labels
}

func (s *SessionStore) discoverWorkspaces() ([]string, []WorkspaceGroup) {
	roots := s.roots()
	shortcuts := s.activeShortcuts()
	if len(roots) == 0 && len(shortcuts) == 0 {
		return []string{}, []WorkspaceGroup{}
	}
	// Visit most-specific (longest) roots first so an overlapping child root
	// owns itself and is never duplicated as a child of a parent root.
	ordered := make([]string, len(roots))
	copy(ordered, roots)
	sort.Slice(ordered, func(i, j int) bool {
		if len(ordered[i]) != len(ordered[j]) {
			return len(ordered[i]) > len(ordered[j])
		}
		return ordered[i] < ordered[j]
	})

	labels := workspaceGroupLabels(ordered)
	seen := make(map[string]bool)
	groups := make([]WorkspaceGroup, 0, len(ordered)+1)
	dirs := make([]string, 0)

	if len(shortcuts) > 0 {
		items := make([]WorkspaceItem, 0, len(shortcuts))
		for _, sc := range shortcuts {
			if len(dirs) >= maxDiscoveredWorkspaces {
				break
			}
			if seen[sc.Path] {
				continue
			}
			seen[sc.Path] = true
			dirs = append(dirs, sc.Path)
			items = append(items, WorkspaceItem{
				Name:  sc.Name,
				Path:  sc.Path,
				Group: "Shortcuts",
				IsGit: isGitDir(sc.Path),
			})
		}
		if len(items) > 0 {
			groups = append(groups, WorkspaceGroup{
				Label: "Shortcuts",
				Root:  "",
				Items: items,
			})
		}
	}

	for _, root := range ordered {
		if len(dirs) >= maxDiscoveredWorkspaces {
			break
		}
		label := labels[root]
		items := make([]WorkspaceItem, 0)

		entries, err := os.ReadDir(root)
		if err == nil {
			for _, e := range entries {
				if len(dirs) >= maxDiscoveredWorkspaces {
					break
				}
				if !e.IsDir() || isClutterDirName(e.Name()) {
					continue
				}
				full := filepath.Join(root, e.Name())
				resolved, err := filepath.EvalSymlinks(full)
				if err != nil || !pathWithin(resolved, root) || seen[resolved] {
					continue
				}
				seen[resolved] = true
				dirs = append(dirs, resolved)
				items = append(items, WorkspaceItem{
					Name:  e.Name(),
					Path:  resolved,
					Group: label,
					IsGit: isGitDir(resolved),
				})
			}
		}

		sort.Slice(items, func(i, j int) bool {
			li := strings.ToLower(items[i].Name)
			lj := strings.ToLower(items[j].Name)
			if li != lj {
				return li < lj
			}
			return items[i].Path < items[j].Path
		})

		if !seen[root] && len(dirs) < maxDiscoveredWorkspaces {
			seen[root] = true
			dirs = append(dirs, root)
			items = append(items, WorkspaceItem{
				Name:   filepath.Base(root),
				Path:   root,
				Group:  label,
				IsRoot: true,
				IsGit:  isGitDir(root),
			})
		}

		if len(items) > 0 {
			groups = append(groups, WorkspaceGroup{
				Label: label,
				Root:  root,
				Items: items,
			})
		}
	}

	sort.Slice(groups, func(i, j int) bool {
		if (groups[i].Root == "") != (groups[j].Root == "") {
			return groups[i].Root == ""
		}
		li := strings.ToLower(groups[i].Label)
		lj := strings.ToLower(groups[j].Label)
		if li != lj {
			return li < lj
		}
		return groups[i].Root < groups[j].Root
	})
	sort.Strings(dirs)
	return dirs, groups
}

func (s *SessionStore) discoverDirs() []string {
	dirs, _ := s.discoverWorkspaces()
	return dirs
}

func (s *SessionStore) indexPath() string {
	return filepath.Join(s.dataDir, "sessions.json")
}

func (s *SessionStore) historyPath(id string) (string, error) {
	if !safeIDRe.MatchString(id) || strings.Contains(id, "..") {
		return "", errors.New("invalid session id")
	}
	dir := filepath.Join(s.dataDir, "history")
	target := filepath.Join(dir, id+".jsonl")
	if !pathWithin(target, dir) {
		return "", errors.New("invalid session history path")
	}
	return target, nil
}

func (s *SessionStore) loadLocked() error {
	data, err := os.ReadFile(s.indexPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var list []*Session
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	for _, sess := range list {
		if sess != nil && sess.ID != "" {
			if sess.Source == "" {
				sess.Source = "managed"
			}
			s.sessions[sess.ID] = sess
		}
	}
	return nil
}

func (s *SessionStore) saveLocked() error {
	list := make([]*Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		list = append(list, sess)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].UpdatedAt.After(list[j].UpdatedAt)
	})
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.indexPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.indexPath())
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

var codexUUID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$`)

func canonicalExternalID(harness, id string) string {
	id = strings.TrimSpace(id)
	if (harness == "codex" || harness == "grok") && codexUUID.MatchString(id) {
		return strings.ToLower(id)
	}
	return id
}

func (s *SessionStore) create(harness, cwd, model, effort, title, externalID string) (*Session, error) {
	return s.createWithWorktree(harness, cwd, model, effort, title, externalID, "", "")
}

func (s *SessionStore) createWithWorktree(harness, cwd, model, effort, title, externalID, repoRoot, worktreeBranch string) (*Session, error) {
	externalID = canonicalExternalID(harness, externalID)
	// A mutable thread name could otherwise bypass the UUID's run queue.
	if harness == "codex" && externalID != "" && !codexUUID.MatchString(externalID) {
		return nil, errors.New("use a codex thread UUID to resume")
	}
	validModel, validEffort, err := validateModelAndEffort(harness, model, effort)
	if err != nil {
		return nil, err
	}
	validCwd, err := s.validateCwd(cwd)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if strings.TrimSpace(title) == "" {
		title = "New conversation"
	}
	sess := &Session{
		ID:             newID(),
		Harness:        harness,
		ExternalID:     externalID,
		Cwd:            validCwd,
		RepoRoot:       strings.TrimSpace(repoRoot),
		WorktreeBranch: strings.TrimSpace(worktreeBranch),
		Model:          validModel,
		Effort:         validEffort,
		Title:          truncateText(strings.TrimSpace(title), 80),
		Source:         "managed",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Concurrent resumes must share the same per-session run and queue.
	if existing, ok := s.findByExternalIDLocked(harness, sess.ExternalID); ok {
		return existing, nil
	}
	s.sessions[sess.ID] = sess
	if err := s.saveLocked(); err != nil {
		delete(s.sessions, sess.ID)
		return nil, err
	}
	cp := *sess
	return &cp, nil
}

func (s *SessionStore) list() []*Session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		cp := *sess
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out
}

func (s *SessionStore) get(id string) (*Session, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sess, ok := s.sessions[id]
	if !ok {
		return nil, false
	}
	cp := *sess
	return &cp, true
}

func (s *SessionStore) findByExternalID(harness, externalID string) (*Session, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.findByExternalIDLocked(harness, externalID)
}

func (s *SessionStore) findByExternalIDLocked(harness, externalID string) (*Session, bool) {
	externalID = canonicalExternalID(harness, externalID)
	if externalID == "" {
		return nil, false
	}
	for _, sess := range s.sessions {
		if sess.Harness == harness && canonicalExternalID(harness, sess.ExternalID) == externalID {
			cp := *sess
			return &cp, true
		}
	}
	return nil, false
}

func (s *SessionStore) update(id string, fn func(*Session)) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	fn(sess)
	sess.UpdatedAt = time.Now().UTC()
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	cp := *sess
	return &cp, nil
}

func (s *SessionStore) setArchived(id string, archived bool) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	sess.Archived = archived
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	cp := *sess
	return &cp, nil
}

func (s *SessionStore) isEmpty(sess *Session) bool {
	if sess == nil || sess.Source != "managed" || sess.ExternalID != "" {
		return false
	}
	histPath, err := s.historyPath(sess.ID)
	if err != nil {
		return false
	}
	info, err := os.Stat(histPath)
	if err != nil {
		return os.IsNotExist(err)
	}
	return info.Size() == 0
}

var errSessionNotEmpty = errors.New("session is not empty")

func (s *SessionStore) delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[id]; !ok {
		return os.ErrNotExist
	}
	delete(s.sessions, id)
	if err := s.saveLocked(); err != nil {
		return err
	}
	if histPath, err := s.historyPath(id); err == nil {
		_ = os.Remove(histPath)
		s.histMu.Lock()
		delete(s.histIndex, histPath)
		s.histMu.Unlock()
	}
	return nil
}

// deleteIfEmpty atomically checks isEmpty under s.mu before deleting.
func (s *SessionStore) deleteIfEmpty(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	if !ok {
		return os.ErrNotExist
	}
	if !s.isEmpty(sess) {
		return errSessionNotEmpty
	}
	delete(s.sessions, id)
	if err := s.saveLocked(); err != nil {
		return err
	}
	if histPath, err := s.historyPath(id); err == nil {
		_ = os.Remove(histPath)
		s.histMu.Lock()
		delete(s.histIndex, histPath)
		s.histMu.Unlock()
	}
	return nil
}

func (s *SessionStore) appendMessage(sessionID string, msg Message) error {
	path, err := s.historyPath(sessionID)
	if err != nil {
		return err
	}
	if msg.ID == "" {
		msg.ID = newID()
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now().UTC()
	}
	line, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[sessionID]; !ok {
		return os.ErrNotExist
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return nil
}

func extractSubagentToolsFromLine(line []byte) []ToolEntry {
	if !bytes.Contains(line, []byte("invoke_subagent")) {
		return nil
	}
	var m Message
	if err := json.Unmarshal(line, &m); err != nil {
		return nil
	}
	if m.Role != "assistant" || len(m.Tools) == 0 {
		return nil
	}
	var out []ToolEntry
	for _, t := range m.Tools {
		if strings.Contains(strings.ToLower(t.Name), "invoke_subagent") {
			out = append(out, t)
		}
	}
	return out
}

func (s *SessionStore) getOrBuildHistoryIndex(sessionID string) (string, []historySpan, []ToolEntry, error) {
	path, err := s.historyPath(sessionID)
	if err != nil {
		return "", nil, nil, err
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		s.histMu.Lock()
		delete(s.histIndex, path)
		s.histMu.Unlock()
		return path, nil, nil, nil
	}
	if err != nil {
		return "", nil, nil, err
	}
	size := info.Size()
	modNano := info.ModTime().UnixNano()

	var baseEntry *historyIndexEntry
	s.histMu.Lock()
	if cached, ok := s.histIndex[path]; ok {
		if cached.size == size && cached.modNano == modNano {
			spansCopy := append([]historySpan(nil), cached.spans...)
			toolsCopy := append([]ToolEntry(nil), cached.subagentTools...)
			s.histMu.Unlock()
			return path, spansCopy, toolsCopy, nil
		}
		if size > cached.size && modNano >= cached.modNano {
			// Append-only growth: clone existing index and scan only the appended tail.
			baseEntry = &historyIndexEntry{
				size:          cached.size,
				modNano:       cached.modNano,
				spans:         append([]historySpan(nil), cached.spans...),
				subagentTools: append([]ToolEntry(nil), cached.subagentTools...),
			}
		}
	}
	s.histMu.Unlock()

	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil, nil, nil
	}
	if err != nil {
		return "", nil, nil, err
	}
	defer f.Close()

	var (
		offset int64
		spans  []historySpan
		tools  []ToolEntry
	)
	if baseEntry != nil {
		offset = baseEntry.size
		spans = baseEntry.spans
		tools = baseEntry.subagentTools
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			offset = 0
			spans = nil
			tools = nil
		}
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		raw, totalLen, endedNL, tooLong, readErr := readBoundedLine(reader, maxHistoryLineBytes)
		if totalLen > 0 {
			// Never advance cached offset past a partial trailing line being flushed concurrently.
			if readErr != nil && errors.Is(readErr, io.EOF) && !endedNL {
				break
			}
			if tooLong {
				role := "assistant"
				var head [4096]byte
				if n, _ := f.ReadAt(head[:], offset); n > 0 {
					if r := extractTopLevelJSONString(bytes.TrimSpace(head[:n]), "role"); r == "user" || r == "assistant" || r == "error" {
						role = r
					}
				}
				spans = append(spans, historySpan{
					byteSpan:        byteSpan{off: offset, length: 0},
					hasText:         true,
					isAssistantText: role == "assistant",
					oversized:       true,
				})
			} else {
				trimmed := bytes.TrimSpace(raw)
				if len(trimmed) > 0 && trimmed[0] == '{' {
					role := extractTopLevelJSONString(trimmed, "role")
					createdAt := parseAgyUnixNano(extractTopLevelJSONString(trimmed, "created_at"))
					sp := historySpan{
						byteSpan:  byteSpan{off: offset, length: int(totalLen)},
						createdAt: createdAt,
					}
					switch role {
					case "user":
						sp.promptHash = agyPromptHash(extractTopLevelJSONString(trimmed, "text"))
						sp.userAt = createdAt
						sp.hasText = true
					case "error":
						sp.hasText = true
					case "assistant":
						if strings.TrimSpace(extractTopLevelJSONString(trimmed, "text")) != "" {
							sp.hasText = true
							sp.isAssistantText = true
						}
					}
					if bytes.Contains(trimmed, []byte(`"stop_reason"`)) {
						sr := extractTopLevelJSONString(trimmed, "stop_reason")
						if sr != "" {
							sp.isStopped = true
							if sr == "cancelled" {
								sp.stoppedAt = createdAt
							}
						}
					}
					spans = append(spans, sp)
					if sub := extractSubagentToolsFromLine(trimmed); len(sub) > 0 {
						tools = append(tools, sub...)
					}
				}
			}
			offset += totalLen
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return "", nil, nil, readErr
		}
	}

	s.histMu.Lock()
	if s.histIndex == nil {
		s.histIndex = make(map[string]*historyIndexEntry)
	}
	if len(s.histIndex) >= 128 {
		// Evict arbitrary half rather than wiping all hot sessions.
		dropped := 0
		for k := range s.histIndex {
			if k == path {
				continue
			}
			delete(s.histIndex, k)
			dropped++
			if dropped >= 64 {
				break
			}
		}
	}
	s.histIndex[path] = &historyIndexEntry{
		size:          offset,
		modNano:       modNano,
		spans:         append([]historySpan(nil), spans...),
		subagentTools: append([]ToolEntry(nil), tools...),
	}
	s.histMu.Unlock()

	return path, spans, tools, nil
}

func (s *SessionStore) readSubagentTools(sessionID string) []ToolEntry {
	_, _, tools, err := s.getOrBuildHistoryIndex(sessionID)
	if err != nil {
		return nil
	}
	return tools
}

func (s *SessionStore) readHistoryWindow(sessionID string, limit int, hasBefore bool, before int) (messageWindow, error) {
	path, spans, _, err := s.getOrBuildHistoryIndex(sessionID)
	if err != nil {
		return messageWindow{}, err
	}
	return readLocalWindow(path, spans, limit, hasBefore, before)
}

func readLocalWindow(path string, spans []historySpan, limit int, hasBefore bool, before int) (messageWindow, error) {
	return readLocalWindowWithProse(path, spans, limit, hasBefore, before, 0)
}

func readLocalWindowWithProse(path string, spans []historySpan, limit int, hasBefore bool, before int, minProse int) (messageWindow, error) {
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
	if errors.Is(err, os.ErrNotExist) {
		return messageWindow{Messages: []Message{}}, nil
	}
	if err != nil {
		return messageWindow{}, err
	}
	defer f.Close()

	var buf []byte
	for i := start; i < end; i++ {
		sp := spans[i]
		if sp.oversized {
			win.Messages = append(win.Messages, readOversizedHistoryPlaceholder(f, sp.off))
			continue
		}
		if cap(buf) < sp.length {
			buf = make([]byte, sp.length)
		}
		slice := buf[:sp.length]
		n, rerr := f.ReadAt(slice, sp.off)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return win, rerr
		}
		line := bytes.TrimSpace(slice[:n])
		if len(line) == 0 {
			continue
		}
		var m Message
		if err := json.Unmarshal(line, &m); err != nil {
			continue
		}
		win.Messages = append(win.Messages, m)
	}
	return win, nil
}

func (s *SessionStore) readHistory(sessionID string) ([]Message, error) {
	path, err := s.historyPath(sessionID)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return []Message{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var (
		msgs   []Message
		offset int64
	)
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		raw, totalLen, endedNL, tooLong, readErr := readBoundedLine(reader, maxHistoryLineBytes)
		if totalLen > 0 {
			if readErr != nil && errors.Is(readErr, io.EOF) && !endedNL {
				break
			}
			if tooLong {
				msgs = append(msgs, readOversizedHistoryPlaceholder(f, offset))
			} else {
				line := bytes.TrimSpace(raw)
				if len(line) > 0 {
					var m Message
					if err := json.Unmarshal(line, &m); err == nil {
						msgs = append(msgs, m)
					}
				}
			}
			offset += totalLen
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return msgs, readErr
		}
	}
	if msgs == nil {
		msgs = []Message{}
	}
	return msgs, nil
}

func firstLineTitle(s string, max int) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	for _, line := range strings.Split(s, "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line != "" {
			return truncateText(line, max)
		}
	}
	return ""
}

func truncateText(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max-1]) + "…"
}
