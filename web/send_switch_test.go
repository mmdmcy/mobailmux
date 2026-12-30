package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestReadManagedAgyWindowIncludesPendingLocalUserBeforeTranscriptCatchesUp(t *testing.T) {
	base := t.TempDir()
	dataDir := t.TempDir()
	convID := "conv-pending-user-1"
	logDir := filepath.Join(base, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatalf("mkdir logs: %v", err)
	}

	t0 := time.Date(2026, 12, 30, 18, 0, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Minute)
	t2 := t0.Add(5 * time.Minute)

	// Existing agy transcript has two completed turns (4 entries) so agyWin.Total > len(history).
	transcriptPath := filepath.Join(logDir, "transcript_full.jsonl")
	initialTranscript := "" +
		fmt.Sprintf(`{"type":"USER_INPUT","created_at":"%s","content":"<USER_REQUEST>\nfirst question\n</USER_REQUEST>"}`+"\n", t0.Format(time.RFC3339Nano)) +
		fmt.Sprintf(`{"type":"PLANNER_RESPONSE","created_at":"%s","content":"first answer"}`+"\n", t0.Add(5*time.Second).Format(time.RFC3339Nano)) +
		fmt.Sprintf(`{"type":"USER_INPUT","created_at":"%s","content":"<USER_REQUEST>\nsecond question\n</USER_REQUEST>"}`+"\n", t1.Format(time.RFC3339Nano)) +
		fmt.Sprintf(`{"type":"PLANNER_RESPONSE","created_at":"%s","content":"second answer"}`+"\n", t1.Add(5*time.Second).Format(time.RFC3339Nano))
	if err := os.WriteFile(transcriptPath, []byte(initialTranscript), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	store, err := newSessionStore(dataDir, []string{base})
	if err != nil {
		t.Fatalf("newSessionStore: %v", err)
	}
	sess, err := store.create("agy", base, "", "", "Switch Test", convID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	// Persist the just-sent local user prompt right as the active turn starts,
	// before agy -p has written USER_INPUT to transcript_full.jsonl.
	if err := store.appendMessage(sess.ID, Message{
		Role:      "user",
		Text:      "just sent prompt",
		CreatedAt: t2,
	}); err != nil {
		t.Fatalf("append local user message: %v", err)
	}
	localPath, history, _, err := store.getOrBuildHistoryIndex(sess.ID)
	if err != nil {
		t.Fatalf("getOrBuildHistoryIndex: %v", err)
	}
	cutoff := t2.Add(-2 * time.Second)

	// 1. Before agy writes USER_INPUT: window must already include "just sent prompt" at the end.
	winBefore, err := readManagedAgyWindowWithOptions(base, convID, 40, false, 0, 3, cutoff, localPath, history)
	if err != nil {
		t.Fatalf("readManagedAgyWindowWithOptions (before): %v", err)
	}
	if len(winBefore.Messages) != 5 {
		t.Fatalf("before agy flush: got %d messages, want 5: %+v", len(winBefore.Messages), winBefore.Messages)
	}
	lastBefore := winBefore.Messages[len(winBefore.Messages)-1]
	if lastBefore.Role != "user" || lastBefore.Text != "just sent prompt" {
		t.Fatalf("before agy flush: last message = %+v, want user 'just sent prompt'", lastBefore)
	}

	// 2. After agy writes USER_INPUT and a partial PLANNER_RESPONSE: window must trim the
	// in-progress PLANNER_RESPONSE and keep exactly ONE "just sent prompt" (no duplicate).
	updatedTranscript := initialTranscript +
		fmt.Sprintf(`{"type":"USER_INPUT","created_at":"%s","content":"<USER_REQUEST>\njust sent prompt\n</USER_REQUEST>"}`+"\n", t2.Add(3*time.Second).Format(time.RFC3339Nano)) +
		fmt.Sprintf(`{"type":"PLANNER_RESPONSE","created_at":"%s","content":"partial streaming reply"}`+"\n", t2.Add(4*time.Second).Format(time.RFC3339Nano))
	if err := os.WriteFile(transcriptPath, []byte(updatedTranscript), 0o600); err != nil {
		t.Fatalf("update transcript: %v", err)
	}
	// Bump mtime so transcript index invalidates immediately even on coarse filesystems.
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(transcriptPath, future, future)

	winAfter, err := readManagedAgyWindowWithOptions(base, convID, 40, false, 0, 3, cutoff, localPath, history)
	if err != nil {
		t.Fatalf("readManagedAgyWindowWithOptions (after): %v", err)
	}
	if len(winAfter.Messages) != 5 {
		t.Fatalf("after agy flush: got %d messages, want 5 (no duplicate): %+v", len(winAfter.Messages), winAfter.Messages)
	}
	lastAfter := winAfter.Messages[len(winAfter.Messages)-1]
	if lastAfter.Role != "user" || lastAfter.Text != "just sent prompt" {
		t.Fatalf("after agy flush: last message = %+v, want single user 'just sent prompt'", lastAfter)
	}
}

func TestSnapshotSessionViewPreservesJustSentMessageOnSwitch(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	const script = `
const assert = require("node:assert/strict");
const src = require("node:fs").readFileSync("static/app.js", "utf8");

// Verify detachThisStream always waits for POST /send headers before aborting the SSE stream.
const detachIdx = src.indexOf("const detachThisStream = () => {");
assert.ok(detachIdx > 0, "detachThisStream missing");
const detachSnippet = src.slice(detachIdx, detachIdx + 320);
assert.ok(detachSnippet.includes("if (start) start.then(() => ac.abort(), () => ac.abort());"), "detachThisStream must await start before aborting");

// Run buildMessagesWithActiveRun + cacheSessionView + snapshotCurrentSessionView in VM.
const block = src.slice(src.indexOf("function buildMessagesWithActiveRun("), src.indexOf("async function selectSession("));
const liveRuns = [];
const ctx = {
  state: {
    activeId: "sess-a",
    activeSession: { id: "sess-a", title: "Session A", active: true },
    loadingSession: false,
    streaming: true,
    turnId: "turn-1",
    totalMessages: 2,
    hasMoreMessages: false,
    nextBefore: 0,
    queuedMessages: [],
    subagents: [],
    liveRun: { startedAtMs: Date.now() - 2000, phase: "streaming", currentTool: "" },
    messages: [
      { id: "m1", role: "user", text: "earlier" },
      { id: "local-1", role: "user", text: "just sent message", localOnly: true },
      { role: "assistant", text: "working on it", thinking: "", tools: [], live: true, localOnly: true },
    ],
    sessionViewCache: new Map(),
  },
  startLiveRun(info) { liveRuns.push(info); },
  stopLiveRun() { liveRuns.push(null); },
};
require("node:vm").runInNewContext(block, ctx);

// Snapshot Session A before switching to Session B.
ctx.snapshotCurrentSessionView("sess-a");
const cached = ctx.state.sessionViewCache.get("sess-a");
assert.ok(cached, "expected cached snapshot for sess-a");
assert.equal(cached.active, true);
assert.equal(cached.messages.length, 2);
assert.equal(cached.messages[1].text, "just sent message");
assert.equal(cached.active_run.text, "working on it");

// Rebuilding messages from cached snapshot on switch back shows both just-sent user msg and live assistant bubble immediately.
const restored = ctx.buildMessagesWithActiveRun(cached);
assert.equal(restored.length, 3);
assert.equal(restored[1].role, "user");
assert.equal(restored[1].text, "just sent message");
assert.equal(restored[2].role, "assistant");
assert.equal(restored[2].live, true);
assert.equal(restored[2].text, "working on it");
assert.ok(cached.active_run.started_at, "snapshot must persist absolute started_at");

// Stale cached "starting" snapshot must reconcile against fresher sidebar activity (phase + started_at).
const sixMinAgoIso = new Date(Date.now() - 412 * 1000).toISOString();
const staleSnap = {
  session: { id: "sess-a", title: "Session A", active: true },
  messages: [{ id: "u1", role: "user", text: "go" }],
  active: true,
  active_run: { phase: "starting", current_tool: "", elapsed_sec: 0, text: "", tools: [] },
};
const reconciled = ctx.reconcileCachedSessionView(staleSnap, {
  id: "sess-a",
  active: true,
  activity: { phase: "tool", current_tool: "run_command", started_at: sixMinAgoIso, elapsed_sec: 412 },
});
assert.equal(reconciled.active_run.phase, "tool");
assert.equal(reconciled.active_run.current_tool, "run_command");
assert.equal(reconciled.active_run.started_at, sixMinAgoIso);
liveRuns.length = 0;
ctx.buildMessagesWithActiveRun(reconciled);
assert.equal(liveRuns.length, 1);
assert.equal(liveRuns[0].phase, "tool");
assert.equal(liveRuns[0].currentTool, "run_command");
assert.ok(Math.abs(liveRuns[0].startedAtMs - Date.parse(sixMinAgoIso)) < 1500, "startedAtMs must match server started_at, not reset to 0s");

// If sidebar already reports the session idle, cached active_run must not falsely start streaming.
const finishedReconciled = ctx.reconcileCachedSessionView(staleSnap, { id: "sess-a", active: false });
assert.equal(finishedReconciled.active, false);
assert.equal(finishedReconciled.active_run, null);
`
	if out, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("snapshot session view UI: %v\n%s", err, out)
	}
}

func TestAgyCumulativeUsageAttachesPerCallContextTokens(t *testing.T) {
	base := t.TempDir()
	dataDir := t.TempDir()
	convID := "conv-agy-ctx-1"
	logDir := filepath.Join(base, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatalf("mkdir logs: %v", err)
	}

	t0 := time.Date(2026, 12, 30, 20, 0, 0, 0, time.UTC)
	t1 := t0.Add(11 * time.Minute)
	transcriptPath := filepath.Join(logDir, "transcript_full.jsonl")
	transcript := "" +
		fmt.Sprintf(`{"step_index":1,"type":"USER_INPUT","created_at":"%s","content":"<USER_REQUEST>\ninitial\n</USER_REQUEST>"}`+"\n", t0.Format(time.RFC3339Nano)) +
		fmt.Sprintf(`{"step_index":2,"type":"PLANNER_RESPONSE","created_at":"%s","content":"ok","input_tokens":2000,"cache_read_tokens":150000,"output_tokens":500}`+"\n", t0.Add(5*time.Second).Format(time.RFC3339Nano)) +
		fmt.Sprintf(`{"step_index":3,"type":"USER_INPUT","created_at":"%s","content":"<USER_REQUEST>\nstatus check\n</USER_REQUEST>"}`+"\n", t1.Format(time.RFC3339Nano)) +
		fmt.Sprintf(`{"step_index":4,"type":"PLANNER_RESPONSE","created_at":"%s","content":"partial","input_tokens":2256,"cache_read_tokens":274962,"output_tokens":300}`+"\n", t1.Add(30*time.Second).Format(time.RFC3339Nano))
	if err := os.WriteFile(transcriptPath, []byte(transcript), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	store, err := newSessionStore(dataDir, []string{base})
	if err != nil {
		t.Fatalf("newSessionStore: %v", err)
	}
	sess, err := store.create("agy", base, "", "", "Context Test", convID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := store.appendMessage(sess.ID, Message{
		Role:      "user",
		Text:      "status check",
		CreatedAt: t1,
	}); err != nil {
		t.Fatalf("append user: %v", err)
	}
	// Simulate a cancelled agy turn saved with cumulative stream-json usage (322M total).
	if err := store.appendMessage(sess.ID, Message{
		Role:       "assistant",
		Text:       "partial stopped reply",
		StopReason: "cancelled",
		Usage: &Usage{
			InputTokens:     5351676,
			CacheReadTokens: 317050770,
			OutputTokens:    852439,
			TotalTokens:     6204115,
		},
		CreatedAt: t1.Add(45 * time.Second),
	}); err != nil {
		t.Fatalf("append stopped assistant: %v", err)
	}

	localPath, history, _, err := store.getOrBuildHistoryIndex(sess.ID)
	if err != nil {
		t.Fatalf("getOrBuildHistoryIndex: %v", err)
	}
	win, err := readManagedAgyWindowWithOptions(base, convID, 40, false, 0, 3, time.Time{}, localPath, history)
	if err != nil {
		t.Fatalf("readManagedAgyWindowWithOptions: %v", err)
	}
	if len(win.Messages) != 4 {
		t.Fatalf("got %d messages, want 4: %+v", len(win.Messages), win.Messages)
	}
	// Transcript PLANNER_RESPONSE carries per-call ContextTokens.
	if got := win.Messages[1].Usage.ContextTokens; got != 152000 {
		t.Fatalf("transcript msg ContextTokens = %d, want 152000", got)
	}
	// Spliced stopped local message gets per-call ContextTokens from transcript instead of 322M cumulative.
	stopped := win.Messages[3]
	if stopped.StopReason != "cancelled" || stopped.Usage == nil {
		t.Fatalf("expected stopped assistant with usage, got %+v", stopped)
	}
	if got := stopped.Usage.ContextTokens; got != 277218 {
		t.Fatalf("stopped msg ContextTokens = %d, want 277218", got)
	}

	// Standalone attachAgyContext also resolves cumulative stream-json usage.
	liveUsage := &Usage{InputTokens: 5351676, CacheReadTokens: 317050770, OutputTokens: 852439}
	attachAgyContext(base, convID, liveUsage)
	if liveUsage.ContextTokens != 277218 {
		t.Fatalf("attachAgyContext ContextTokens = %d, want 277218", liveUsage.ContextTokens)
	}

	node, err := exec.LookPath("node")
	if err != nil {
		return
	}
	const jsCheck = `
const assert = require("node:assert/strict");
const src = require("node:fs").readFileSync("static/app.js", "utf8");
const slice = src.slice(src.indexOf("function formatUsage("), src.indexOf("let activeContextDismissKey ="));
const ctx = {};
require("node:vm").runInNewContext(slice, ctx);
const u = { context_tokens: 277218, input_tokens: 5351676, cache_read_tokens: 317050770, output_tokens: 852439 };
assert.equal(ctx.computeContextTokens(u, "agy"), 277218);
assert.ok(ctx.formatUsage(u, "agy").startsWith("277,218 ctx · Cumulative "), ctx.formatUsage(u, "agy"));
const notice = ctx.buildContextNotice([{ role: "assistant", usage: u }], { harness: "agy" }, true);
assert.equal(notice.tier, "warn");
assert.equal(notice.text, "277k ctx · fresh chat advised");
`
	if out, err := exec.Command(node, "-e", jsCheck).CombinedOutput(); err != nil {
		t.Fatalf("agy context notice UI: %v\n%s", err, out)
	}
}

func TestLoadRecoveryAndSelfHealAfterFailedSelect(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	const script = `
const assert = require("node:assert/strict");
const src = require("node:fs").readFileSync("static/app.js", "utf8");

// Check refreshSelectedActivity self-heals failed select even when streaming=true from stale cache,
// and only triggers selectSession when allowSync=true (never re-entrantly from setStatus).
const slice = src.slice(src.indexOf("function formatElapsed("), src.indexOf("function formatLiveRunLabel("));
const synced = [];
const ctx = {
  document: { hidden: false },
  el: { statusLine: { querySelector: () => null } },
  state: {
    activeId: "sess-1",
    streaming: true,
    streamAbort: null,
    stops: new Map(),
    loadingSession: false,
    pollTimer: null,
    selectAbort: null,
    selectRetryTimer: null,
    selectLoadFailed: true,
    liveRun: { startedAtMs: Date.now() - 5000, phase: "starting", currentTool: "", reconnecting: false },
    sessions: [{
      id: "sess-1",
      active: true,
      activity: { phase: "tool", current_tool: "run_command", started_at: new Date(Date.now() - 300000).toISOString() },
    }],
  },
  selectSession(id, keepScroll) { synced.push({ id, keepScroll }); },
};
require("node:vm").runInNewContext(slice, ctx);

// Default allowSync=false (e.g. from setStatus) updates liveRun metrics without re-entrant fetch.
ctx.refreshSelectedActivity();
assert.equal(synced.length, 0);
assert.equal(ctx.state.liveRun.phase, "tool");
assert.equal(ctx.state.liveRun.currentTool, "run_command");

// allowSync=true (from loadSessions) triggers self-heal sync despite streaming=true.
ctx.refreshSelectedActivity(true);
assert.equal(synced.length, 1);
assert.deepEqual(synced[0], { id: "sess-1", keepScroll: true });

// Ensure selectSession keeps cache on transient 5xx and marks timedOut on AbortError.
assert.ok(src.includes("const transient = res.status === 429 || res.status >= 500;"), "selectSession must distinguish transient 5xx");
assert.ok(src.includes("Timed out refreshing conversations"), "loadSessions must report timeouts instead of swallowing AbortError");
assert.ok(src.includes("Timed out loading conversation"), "selectSession must report timeouts clearly");
`
	if out, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("load recovery UI: %v\n%s", err, out)
	}
}
