package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMobileBrowser(t *testing.T) {
	if os.Getenv("MBX_BROWSER_TEST") != "1" {
		t.Skip("opt-in Chromium test")
	}
	testStopBrowser(t, "codex", "mobile")
}

func TestStopBrowser(t *testing.T) {
	if os.Getenv("MBX_BROWSER_TEST") != "1" {
		t.Skip("opt-in Chromium test")
	}
	for _, harness := range []string{"agy", "codex"} {
		for _, scenario := range []string{"slow-cancel", "slow-send", "failed-cancel", "failed-refresh"} {
			t.Run(harness+"/"+scenario, func(t *testing.T) {
				testStopBrowser(t, harness, scenario)
			})
		}
	}
}

func testStopBrowser(t *testing.T, harness, scenario string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	agy := writeScript(t, tmp, "mock-agy", `
[ "$1" = models ] && exit 0
echo '{"event":"init","conversation_id":"stop-test"}'
for prompt do :; done
[ "$prompt" = "Use the blue folder" ] || exec sleep 45
echo '{"event":"step_update","step_update":{"step_index":1,"state":"DONE","text_delta":"Opened blue folder"}}'
echo '{"event":"result","result":{"status":"SUCCESS","response":"Opened blue folder"}}'
`)
	codex := writeScript(t, tmp, "mock-codex", mockCatalog+`
echo '{"type":"thread.started","thread_id":"019afbad-1234-7777-8888-0123456789ab"}'
read -r prompt
[ "$prompt" = "Use the blue folder" ] || exec sleep 45
echo '{"type":"item.completed","item":{"type":"agent_message","text":"Opened blue folder"}}'
echo '{"type":"turn.completed"}'
`)
	srv, ts, token, root, _ := newTestServer(t, agy, codex)
	defer func() {
		srv.runs.cancelAll()
		srv.turnWG.Wait()
	}()

	if err := os.Mkdir(filepath.Join(root, harness), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "testdata/stop.cjs", ts.URL, harness, scenario)
	cmd.Stdin = strings.NewReader(token)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("browser: %v\n%s", err, out)
	}
}

func TestDraftTabsBrowser(t *testing.T) {
	if os.Getenv("MBX_BROWSER_TEST") != "1" {
		t.Skip("opt-in Chromium test")
	}
	testStopBrowser(t, "codex", "draft-tabs")
}

func TestSidebarResizeBrowser(t *testing.T) {
	if os.Getenv("MBX_BROWSER_TEST") != "1" {
		t.Skip("opt-in Chromium test")
	}
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	agy := writeScript(t, tmp, "mock-agy", `[ "$1" = models ] && exit 0`)
	codex := writeScript(t, tmp, "mock-codex", mockCatalog)
	srv, ts, token, root, _ := newTestServer(t, agy, codex)
	defer func() {
		srv.runs.cancelAll()
		srv.turnWG.Wait()
	}()
	if err := os.Mkdir(filepath.Join(root, "demo"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "testdata/sidebar_resize.cjs", ts.URL)
	cmd.Stdin = strings.NewReader(token)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("browser: %v\n%s", err, out)
	}
}
