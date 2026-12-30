package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// StreamEvent is emitted to SSE subscribers and persisted as turns complete.
type StreamEvent struct {
	finalReply     bool            // terminal provider snapshot, reconciled before delivery
	Type           string          `json:"type"` // meta, delta, thinking, tool, usage, subagents, queue, done, error
	ExternalID     string          `json:"external_id,omitempty"`
	Model          string          `json:"model,omitempty"`
	Text           string          `json:"text,omitempty"`
	Tool           *ToolEntry      `json:"tool,omitempty"`
	Usage          *Usage          `json:"usage,omitempty"`
	Subagents      []SubagentInfo  `json:"subagents,omitempty"`
	QueuedMessages []QueuedMessage `json:"queued_messages,omitempty"`
	Error          string          `json:"error,omitempty"`
	Cancelled      bool            `json:"cancelled,omitempty"`
	HasQueued      bool            `json:"has_queued,omitempty"`
}

// RunRequest configures a single CLI agent turn.
type RunRequest struct {
	AgentScopes        bool
	SessionID          string
	Harness            string
	Binary             string
	Cwd                string
	Model              string
	Effort             string
	ExternalID         string
	Prompt             string
	ImagePaths         []string
	AgySkipPermissions bool
	GrokAlwaysApprove  bool
	ExtraArgs          []string
	ExtraEnv           []string
}

// ActiveRunSnapshot captures live in-progress turn state for polling or reconnecting clients.
type ActiveRunSnapshot struct {
	TurnID      string         `json:"turn_id"`
	StartedAt   time.Time      `json:"started_at"`
	ElapsedSec  int            `json:"elapsed_sec"`
	Phase       string         `json:"phase"` // "starting", "thinking", "tool", "streaming"
	CurrentTool string         `json:"current_tool,omitempty"`
	Text        string         `json:"text,omitempty"`
	Thinking    string         `json:"thinking,omitempty"`
	Tools       []ToolEntry    `json:"tools,omitempty"`
	Usage       *Usage         `json:"usage,omitempty"`
	Subagents   []SubagentInfo `json:"subagents,omitempty"`
}

// ActiveRun tracks a running subprocess group and broadcasts events.
type ActiveRun struct {
	id             string
	scope          string
	resources      *TurnResources
	lastProgress   time.Time
	mu             sync.Mutex
	cmd            *exec.Cmd
	cancel         context.CancelFunc
	pid            int
	pgid           int
	killed         bool
	shutdownKilled bool
	done           chan struct{}
	subs           map[chan StreamEvent]struct{}
	closed         bool
	started        time.Time
	activeSince    time.Time
	phase          string
	currentTool    string
	textBuf        strings.Builder
	thinkBuf       strings.Builder
	needParaBreak  bool
	tools          []ToolEntry
	toolIdx        map[string]int
	usage          *Usage
	subagents      []SubagentInfo
}

const maxQueuedMessagesPerSession = 20

// RunManager coordinates active turns and follow-up queues per session ID.
type RunManager struct {
	mu     sync.Mutex
	runs     map[string]*ActiveRun
	queues   map[string][]QueuedMessage
	paused   map[string]bool
	deleting map[string]bool
	idleCh   chan struct{}
}

func newRunManager() *RunManager {
	return &RunManager{
		runs:     make(map[string]*ActiveRun),
		queues:   make(map[string][]QueuedMessage),
		paused:   make(map[string]bool),
		deleting: make(map[string]bool),
	}
}

func newActiveRun(cancel context.CancelFunc) *ActiveRun {
	now := time.Now().UTC()
	return &ActiveRun{
		id:          newID(),
		cancel:      cancel,
		done:        make(chan struct{}),
		subs:        make(map[chan StreamEvent]struct{}),
		started:     now,
		activeSince: now,
		phase:       "starting",
		toolIdx:     make(map[string]int),
	}
}

func (m *RunManager) isActive(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.runs[sessionID]
	return ok
}

func (m *RunManager) totalQueuedLocked() int {
	n := 0
	for _, q := range m.queues {
		n += len(q)
	}
	return n
}

func (m *RunManager) isIdleLocked() bool {
	return len(m.runs) == 0 && m.totalQueuedLocked() == 0
}

func (m *RunManager) notifyIdleLocked() {
	if m.idleCh != nil {
		close(m.idleCh)
		m.idleCh = nil
	}
}

func (m *RunManager) activeCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.runs)
}

func (m *RunManager) totalQueuedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.totalQueuedLocked()
}

func (m *RunManager) isIdle() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.isIdleLocked()
}

// idleSignal returns a channel that is closed when no active turns or queued
// messages remain. If the manager is already idle, an already-closed channel
// is returned immediately.
func (m *RunManager) idleSignal() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.isIdleLocked() {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	if m.idleCh == nil {
		m.idleCh = make(chan struct{})
	}
	return m.idleCh
}

// waitUntilIdle blocks until no active turns or queued messages remain, or ctx
// is canceled. It returns true when idle was reached.
func (m *RunManager) waitUntilIdle(ctx context.Context) bool {
	for {
		ch := m.idleSignal()
		select {
		case <-ch:
			if m.isIdle() {
				return true
			}
		case <-ctx.Done():
			return false
		}
	}
}

func (m *RunManager) start(sessionID string, cancel context.CancelFunc) (*ActiveRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deleting[sessionID] {
		return nil, errors.New("session is being deleted")
	}
	if _, exists := m.runs[sessionID]; exists {
		return nil, errors.New("session already has an active turn")
	}
	run := newActiveRun(cancel)
	m.runs[sessionID] = run
	return run, nil
}

// enqueueOrStart atomically appends item to the session queue if a turn is active,
// or starts a new ActiveRun immediately if the session is idle.
func (m *RunManager) enqueueOrStart(sessionID string, item QueuedMessage) (queued bool, queueCopy []QueuedMessage, run *ActiveRun, runCtx context.Context, cancel context.CancelFunc, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deleting[sessionID] {
		return false, nil, nil, nil, nil, errors.New("session is being deleted")
	}
	if activeRun, exists := m.runs[sessionID]; exists {
		if len(m.queues[sessionID]) >= maxQueuedMessagesPerSession {
			return false, nil, nil, nil, nil, errors.New("message queue is full")
		}
		m.queues[sessionID] = append(m.queues[sessionID], item)
		q := append([]QueuedMessage(nil), m.queues[sessionID]...)
		activeRun.emit(StreamEvent{Type: "queue", QueuedMessages: q})
		return true, q, nil, nil, nil, nil
	}
	ctx, c := context.WithCancel(context.Background())
	newRun := newActiveRun(c)
	m.runs[sessionID] = newRun
	q := append([]QueuedMessage(nil), m.queues[sessionID]...)
	return false, q, newRun, ctx, c, nil
}

func (m *RunManager) listQueue(sessionID string) []QueuedMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.queues[sessionID]
	if len(q) == 0 {
		return []QueuedMessage{}
	}
	return append([]QueuedMessage(nil), q...)
}

func (m *RunManager) queuePaused(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.paused[sessionID]
}

func (m *RunManager) queueCount(sessionID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.queues[sessionID])
}

func (m *RunManager) firstQueuedAt(sessionID string) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	if q := m.queues[sessionID]; len(q) > 0 {
		return q[0].CreatedAt
	}
	return time.Time{}
}

func (m *RunManager) hasQueued(sessionID string) bool {
	return m.queueCount(sessionID) > 0
}

func (m *RunManager) removeQueued(sessionID, msgID string) (bool, []QueuedMessage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.queues[sessionID]
	idx := -1
	for i := range q {
		if q[i].ID == msgID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false, append([]QueuedMessage(nil), q...)
	}
	q = append(q[:idx], q[idx+1:]...)
	if len(q) == 0 {
		delete(m.queues, sessionID)
		delete(m.paused, sessionID)
		q = []QueuedMessage{}
	} else {
		m.queues[sessionID] = q
	}
	out := append([]QueuedMessage(nil), q...)
	if activeRun, ok := m.runs[sessionID]; ok {
		activeRun.emit(StreamEvent{Type: "queue", QueuedMessages: out})
	} else if m.isIdleLocked() {
		m.notifyIdleLocked()
	}
	return true, out
}

func (m *RunManager) updateQueued(sessionID, msgID, text string) (*QueuedMessage, []QueuedMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.queues[sessionID]
	idx := -1
	for i := range q {
		if q[i].ID == msgID {
			idx = i
			break
		}
	}
	if idx < 0 {
		out := append([]QueuedMessage(nil), q...)
		if out == nil {
			out = []QueuedMessage{}
		}
		return nil, out, os.ErrNotExist
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" && len(q[idx].Images) == 0 {
		return nil, append([]QueuedMessage(nil), q...), errors.New("queued message text cannot be empty")
	}
	q[idx].Text = trimmed
	updated := q[idx]
	out := append([]QueuedMessage(nil), q...)
	if activeRun, ok := m.runs[sessionID]; ok {
		activeRun.emit(StreamEvent{Type: "queue", QueuedMessages: out})
	}
	return &updated, out, nil
}

func (m *RunManager) clearQueue(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.queues, sessionID)
	delete(m.paused, sessionID)
	if m.isIdleLocked() {
		m.notifyIdleLocked()
	}
}

func (m *RunManager) beginDelete(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleting[sessionID] = true
	delete(m.queues, sessionID)
	delete(m.paused, sessionID)
	if m.isIdleLocked() {
		m.notifyIdleLocked()
	}
}

// tryBeginEmptyDelete marks sessionID as deleting only when it has no active
// run and no queued messages. Unlike beginDelete it never clears queues.
func (m *RunManager) tryBeginEmptyDelete(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.runs[sessionID] != nil || len(m.queues[sessionID]) > 0 {
		return false
	}
	m.deleting[sessionID] = true
	delete(m.paused, sessionID)
	return true
}

func (m *RunManager) endDelete(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.deleting, sessionID)
}

func (m *RunManager) requeueFrontPaused(sessionID string, run *ActiveRun, item QueuedMessage) {
	m.mu.Lock()
	if m.runs[sessionID] == run {
		delete(m.runs, sessionID)
		if !m.deleting[sessionID] {
			q := m.queues[sessionID]
			m.queues[sessionID] = append([]QueuedMessage{item}, q...)
			m.paused[sessionID] = true
		}
	}
	if m.isIdleLocked() {
		m.notifyIdleLocked()
	}
	m.mu.Unlock()

	run.mu.Lock()
	run.closed = true
	for ch := range run.subs {
		close(ch)
		delete(run.subs, ch)
	}
	run.mu.Unlock()
	close(run.done)
}

// drainNextIfIdle atomically pops the next queued message and starts an ActiveRun
// when no turn is currently running.
func (m *RunManager) drainNextIfIdle(sessionID string) (item *QueuedMessage, remaining []QueuedMessage, run *ActiveRun, runCtx context.Context, cancel context.CancelFunc, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deleting[sessionID] {
		return nil, nil, nil, nil, nil, errors.New("session is being deleted")
	}
	if _, exists := m.runs[sessionID]; exists {
		return nil, nil, nil, nil, nil, errors.New("session already has an active turn")
	}
	q := m.queues[sessionID]
	if len(q) == 0 {
		return nil, []QueuedMessage{}, nil, nil, nil, nil
	}
	delete(m.paused, sessionID)
	first := q[0]
	rest := q[1:]
	if len(rest) == 0 {
		delete(m.queues, sessionID)
		remaining = []QueuedMessage{}
	} else {
		m.queues[sessionID] = rest
		remaining = append([]QueuedMessage(nil), rest...)
	}
	ctx, c := context.WithCancel(context.Background())
	newRun := newActiveRun(c)
	m.runs[sessionID] = newRun
	return &first, remaining, newRun, ctx, c, nil
}

func (m *RunManager) runningSubagentCount(sessionID string) int {
	m.mu.Lock()
	run, ok := m.runs[sessionID]
	m.mu.Unlock()
	if !ok {
		return 0
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	return countRunningSubagents(run.subagents)
}

func (m *RunManager) snapshot(sessionID string) *ActiveRunSnapshot {
	return m.snapshotMode(sessionID, false)
}

func (m *RunManager) snapshotLite(sessionID string) *ActiveRunSnapshot {
	return m.snapshotMode(sessionID, true)
}

func (m *RunManager) snapshotMode(sessionID string, lite bool) *ActiveRunSnapshot {
	m.mu.Lock()
	run, ok := m.runs[sessionID]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	return run.snapshotMode(lite)
}

func isTerminalToolStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "done", "completed", "error", "failed", "stopped", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

func (r *ActiveRun) recordEvent(ev StreamEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ev.Type == "tool" || ev.Type == "delta" || ev.Type == "thinking" {
		r.lastProgress = time.Now()
	}
	switch ev.Type {
	case "delta":
		if ev.Text != "" {
			if r.needParaBreak && r.textBuf.Len() > 0 {
				cur := r.textBuf.String()
				if !strings.HasSuffix(cur, "\n\n") {
					if strings.HasSuffix(cur, "\n") {
						r.textBuf.WriteByte('\n')
					} else {
						r.textBuf.WriteString("\n\n")
					}
				}
				r.needParaBreak = false
			}
			r.textBuf.WriteString(ev.Text)
			r.phase = "streaming"
			r.currentTool = ""
		}
	case "thinking":
		if ev.Text != "" {
			if r.textBuf.Len() > 0 {
				r.needParaBreak = true
			}
			r.thinkBuf.WriteString(ev.Text)
			r.phase = "thinking"
			r.currentTool = ""
		}
	case "tool":
		if ev.Tool != nil {
			if r.textBuf.Len() > 0 {
				r.needParaBreak = true
			}
			t := *ev.Tool
			if t.ID != "" {
				if i, exists := r.toolIdx[t.ID]; exists {
					if t.Name != "" {
						r.tools[i].Name = t.Name
					}
					if t.Status != "" {
						r.tools[i].Status = t.Status
					}
					if t.Input != "" {
						r.tools[i].Input = t.Input
					}
					if t.Output != "" {
						r.tools[i].Output = t.Output
					}
					t = r.tools[i]
				} else {
					r.toolIdx[t.ID] = len(r.tools)
					r.tools = append(r.tools, t)
				}
			} else {
				r.tools = append(r.tools, t)
			}
			if !isTerminalToolStatus(t.Status) {
				r.phase = "tool"
				r.currentTool = formatToolDisplay(t.Name, t.Input)
			} else {
				activeTool := ""
				for i := len(r.tools) - 1; i >= 0; i-- {
					if !isTerminalToolStatus(r.tools[i].Status) {
						activeTool = formatToolDisplay(r.tools[i].Name, r.tools[i].Input)
						break
					}
				}
				if activeTool != "" {
					r.phase = "tool"
					r.currentTool = activeTool
				} else {
					r.phase = "thinking"
					r.currentTool = ""
				}
			}
		}
	case "usage":
		if ev.Usage != nil {
			u := *ev.Usage
			if u.ContextTokens == 0 && r.usage != nil && r.usage.ContextTokens > 0 {
				u.ContextTokens = r.usage.ContextTokens
			}
			r.usage = &u
		}
	}
}

func (r *ActiveRun) setSubagents(subs []SubagentInfo) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if subagentsMeaningfullyEqual(r.subagents, subs) {
		r.subagents = append([]SubagentInfo(nil), subs...)
		return false
	}
	r.subagents = append([]SubagentInfo(nil), subs...)
	r.lastProgress = time.Now()
	return true
}

func (r *ActiveRun) toolsSnapshot() ([]ToolEntry, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.tools) == 0 {
		return nil, r.started
	}
	out := make([]ToolEntry, len(r.tools))
	copy(out, r.tools)
	return out, r.started
}

func (r *ActiveRun) snapshot() *ActiveRunSnapshot {
	return r.snapshotMode(false)
}

func (r *ActiveRun) snapshotMode(lite bool) *ActiveRunSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	elapsed := int(time.Since(r.started).Seconds())
	if elapsed < 0 {
		elapsed = 0
	}
	var toolsCopy []ToolEntry
	if !lite && len(r.tools) > 0 {
		toolsCopy = make([]ToolEntry, len(r.tools))
		copy(toolsCopy, r.tools)
	}
	var usageCopy *Usage
	if r.usage != nil {
		u := *r.usage
		usageCopy = &u
	}
	var subsCopy []SubagentInfo
	if len(r.subagents) > 0 {
		subsCopy = make([]SubagentInfo, len(r.subagents))
		copy(subsCopy, r.subagents)
	}
	phase := r.phase
	if phase == "" {
		phase = "starting"
	}
	var text, thinking string
	if !lite {
		text = r.textBuf.String()
		thinking = r.thinkBuf.String()
	}
	return &ActiveRunSnapshot{
		TurnID:      r.id,
		StartedAt:   r.started,
		ElapsedSec:  elapsed,
		Phase:       phase,
		CurrentTool: r.currentTool,
		Text:        text,
		Thinking:    thinking,
		Tools:       toolsCopy,
		Usage:       usageCopy,
		Subagents:   subsCopy,
	}
}

func (r *ActiveRun) finalize(cancelled bool) (text, thinking string, tools []ToolEntry, usage *Usage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	finalStatus := "done"
	if cancelled {
		finalStatus = "stopped"
	}
	if len(r.tools) > 0 {
		tools = make([]ToolEntry, len(r.tools))
		for i, t := range r.tools {
			if !isTerminalToolStatus(t.Status) {
				t.Status = finalStatus
			}
			tools[i] = t
		}
	}
	if r.usage != nil {
		u := *r.usage
		usage = &u
	}
	return r.textBuf.String(), r.thinkBuf.String(), tools, usage
}

func (m *RunManager) finish(sessionID string, run *ActiveRun) {
	m.finishAndPopNext(sessionID, run, false, nil)
}

// finishAndPopNext atomically releases (or transitions to the next queued turn)
// the active slot in RunManager BEFORE emitting the final done event and closing
// subscribers, so a client sending the next turn immediately upon receiving
// `event: done` never races into a spurious 409 Conflict.
func (m *RunManager) finishAndPopNext(sessionID string, run *ActiveRun, allowDrain bool, doneEv *StreamEvent) (next *QueuedMessage, nextRun *ActiveRun, nextCtx context.Context, nextCancel context.CancelFunc) {
	m.mu.Lock()
	if m.runs[sessionID] == run {
		// An explicit Stop or turn error holds pending messages across corrections
		// until the user resumes the queue or removes the last item.
		if (!allowDrain || run.wasKilled() || (doneEv != nil && doneEv.Cancelled)) && len(m.queues[sessionID]) > 0 {
			m.paused[sessionID] = true
		}
		if allowDrain && !m.paused[sessionID] {
			q := m.queues[sessionID]
			if len(q) > 0 {
				first := q[0]
				rest := q[1:]
				if len(rest) == 0 {
					delete(m.queues, sessionID)
				} else {
					m.queues[sessionID] = rest
				}
				ctx, cancel := context.WithCancel(context.Background())
				nr := newActiveRun(cancel)
				if !run.activeSince.IsZero() {
					nr.activeSince = run.activeSince
				}
				m.runs[sessionID] = nr
				next, nextRun, nextCtx, nextCancel = &first, nr, ctx, cancel
			} else {
				delete(m.runs, sessionID)
			}
		} else {
			delete(m.runs, sessionID)
		}
	}
	if m.isIdleLocked() {
		m.notifyIdleLocked()
	}
	m.mu.Unlock()

	if doneEv != nil {
		ev := *doneEv
		ev.HasQueued = next != nil
		run.emit(ev)
	}

	run.mu.Lock()
	run.closed = true
	for ch := range run.subs {
		close(ch)
		delete(run.subs, ch)
	}
	run.mu.Unlock()
	close(run.done)

	return next, nextRun, nextCtx, nextCancel
}

func (r *ActiveRun) subscribe() (chan StreamEvent, func()) {
	ch := make(chan StreamEvent, 128)
	r.mu.Lock()
	if r.closed {
		close(ch)
		r.mu.Unlock()
		return ch, func() {}
	}
	r.subs[ch] = struct{}{}
	r.mu.Unlock()
	unsub := func() {
		r.mu.Lock()
		if _, ok := r.subs[ch]; ok {
			delete(r.subs, ch)
			close(ch)
		}
		r.mu.Unlock()
	}
	return ch, unsub
}

func (r *ActiveRun) emit(ev StreamEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	terminal := ev.Type == "done" || ev.Type == "error"
	for ch := range r.subs {
		select {
		case ch <- ev:
		default:
			if terminal {
				// Make room for terminal events so clients never miss done/error.
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- ev:
				default:
				}
			}
		}
	}
}

func (m *RunManager) activePIDs() map[int]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.runs) == 0 {
		return nil
	}
	out := make(map[int]bool, len(m.runs)*2)
	for _, run := range m.runs {
		run.mu.Lock()
		if run.pid > 0 {
			out[run.pid] = true
		}
		if run.pgid > 0 {
			out[run.pgid] = true
		}
		run.mu.Unlock()
	}
	return out
}

// Publish the group in the same critical section as Start. A Stop either
// prevents launch or sees the whole group, including child processes.
func (r *ActiveRun) startProcess(cmd *exec.Cmd, scope string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.killed {
		return context.Canceled
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	r.cmd = cmd
	r.scope = scope
	r.pid = cmd.Process.Pid
	r.pgid = r.pid // Setpgid with Pgid=0 creates a new group led by the child.
	return nil
}

func (r *ActiveRun) wasKilled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.killed
}

func (r *ActiveRun) wasShutdownKilled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.shutdownKilled
}

func (r *ActiveRun) terminateGroup() {
	r.mu.Lock()
	if r.killed {
		r.mu.Unlock()
		return
	}
	r.killed = true
	pgid := r.pgid
	scope := r.scope
	cancel := r.cancel
	r.mu.Unlock()

	if scope != "" {
		go stopWorkerScope(scope)
	}
	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		go func(done <-chan struct{}, p int, c context.CancelFunc) {
			select {
			case <-done:
				return
			case <-time.After(2 * time.Second):
				_ = syscall.Kill(-p, syscall.SIGKILL)
				if c != nil {
					c()
				}
			}
		}(r.done, pgid, cancel)
	} else if cancel != nil {
		cancel()
	}
}

func (m *RunManager) cancel(sessionID string) bool {
	return m.cancelTurn(sessionID, "", false) != nil
}

func (m *RunManager) cancelTurn(sessionID, turnID string, shutdown bool) *ActiveRun {
	m.mu.Lock()
	run := m.runs[sessionID]
	if run == nil || (turnID != "" && run.id != turnID) {
		m.mu.Unlock()
		return nil
	}
	run.mu.Lock()
	m.mu.Unlock()
	if run.killed {
		run.mu.Unlock()
		return run
	}
	run.killed = true
	if shutdown {
		run.shutdownKilled = true
	}
	pgid := run.pgid
	scope := run.scope
	cancel := run.cancel
	run.mu.Unlock()

	if scope != "" {
		// A tool may have created its own process group or controlling terminal.
		go stopWorkerScope(scope)
	}
	if pgid > 0 {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		go func(done <-chan struct{}, p int, c context.CancelFunc) {
			select {
			case <-done:
				return
			case <-time.After(3 * time.Second):
				_ = syscall.Kill(-p, syscall.SIGKILL)
				c()
			}
		}(run.done, pgid, cancel)
	} else {
		cancel()
	}
	return run
}

func (m *RunManager) cancelAll() {
	m.cancelAllMode(false)
}

func (m *RunManager) cancelAllForShutdown() int {
	return m.cancelAllMode(true)
}

func (m *RunManager) cancelAllMode(shutdown bool) int {
	m.mu.Lock()
	ids := make([]string, 0, len(m.runs))
	for id := range m.runs {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.cancelTurn(id, "", shutdown)
	}
	return len(ids)
}

type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Write(p)
	if b.buf.Len() > b.max {
		excess := b.buf.Len() - b.max
		b.buf.Next(excess)
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

func filteredEnv() []string {
	raw := os.Environ()
	out := make([]string, 0, len(raw))
	for _, kv := range raw {
		if strings.HasPrefix(kv, "MBX_WEB_TOKEN=") || strings.HasPrefix(kv, "MBX_WEB_OIDC_CLIENT_SECRET=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func filteredCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = filteredEnv()
	return cmd
}

func buildAgyArgs(req RunRequest) []string {
	args := []string{"--output-format", "stream-json"}
	if req.AgySkipPermissions {
		args = append(args, "--dangerously-skip-permissions")
	}
	model := strings.TrimSpace(req.Model)
	if model != "" && !strings.HasPrefix(model, "-") && safeModelRe.MatchString(model) {
		args = append(args, "--model", model)
	}
	if req.ExternalID != "" {
		args = append(args, "--resume", req.ExternalID)
	}
	if len(req.ExtraArgs) > 0 {
		args = append(args, req.ExtraArgs...)
	}
	args = append(args, "-p", formatAgyImagePrompt(req.Prompt, req.ImagePaths))
	return args
}

func buildGrokArgs(req RunRequest) []string {
	args := []string{"--output-format", "streaming-json", "--cwd", req.Cwd}
	if req.GrokAlwaysApprove {
		args = append(args, "--always-approve")
	}
	model := strings.TrimSpace(req.Model)
	if model != "" && !strings.HasPrefix(model, "-") && safeModelRe.MatchString(model) {
		args = append(args, "--model", model)
	}
	effort := strings.TrimSpace(req.Effort)
	if effort != "" && safeIDRe.MatchString(effort) {
		args = append(args, "--effort", effort)
	}
	if req.ExternalID != "" {
		args = append(args, "--resume", req.ExternalID)
	}
	if len(req.ExtraArgs) > 0 {
		args = append(args, req.ExtraArgs...)
	}
	args = append(args, "-p")
	return args
}

func buildCodexArgs(req RunRequest) []string {
	return buildCodexArgsWithLastMessage(req, "")
}

func buildCodexArgsWithLastMessage(req RunRequest, lastMsgPath string) []string {
	var args []string
	if req.ExternalID != "" {
		// codex exec resume does not accept -C/--cd or -s/--sandbox; cmd.Dir sets cwd.
		args = append(args, "exec", "resume", "--json", "--skip-git-repo-check")
	} else {
		args = append(args, "exec", "--json", "-C", req.Cwd, "--skip-git-repo-check")
	}
	if lastMsgPath != "" {
		args = append(args, "--output-last-message", lastMsgPath)
	}
	model := strings.TrimSpace(req.Model)
	if safeModelRe.MatchString(model) {
		args = append(args, "--model", model)
	}
	effort := strings.TrimSpace(req.Effort)
	if safeIDRe.MatchString(effort) {
		args = append(args, "-c", "model_reasoning_effort="+effort)
	}
	for _, img := range req.ImagePaths {
		args = append(args, "-i", img)
	}
	if len(req.ExtraArgs) > 0 {
		args = append(args, req.ExtraArgs...)
	}
	args = append(args, "--")
	if req.ExternalID != "" {
		args = append(args, req.ExternalID)
	}
	args = append(args, "-")
	return args
}

func executeTurn(ctx context.Context, run *ActiveRun, req RunRequest, onEvent func(StreamEvent)) {
	var (
		args            []string
		stdinText       string
		codexLastMsgTmp string
	)
	switch req.Harness {
	case "agy":
		args = buildAgyArgs(req)
	case "codex":
		if f, err := os.CreateTemp("", "mbx-web-codex-last-*.txt"); err == nil {
			codexLastMsgTmp = f.Name()
			_ = f.Close()
			defer os.Remove(codexLastMsgTmp)
		}
		args = buildCodexArgsWithLastMessage(req, codexLastMsgTmp)
		stdinText = req.Prompt
	case "grok":
		args = buildGrokArgs(req)
		stdinText = formatAgyImagePrompt(req.Prompt, req.ImagePaths)
	default:
		onEvent(StreamEvent{Type: "error", Error: "unsupported harness: " + req.Harness})
		return
	}

	cmd, scope := workerCommand(ctx, req, args)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stderr := &boundedBuffer{max: 8192}
	cmd.Stderr = stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		onEvent(StreamEvent{Type: "error", Error: "failed to attach stdout: " + err.Error()})
		return
	}
	if stdinText != "" {
		cmd.Stdin = strings.NewReader(stdinText + "\n")
	}
	if err := run.startProcess(cmd, scope); err != nil {
		if errors.Is(err, context.Canceled) {
			onEvent(StreamEvent{Type: "done", Cancelled: true})
			return
		}
		onEvent(StreamEvent{Type: "error", Error: fmt.Sprintf("failed to start %s: %v", req.Harness, err)})
		return
	}
	monitorCtx, stopMonitor := context.WithCancel(ctx)
	defer stopMonitor()
	go run.monitor(monitorCtx, cmd.Process.Pid, scope)

	var (
		final        string
		streamed     strings.Builder
		lastBreak    int
		sawError     bool
		sawCancelled bool
	)
	emit := func(ev StreamEvent) {
		switch ev.Type {
		case "delta":
			if req.Harness == "codex" {
				lastBreak = streamed.Len()
			}
			streamed.WriteString(ev.Text)
		case "thinking", "tool":
			lastBreak = streamed.Len()
		}
		if ev.Type == "error" {
			// AGY reports SIGTERM as an error. On explicit Stop the cancelled
			// done event is authoritative for both SSE and saved history.
			if req.Harness == "agy" && strings.EqualFold(strings.TrimSpace(ev.Error), "interrupted") && run.wasKilled() && !run.wasShutdownKilled() {
				return
			}
			sawError = true
		}
		if ev.Type == "done" && ev.Cancelled {
			sawCancelled = true
		}
		onEvent(ev)
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var events []StreamEvent
		switch req.Harness {
		case "agy":
			events = parseAgyLine(line)
		case "codex":
			events = parseCodexLine(line)
		case "grok":
			events = parseGrokLine(line)
		}
		for _, ev := range events {
			if ev.finalReply {
				final = ev.Text
				continue
			}
			emit(ev)
		}
	}
	scanErr := scanner.Err()
	if scanErr != nil {
		// A writer blocked on a full pipe cannot exit while we wait for it.
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	run.mu.Lock()
	run.pgid, run.pid = 0, 0
	run.mu.Unlock()

	if run.wasKilled() || errors.Is(ctx.Err(), context.Canceled) {
		onEvent(StreamEvent{Type: "done", Cancelled: true})
		return
	}
	if scanErr != nil && !sawError {
		emit(StreamEvent{Type: "error", Error: "stream read error: " + scanErr.Error()})
		return
	}
	if waitErr != nil {
		if req.Harness == "grok" {
			if fallback := missingReply(streamed.String(), lastBreak, final); fallback != "" {
				emit(StreamEvent{Type: "delta", Text: fallback})
			}
		}
		if !sawError {
			msg := waitErr.Error()
			if se := stderr.String(); se != "" {
				msg = se
			}
			emit(StreamEvent{Type: "error", Error: msg})
		}
		return
	}
	// A progress message can arrive even if the final stream event was lost.
	if sawCancelled {
		return
	}
	if sawError {
		if req.Harness == "grok" {
			if fallback := missingReply(streamed.String(), lastBreak, final); fallback != "" {
				emit(StreamEvent{Type: "delta", Text: fallback})
			}
		}
		return
	}
	if !sawError {
		if req.Harness == "codex" && codexLastMsgTmp != "" {
			if raw, err := os.ReadFile(codexLastMsgTmp); err == nil {
				final = string(raw)
			}
		}
		if fallback := missingReply(streamed.String(), lastBreak, final); fallback != "" {
			emit(StreamEvent{Type: "delta", Text: fallback})
		}
	}
	onEvent(StreamEvent{Type: "done"})
}

// Both providers can repeat a completed reply, finish a partial stream,
// or supply a separate answer following progress messages.
func missingReply(streamed string, lastBreak int, final string) string {
	final = strings.TrimSpace(final)
	if final == "" || strings.TrimSpace(streamed) == final || strings.TrimSpace(streamed[lastBreak:]) == final {
		return ""
	}
	if streamed == "" {
		return final
	}
	for _, prefix := range []string{streamed, streamed[lastBreak:]} {
		if prefix != "" && strings.HasPrefix(final, prefix) {
			return final[len(prefix):]
		}
	}
	if lastBreak == len(streamed) {
		return final
	}
	return "\n\n" + final
}

func parseAgyErrorField(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		msg := strings.TrimSpace(obj.Message)
		if msg == "" {
			msg = strings.TrimSpace(obj.Error)
		}
		typ := strings.TrimSpace(obj.Type)
		if typ != "" && msg != "" {
			return typ + ": " + msg
		}
		if msg != "" {
			return msg
		}
		if typ != "" {
			return typ
		}
	}
	return strings.TrimSpace(string(trimmed))
}

// parseAgyLine parses verified `agy --output-format stream-json` NDJSON lines.
func parseAgyLine(line string) []StreamEvent {
	var env struct {
		Event          string          `json:"event"`
		ConversationID string          `json:"conversation_id"`
		Error          json.RawMessage `json:"error"`
		Init           struct {
			Model string `json:"model"`
		} `json:"init"`
		StepUpdate struct {
			ConversationID string          `json:"conversation_id"`
			StepIndex      int             `json:"step_index"`
			State          string          `json:"state"`
			StepType       string          `json:"step_type"`
			TextDelta      string          `json:"text_delta"`
			ThinkingDelta  string          `json:"thinking_delta"`
			Thinking       string          `json:"thinking"`
			ToolName       string          `json:"tool_name"`
			Name           string          `json:"name"`
			Args           json.RawMessage `json:"args"`
			Input          json.RawMessage `json:"input"`
			Output         json.RawMessage `json:"output"`
			Result         json.RawMessage `json:"result"`
			Error          json.RawMessage `json:"error"`
			ToolInfo       *struct {
				Name       string          `json:"name"`
				Parameters json.RawMessage `json:"parameters"`
				Output     json.RawMessage `json:"output"`
				Error      json.RawMessage `json:"error"`
			} `json:"tool_info"`
			SubagentInfo *struct {
				Subagents []struct {
					TypeName       string   `json:"type_name"`
					Role           string   `json:"role"`
					ConversationID string   `json:"conversation_id"`
					LogURI         string   `json:"log_uri"`
					WorkspaceURIs  []string `json:"workspace_uris"`
				} `json:"subagents"`
			} `json:"subagent_info"`
			Usage *agyUsage `json:"usage"`
		} `json:"step_update"`
		Result struct {
			ConversationID string          `json:"conversation_id"`
			Status         string          `json:"status"`
			Response       string          `json:"response"`
			Error          json.RawMessage `json:"error"`
			Usage          *agyUsage       `json:"usage"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(line), &env); err != nil {
		return nil
	}
	var out []StreamEvent
	switch env.Event {
	case "init":
		if env.ConversationID != "" || env.Init.Model != "" {
			out = append(out, StreamEvent{
				Type:       "meta",
				ExternalID: env.ConversationID,
				Model:      strings.TrimSpace(env.Init.Model),
			})
		}
	case "step_update":
		su := env.StepUpdate
		if su.ConversationID != "" {
			out = append(out, StreamEvent{Type: "meta", ExternalID: su.ConversationID})
		}
		if su.ThinkingDelta != "" {
			out = append(out, StreamEvent{Type: "thinking", Text: su.ThinkingDelta})
		} else if su.Thinking != "" {
			out = append(out, StreamEvent{Type: "thinking", Text: su.Thinking})
		}
		if su.TextDelta != "" {
			out = append(out, StreamEvent{Type: "delta", Text: su.TextDelta})
		}
		toolName := su.ToolName
		if toolName == "" {
			toolName = su.Name
		}
		if toolName == "" && su.ToolInfo != nil {
			toolName = su.ToolInfo.Name
		}
		if toolName == "" && su.SubagentInfo != nil && len(su.SubagentInfo.Subagents) > 0 {
			toolName = "invoke_subagent"
		}
		isToolStep := toolName != "" || su.ToolInfo != nil || (su.SubagentInfo != nil && len(su.SubagentInfo.Subagents) > 0) || strings.Contains(su.StepType, "tool")
		suErr := parseAgyErrorField(su.Error)
		if isToolStep {
			if toolName == "" {
				toolName = su.StepType
			}
			inStr := rawOrString(su.Args)
			if inStr == "" {
				inStr = rawOrString(su.Input)
			}
			if inStr == "" && su.ToolInfo != nil {
				inStr = rawOrString(su.ToolInfo.Parameters)
			}
			outStr := rawOrString(su.Output)
			if outStr == "" {
				outStr = rawOrString(su.Result)
			}
			if outStr == "" && su.ToolInfo != nil {
				outStr = rawOrString(su.ToolInfo.Output)
			}
			// Antigravity headless stream-json emits subagent_info.subagents instead of tool_info
			// on subagent-spawning steps. Synthesize structured Input/Output so both the tool card
			// and live subagent discovery pick up role, type_name, and conversation_id immediately.
			if su.SubagentInfo != nil && len(su.SubagentInfo.Subagents) > 0 {
				first := su.SubagentInfo.Subagents[0]
				if inStr == "" {
					meta := map[string]string{}
					if first.Role != "" {
						meta["Role"] = first.Role
					}
					if first.TypeName != "" {
						meta["TypeName"] = first.TypeName
					}
					if len(su.SubagentInfo.Subagents) > 1 {
						roles := make([]string, 0, len(su.SubagentInfo.Subagents))
						for _, sa := range su.SubagentInfo.Subagents {
							lbl := strings.TrimSpace(sa.Role)
							if lbl == "" {
								lbl = strings.TrimSpace(sa.TypeName)
							}
							if lbl != "" {
								roles = append(roles, lbl)
							}
						}
						if len(roles) > 0 {
							meta["summary"] = strings.Join(roles, ", ")
						}
					}
					if b, err := json.Marshal(meta); err == nil && len(meta) > 0 {
						inStr = string(b)
					}
				}
				if outStr == "" {
					var parts []string
					for _, sa := range su.SubagentInfo.Subagents {
						if sa.ConversationID != "" {
							parts = append(parts, fmt.Sprintf(`{"conversationId":%q,"role":%q,"type_name":%q}`, sa.ConversationID, sa.Role, sa.TypeName))
						}
					}
					if len(parts) > 0 {
						outStr = strings.Join(parts, "\n")
					}
				}
			}
			toolErr := suErr
			if toolErr == "" && su.ToolInfo != nil {
				toolErr = parseAgyErrorField(su.ToolInfo.Error)
			}
			status := strings.ToLower(su.State)
			if toolErr != "" {
				status = "error"
				if outStr != "" {
					outStr = toolErr + "\n" + outStr
				} else {
					outStr = toolErr
				}
			}
			out = append(out, StreamEvent{
				Type: "tool",
				Tool: &ToolEntry{
					ID:     "step-" + itoa(su.StepIndex),
					Name:   toolName,
					Status: status,
					Input:  truncateRaw(inStr, 600),
					Output: truncateRaw(outStr, 800),
				},
			})
		} else if suErr != "" {
			out = append(out, StreamEvent{Type: "error", Error: suErr})
		}
		if su.Usage != nil && !strings.EqualFold(su.StepType, "checkpoint") {
			out = append(out, StreamEvent{Type: "usage", Usage: su.Usage.toUsage()})
		}
	case "result":
		res := env.Result
		if res.ConversationID != "" {
			out = append(out, StreamEvent{Type: "meta", ExternalID: res.ConversationID})
		}
		if res.Response != "" && (res.Status == "" || strings.EqualFold(res.Status, "SUCCESS")) {
			out = append(out, StreamEvent{Type: "delta", Text: res.Response, finalReply: true})
		}
		if res.Usage != nil {
			out = append(out, StreamEvent{Type: "usage", Usage: res.Usage.toUsage()})
		}
		if res.Status != "" && !strings.EqualFold(res.Status, "SUCCESS") {
			upper := strings.ToUpper(strings.TrimSpace(res.Status))
			if upper == "CANCELED" || upper == "CANCELLED" || upper == "INTERRUPTED" {
				out = append(out, StreamEvent{Type: "done", Cancelled: true})
			} else {
				msg := parseAgyErrorField(res.Error)
				if msg == "" {
					msg = "agy ended with status " + res.Status
				}
				out = append(out, StreamEvent{Type: "error", Error: msg})
			}
		}
	case "error":
		msg := parseAgyErrorField(env.Error)
		if msg == "" {
			msg = "agy returned an error"
		}
		out = append(out, StreamEvent{Type: "error", Error: msg})
	}
	return out
}

type agyUsage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ThinkingTokens  int64 `json:"thinking_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
}

func (u *agyUsage) toUsage() *Usage {
	tot := u.TotalTokens
	if tot == 0 {
		tot = u.InputTokens + u.OutputTokens
	}
	return &Usage{
		InputTokens:     u.InputTokens,
		OutputTokens:    u.OutputTokens,
		ThinkingTokens:  u.ThinkingTokens,
		CacheReadTokens: u.CacheReadTokens,
		TotalTokens:     tot,
	}
}

// isNonFatalCodexNotice identifies informational resume notices that codex
// emits on an error item/event even though the turn succeeds normally.
func isNonFatalCodexNotice(msg string) bool {
	m := strings.TrimSpace(msg)
	return strings.HasPrefix(m, "This session was recorded with model ") && strings.Contains(m, "is resuming with")
}

// parseCodexLine parses verified `codex exec --json` NDJSON lines.
func parseCodexLine(line string) []StreamEvent {
	var env struct {
		Type     string `json:"type"`
		ThreadID string `json:"thread_id"`
		Message  string `json:"message"`
		Error    struct {
			Message string `json:"message"`
		} `json:"error"`
		Item struct {
			ID               string          `json:"id"`
			Type             string          `json:"type"`
			Text             string          `json:"text"`
			Phase            string          `json:"phase"`
			Command          string          `json:"command"`
			AggregatedOutput string          `json:"aggregated_output"`
			ExitCode         *int            `json:"exit_code"`
			Status           string          `json:"status"`
			Server           string          `json:"server"`
			Tool             string          `json:"tool"`
			Arguments        json.RawMessage `json:"arguments"`
			Result           json.RawMessage `json:"result"`
			Error            json.RawMessage `json:"error"`
			Query            string          `json:"query"`
			Changes          json.RawMessage `json:"changes"`
			Message          string          `json:"message"`
		} `json:"item"`
		Usage *struct {
			InputTokens           int64 `json:"input_tokens"`
			CachedInputTokens     int64 `json:"cached_input_tokens"`
			OutputTokens          int64 `json:"output_tokens"`
			ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(line), &env); err != nil {
		return nil
	}
	var out []StreamEvent
	switch env.Type {
	case "thread.started":
		if env.ThreadID != "" {
			out = append(out, StreamEvent{Type: "meta", ExternalID: env.ThreadID})
		}
	case "item.started", "item.updated", "item.completed":
		it := env.Item
		status := strings.TrimPrefix(env.Type, "item.")
		switch it.Type {
		case "agent_message":
			if env.Type == "item.completed" && it.Text != "" {
				out = append(out, StreamEvent{Type: "delta", Text: it.Text})
			}
		case "reasoning":
			if env.Type == "item.completed" && it.Text != "" {
				out = append(out, StreamEvent{Type: "thinking", Text: it.Text})
			}
		case "command_execution":
			if it.Status != "" {
				status = it.Status
			}
			outStr := it.AggregatedOutput
			if it.ExitCode != nil && *it.ExitCode != 0 {
				outStr = fmt.Sprintf("[exit %d] %s", *it.ExitCode, outStr)
			}
			out = append(out, StreamEvent{
				Type: "tool",
				Tool: &ToolEntry{
					ID:     it.ID,
					Name:   "shell",
					Status: status,
					Input:  truncateRaw(it.Command, 600),
					Output: truncateRaw(outStr, 800),
				},
			})
		case "mcp_tool_call":
			name := strings.Trim(it.Server+"/"+it.Tool, "/")
			if name == "" {
				name = "mcp"
			}
			resStr := rawOrString(it.Result)
			if errStr := rawOrString(it.Error); errStr != "" {
				resStr = errStr
			}
			out = append(out, StreamEvent{
				Type: "tool",
				Tool: &ToolEntry{
					ID:     it.ID,
					Name:   name,
					Status: status,
					Input:  truncateRaw(rawOrString(it.Arguments), 600),
					Output: truncateRaw(resStr, 800),
				},
			})
		case "file_change":
			out = append(out, StreamEvent{
				Type: "tool",
				Tool: &ToolEntry{
					ID:     it.ID,
					Name:   "file_change",
					Status: status,
					Input:  truncateRaw(rawOrString(it.Changes), 600),
				},
			})
		case "web_search":
			out = append(out, StreamEvent{
				Type: "tool",
				Tool: &ToolEntry{
					ID:     it.ID,
					Name:   "web_search",
					Status: status,
					Input:  truncateRaw(it.Query, 400),
				},
			})
		case "error":
			msg := it.Message
			if msg == "" {
				msg = it.Text
			}
			if msg != "" && !isNonFatalCodexNotice(msg) {
				out = append(out, StreamEvent{Type: "error", Error: msg})
			}
		}
	case "turn.completed":
		if env.Usage != nil {
			out = append(out, StreamEvent{
				Type: "usage",
				Usage: &Usage{
					InputTokens:     env.Usage.InputTokens,
					OutputTokens:    env.Usage.OutputTokens,
					ThinkingTokens:  env.Usage.ReasoningOutputTokens,
					CacheReadTokens: env.Usage.CachedInputTokens,
					TotalTokens:     env.Usage.InputTokens + env.Usage.OutputTokens,
				},
			})
		}
	case "turn.failed":
		msg := env.Error.Message
		if msg == "" {
			msg = env.Message
		}
		if msg == "" {
			msg = "codex turn failed"
		}
		out = append(out, StreamEvent{Type: "error", Error: msg})
	case "error":
		msg := env.Message
		if msg == "" {
			msg = env.Error.Message
		}
		if msg != "" && !isNonFatalCodexNotice(msg) {
			out = append(out, StreamEvent{Type: "error", Error: msg})
		}
	}
	return out
}

type grokUsagePayload struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	ReasoningTokens          int64 `json:"reasoning_tokens"`
	TotalTokens              int64 `json:"total_tokens"`
	InputTokensCamel         int64 `json:"inputTokens"`
	CacheReadTokensCamel     int64 `json:"cacheReadTokens"`
	CacheWriteTokensCamel    int64 `json:"cacheWriteTokens"`
	OutputTokensCamel        int64 `json:"outputTokens"`
	ReasoningTokensCamel     int64 `json:"reasoningTokens"`
}

func (g *grokUsagePayload) toUsage(isSingleCall bool) *Usage {
	if g == nil {
		return nil
	}
	uncached := g.InputTokens
	if uncached == 0 {
		uncached = g.InputTokensCamel
	}
	cacheRead := g.CacheReadInputTokens
	if cacheRead == 0 {
		cacheRead = g.CacheReadTokensCamel
	}
	cacheWrite := g.CacheCreationInputTokens
	if cacheWrite == 0 {
		cacheWrite = g.CacheWriteTokensCamel
	}
	outTok := g.OutputTokens
	if outTok == 0 {
		outTok = g.OutputTokensCamel
	}
	reasonTok := g.ReasoningTokens
	if reasonTok == 0 {
		reasonTok = g.ReasoningTokensCamel
	}
	fullIn := uncached + cacheRead + cacheWrite
	total := g.TotalTokens
	if total == 0 {
		total = fullIn + outTok
	}
	if fullIn == 0 && outTok == 0 && reasonTok == 0 && total == 0 {
		return nil
	}
	u := &Usage{
		InputTokens:     fullIn,
		OutputTokens:    outTok,
		ThinkingTokens:  reasonTok,
		CacheReadTokens: cacheRead,
		TotalTokens:     total,
	}
	if isSingleCall && fullIn > 0 {
		u.ContextTokens = fullIn
	}
	return u
}

func normalizeGrokToolStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", "in_progress", "pending", "running":
		return "running"
	case "completed", "done", "success":
		return "completed"
	case "failed", "error", "cancelled", "canceled":
		return "error"
	default:
		return strings.TrimSpace(status)
	}
}

func extractGrokToolOutput(rawOutput json.RawMessage, content []json.RawMessage) string {
	var parts []string
	var diffPaths []string
	for _, block := range content {
		var item struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Path    string `json:"path"`
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(block, &item); err == nil {
			if t := strings.TrimSpace(item.Text); t != "" {
				parts = append(parts, t)
			} else if t := strings.TrimSpace(item.Content.Text); t != "" {
				parts = append(parts, t)
			} else if item.Type == "diff" && strings.TrimSpace(item.Path) != "" {
				diffPaths = append(diffPaths, strings.TrimSpace(item.Path))
			}
		}
	}
	if len(parts) > 0 {
		return truncateText(strings.Join(parts, "\n"), 2000)
	}
	if len(rawOutput) > 0 {
		var meta struct {
			OutputForPrompt string `json:"output_for_prompt"`
			EditsApplied    *struct {
				Concise string `json:"tool_output_for_prompt_concise"`
				Prompt  string `json:"tool_output_for_prompt"`
			} `json:"EditsApplied"`
		}
		if err := json.Unmarshal(rawOutput, &meta); err == nil {
			if meta.EditsApplied != nil {
				if s := strings.TrimSpace(meta.EditsApplied.Concise); s != "" {
					return truncateText(s, 2000)
				}
				if s := strings.TrimSpace(meta.EditsApplied.Prompt); s != "" {
					return truncateText(s, 2000)
				}
			}
			if s := strings.TrimSpace(meta.OutputForPrompt); s != "" {
				return truncateText(s, 2000)
			}
		}
	}
	if len(diffPaths) > 0 {
		return truncateText("Updated "+strings.Join(diffPaths, ", "), 2000)
	}
	if s := strings.TrimSpace(rawOrString(rawOutput)); s != "" && s != "{}" && s != "[]" {
		return truncateText(s, 2000)
	}
	return ""
}

func parseGrokLine(line string) []StreamEvent {
	var env struct {
		Type       string            `json:"type"`
		Data       string            `json:"data"`
		Text       string            `json:"text"`
		MessageID  string            `json:"messageId"`
		Signature  string            `json:"signature"`
		ToolCallID string            `json:"toolCallId"`
		ToolName   string            `json:"toolName"`
		Title      string            `json:"title"`
		Kind       string            `json:"kind"`
		Status     string            `json:"status"`
		RawInput   json.RawMessage   `json:"rawInput"`
		RawOutput  json.RawMessage   `json:"rawOutput"`
		Content    []json.RawMessage `json:"content"`
		SessionID  string            `json:"sessionId"`
		SessionID2 string            `json:"session_id"`
		StopReason string            `json:"stopReason"`
		Message    string            `json:"message"`
		Error      string            `json:"error"`
		Usage      *grokUsagePayload `json:"usage"`
	}
	if err := json.Unmarshal([]byte(line), &env); err != nil {
		return nil
	}
	var out []StreamEvent
	switch env.Type {
	case "thought":
		if env.Data != "" {
			out = append(out, StreamEvent{Type: "thinking", Text: env.Data})
		}
	case "text":
		if env.Data != "" {
			out = append(out, StreamEvent{Type: "delta", Text: env.Data})
		}
	case "tool_call":
		name := strings.TrimSpace(env.ToolName)
		if name == "" {
			name = strings.TrimSpace(env.Title)
		}
		if name == "" {
			name = strings.TrimSpace(env.Kind)
		}
		if name == "" {
			name = "tool"
		}
		input := strings.TrimSpace(rawOrString(env.RawInput))
		if input == "" || input == "{}" {
			input = strings.TrimSpace(env.Title)
		}
		out = append(out, StreamEvent{
			Type: "tool",
			Tool: &ToolEntry{
				ID:     strings.TrimSpace(env.ToolCallID),
				Name:   name,
				Status: normalizeGrokToolStatus(env.Status),
				Input:  truncateText(input, 800),
			},
		})
	case "tool_call_update":
		name := strings.TrimSpace(env.ToolName)
		if name == "" {
			name = strings.TrimSpace(env.Title)
		}
		out = append(out, StreamEvent{
			Type: "tool",
			Tool: &ToolEntry{
				ID:     strings.TrimSpace(env.ToolCallID),
				Name:   name,
				Status: normalizeGrokToolStatus(env.Status),
				Output: extractGrokToolOutput(env.RawOutput, env.Content),
			},
		})
	case "usage":
		// Only treat a usage event as single-call context size when Grok tags it
		// with a per-response messageId or signature; untagged daemon/turn-total
		// usage lines aggregate across tool calls.
		isSingleCall := strings.TrimSpace(env.MessageID) != "" || strings.TrimSpace(env.Signature) != ""
		if u := env.Usage.toUsage(isSingleCall); u != nil {
			out = append(out, StreamEvent{Type: "usage", Usage: u})
		}
	case "end":
		sid := strings.TrimSpace(env.SessionID)
		if sid == "" {
			sid = strings.TrimSpace(env.SessionID2)
		}
		if sid != "" {
			out = append(out, StreamEvent{Type: "meta", ExternalID: sid})
		}
		if u := env.Usage.toUsage(false); u != nil {
			out = append(out, StreamEvent{Type: "usage", Usage: u})
		}
		if errMsg := strings.TrimSpace(env.Error); errMsg != "" {
			out = append(out, StreamEvent{Type: "error", Error: errMsg})
		} else if sr := strings.ToLower(strings.TrimSpace(env.StopReason)); sr != "" && sr != "end_turn" {
			out = append(out, StreamEvent{Type: "error", Error: "grok stopped early: " + sr})
		}
	case "error":
		if env.Text != "" {
			out = append(out, StreamEvent{Type: "delta", Text: env.Text, finalReply: true})
		}
		msg := strings.TrimSpace(env.Message)
		if msg == "" {
			msg = strings.TrimSpace(env.Error)
		}
		if msg == "" {
			msg = "grok turn failed"
		}
		out = append(out, StreamEvent{Type: "error", Error: msg})
	}
	return out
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

func formatToolDisplay(name, input string) string {
	name = strings.TrimSpace(name)
	hint := extractToolTargetHint(input)
	if name == "" {
		return hint
	}
	if hint == "" {
		return name
	}
	return name + " · " + hint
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

func extractToolTargetHint(input string) string {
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
						return truncateText(u, 44)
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
						return truncateText(clean, 40)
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

func copyStream(w io.Writer, flush func(), ch <-chan StreamEvent, done <-chan struct{}) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flush()
		case ev, ok := <-ch:
			if !ok {
				return
			}
			data, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, data); err != nil {
				return
			}
			flush()
			if ev.Type == "done" || ev.Type == "error" {
				return
			}
		}
	}
}
