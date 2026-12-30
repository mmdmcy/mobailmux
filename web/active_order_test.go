package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestRunManagerActiveSinceStableAcrossQueueDrain(t *testing.T) {
	rm := newRunManager()
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	run1, err := rm.start("sess-1", cancel1)
	if err != nil {
		t.Fatalf("start run1: %v", err)
	}
	_ = ctx1
	act1 := rm.activity("sess-1")
	if act1 == nil || act1.StartedAt == nil || act1.StartedAt.IsZero() {
		t.Fatalf("expected non-zero activity.StartedAt, got %+v", act1)
	}
	origStart := *act1.StartedAt

	queued, _, _, _, _, err := rm.enqueueOrStart("sess-1", QueuedMessage{
		ID:        "q-1",
		Text:      "follow-up",
		CreatedAt: time.Now().UTC(),
	})
	if err != nil || !queued {
		t.Fatalf("expected queued follow-up, queued=%v err=%v", queued, err)
	}

	time.Sleep(5 * time.Millisecond)
	next, nextRun, _, nextCancel := rm.finishAndPopNext("sess-1", run1, true, nil)
	if next == nil || nextRun == nil {
		t.Fatalf("expected queued follow-up to drain into next run")
	}
	defer nextCancel()

	act2 := rm.activity("sess-1")
	if act2 == nil || act2.StartedAt == nil {
		t.Fatalf("expected activity.StartedAt on drained run, got %+v", act2)
	}
	if !act2.StartedAt.Equal(origStart) {
		t.Fatalf("active_since drifted on queue drain: got %v, want %v", *act2.StartedAt, origStart)
	}
	if !nextRun.started.After(origStart) {
		t.Fatalf("expected drained run.started (%v) to advance past origStart (%v)", nextRun.started, origStart)
	}
}

func TestListAgySummariesLastUserInputTime(t *testing.T) {
	sqliteBin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not installed")
	}

	base := t.TempDir()
	dbPath := filepath.Join(base, "conversation_summaries.db")
	sql := `CREATE TABLE conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		title TEXT,
		preview TEXT,
		workspace_uris TEXT,
		last_modified_time TEXT,
		last_user_input_time TEXT,
		non_top_level INTEGER,
		nesting_depth INTEGER,
		parent_conversation_id TEXT,
		spawner_conversation_id TEXT,
		killed INTEGER
	);
	INSERT INTO conversation_summaries VALUES
		('conv-with-input', 'With input', '', '["file:///tmp/ws"]', '2026-12-30 18:10:00+00:00', '2026-12-30 18:01:00+00:00', 0, 0, '', '', 0),
		('conv-zero-input', 'Zero input', '', '["file:///tmp/ws"]', '2026-12-30 18:09:00+00:00', '0001-01-01 00:00:00+00:00', 0, 0, '', '', 0);`
	if out, err := exec.Command(sqliteBin, dbPath, sql).CombinedOutput(); err != nil {
		t.Fatalf("seed sqlite: %v: %s", err, out)
	}

	got := listAgySummariesFromBaseWithService(context.Background(), base, 10, nil)
	if len(got) != 2 {
		t.Fatalf("got %d summaries, want 2", len(got))
	}
	byExt := map[string]Session{}
	for _, s := range got {
		byExt[s.ExternalID] = s
	}
	withInput := byExt["conv-with-input"]
	wantUserAt := time.Date(2026, 12, 30, 18, 1, 0, 0, time.UTC)
	if withInput.ActiveAt == nil || !withInput.ActiveAt.Equal(wantUserAt) {
		t.Fatalf("conv-with-input ActiveAt = %v, want %v", withInput.ActiveAt, wantUserAt)
	}
	zeroInput := byExt["conv-zero-input"]
	if zeroInput.ActiveAt != nil {
		t.Fatalf("conv-zero-input ActiveAt = %v, want nil for year-0001 sentinel", zeroInput.ActiveAt)
	}
}

func TestActiveSessionSortingStable(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	const script = `
const assert = require("node:assert/strict");
const src = require("node:fs").readFileSync("static/app.js", "utf8");
const ctx = {};
const runFn = src.slice(src.indexOf("function isSessionRunning("), src.indexOf("function hasActiveMessageSelection("));
const sortFns = src.slice(src.indexOf("function sessionTimestamp("), src.indexOf("function isRecentSession("));
require("node:vm").runInNewContext(runFn + "\n" + sortFns, ctx);

const s1 = {
  id: "s1",
  title: "Oldest active",
  active: true,
  active_at: "2026-12-30T18:00:00Z",
  updated_at: "2026-12-30T18:10:00Z",
  activity: { started_at: "2026-12-30T18:00:00Z", quiet_sec: 0 },
};
const s2 = {
  id: "s2",
  title: "Middle active",
  active: true,
  active_at: "2026-12-30T18:02:00Z",
  updated_at: "2026-12-30T18:08:00Z",
  activity: { started_at: "2026-12-30T18:02:00Z", quiet_sec: 15 },
};
const s3 = {
  id: "s3",
  title: "Newest active",
  active: true,
  active_at: "2026-12-30T18:05:00Z",
  updated_at: "2026-12-30T18:05:00Z",
  activity: { started_at: "2026-12-30T18:05:00Z", quiet_sec: 95 },
};

// Default ("recent") puts newest started at top and oldest at bottom, ignoring quiet_sec and updated_at churn.
const order1 = [s1, s2, s3].sort((a, b) => ctx.compareSessions(a, b, "recent")).map((s) => s.id);
assert.deepEqual(order1, ["s3", "s2", "s1"]);

// Simulate s1 emitting fresh output while s3 goes quiet and s2 updates metadata.
s1.activity.quiet_sec = 0;
s1.updated_at = "2026-12-30T18:12:00Z";
s2.updated_at = "2026-12-30T18:11:30Z";
s3.activity.quiet_sec = 240;
const order2 = [s1, s2, s3].sort((a, b) => ctx.compareSessions(a, b, "recent")).map((s) => s.id);
assert.deepEqual(order2, ["s3", "s2", "s1"]);

// Terminal agy-db session uses stable active_at (last_user_input_time), not ticking updated_at.
const term = {
  id: "agy-conv-1",
  title: "Terminal agy",
  active: false,
  open_in_terminal: true,
  active_at: "2026-12-30T18:03:00Z",
  updated_at: "2026-12-30T18:20:00Z",
};
const orderWithTerm = [s1, term, s3, s2].sort((a, b) => ctx.compareSessions(a, b, "recent")).map((s) => s.id);
assert.deepEqual(orderWithTerm, ["s3", "agy-conv-1", "s2", "s1"]);

// "oldest" puts oldest started first without quiet_sec jitter.
const orderOldest = [s3, s1, s2].sort((a, b) => ctx.compareSessions(a, b, "oldest")).map((s) => s.id);
assert.deepEqual(orderOldest, ["s1", "s2", "s3"]);

// Equal active_at breaks ties deterministically by id.
const tieB = { id: "b-id", title: "Same", active: true, active_at: "2026-12-30T18:05:00Z", updated_at: "2026-12-30T18:05:00Z" };
const tieA = { id: "a-id", title: "Same", active: true, active_at: "2026-12-30T18:05:00Z", updated_at: "2026-12-30T18:05:00Z" };
assert.deepEqual([tieB, tieA].sort((a, b) => ctx.compareSessions(a, b, "recent")).map((s) => s.id), ["a-id", "b-id"]);

// Idle sessions still sort by updated_at descending.
const idleOld = { id: "i1", active: false, updated_at: "2026-12-30T17:00:00Z" };
const idleNew = { id: "i2", active: false, updated_at: "2026-12-30T17:30:00Z" };
assert.deepEqual([idleOld, idleNew].sort((a, b) => ctx.compareSessions(a, b, "recent")).map((s) => s.id), ["i2", "i1"]);
`
	if out, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("active session sorting UI: %v\n%s", err, out)
	}
}
