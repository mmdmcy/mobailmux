package main

import (
	"os/exec"
	"testing"
)

func TestSessionActivityDisplay(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	const script = `
const assert = require("node:assert/strict");
const src = require("node:fs").readFileSync("static/app.js", "utf8");
const ctx = {};
require("node:vm").runInNewContext(src.slice(src.indexOf("function formatElapsed("), src.indexOf("function formatLiveRunLabel(")), ctx);
const activity = {phase:"tool", current_tool:"Build", tool_count:1, elapsed_sec:130, quiet_sec:61};
assert.equal(ctx.formatActivity(activity), "Build · 1 tool step · 2m 10s\nNo new events for 1m 1s");
assert.equal(ctx.formatActivity(activity, true), "");
activity.resources = {memory_bytes:256 * 1048576, processes:3, isolated:true};
assert.equal(ctx.formatActivity(activity, true), "256 MiB");
activity.resources.cpu_percent = 231.6;
activity.resources.memory_bytes = 1610612736;
activity.resources.input_wait = true;
assert.equal(ctx.formatActivity(activity), "Build · 1 tool step · 2m 10s\nCPU 232% · 1.5 GiB · 3 processes\nMay need terminal input");
const node = {classList:{toggle(name, on) { node.waiting = on; }}};
ctx.showActivity(node, activity, true);
assert.equal(node.textContent, "CPU 232% · 1.5 GiB\nMay need terminal input");
assert.equal(node.waiting, true);
ctx.showActivity(node, undefined, true);
assert.equal(node.hidden, true);
assert.equal(node.waiting, false);
assert.equal(node.textContent, "");
`
	if out, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("session activity UI: %v\n%s", err, out)
	}
}
