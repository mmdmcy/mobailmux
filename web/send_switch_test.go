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
`
	if out, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("snapshot session view UI: %v\n%s", err, out)
	}
}
