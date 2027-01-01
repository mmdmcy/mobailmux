package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseAgyUsageJSON(t *testing.T) {
	raw := []byte("Fetching...\r{\"status\":\"SUCCESS\",\"command\":{\"name\":\"usage\",\"data\":{\"groups\":[{\"name\":\"Gemini Models\",\"description\":\"Models within this group: Gemini Neon\",\"buckets\":[{\"id\":\"gemini-5h\",\"name\":\"Five Hour Limit Remaining\",\"window\":\"5h\",\"remaining_fraction\":0.959,\"reset_time\":\"2027-01-01T12:56:13Z\"},{\"id\":\"gemini-weekly\",\"name\":\"Weekly Limit Remaining\",\"window\":\"weekly\",\"remaining_fraction\":0.80,\"reset_time\":\"2027-01-08T08:58:45Z\"}]}]}}}")
	rep, err := parseAgyUsageJSON(raw)
	if err != nil {
		t.Fatalf("parseAgyUsageJSON: %v", err)
	}
	if rep.State != "ok" || len(rep.Groups) != 1 || len(rep.Groups[0].Buckets) != 2 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	b0 := rep.Groups[0].Buckets[0]
	if b0.Label != "5-hour limit" || b0.RemainingPercent != 95.9 || b0.UsedPercent != 4.1 {
		t.Fatalf("unexpected 5h bucket: %+v", b0)
	}
	b1 := rep.Groups[0].Buckets[1]
	if b1.Label != "Weekly limit" || b1.RemainingPercent != 80 || b1.UsedPercent != 20 {
		t.Fatalf("unexpected weekly bucket: %+v", b1)
	}
}

func TestParseCodexRateLimitsResultPrivacy(t *testing.T) {
	raw := json.RawMessage(`{
		"accountId": "secret-account-uuid",
		"email": "jane@example.com",
		"rateLimits": {
			"limitId": "codex",
			"planType": "prolite",
			"primary": {"usedPercent": 12.5, "windowDurationMins": 300, "resetsAt": 1799388001},
			"secondary": {"usedPercent": 3, "windowDurationMins": 10080, "resetsAt": 1799992801}
		}
	}`)
	rep, err := parseCodexRateLimitsResult(raw)
	if err != nil {
		t.Fatalf("parseCodexRateLimitsResult: %v", err)
	}
	if rep.State != "ok" || rep.Plan != "prolite" || len(rep.Groups) != 1 || len(rep.Groups[0].Buckets) != 2 {
		t.Fatalf("unexpected codex report: %+v", rep)
	}
	if rep.Groups[0].Buckets[0].Label != "5-hour limit" || rep.Groups[0].Buckets[0].UsedPercent != 12.5 {
		t.Fatalf("unexpected primary bucket: %+v", rep.Groups[0].Buckets[0])
	}
	if rep.Groups[0].Buckets[1].Label != "7-day limit" || rep.Groups[0].Buckets[1].RemainingPercent != 97 {
		t.Fatalf("unexpected secondary bucket: %+v", rep.Groups[0].Buckets[1])
	}
	encoded, _ := json.Marshal(rep)
	s := string(encoded)
	if strings.Contains(s, "secret-account-uuid") || strings.Contains(s, "jane@example.com") {
		t.Fatalf("serialized usage leaked private account fields: %s", s)
	}
}

func TestUsageEndpointLiveCacheRefreshAndSession(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	agy := writeScript(t, tmp, "mock-agy", `
if [ "$1" = "usage" ]; then
  echo '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.92,"reset_time":"2027-01-01T15:00:00Z"}]}]}}}'
  exit 0
fi
[ "$1" = "models" ] && exit 0
`)
	codex := writeScript(t, tmp, "mock-codex", `
if [ "$1" = "app-server" ]; then
  while IFS= read -r line; do
    case "$line" in
      *'"method":"initialize"'*)
        echo '{"id":1,"result":{"userAgent":"mock"}}'
        ;;
      *'"method":"account/rateLimits/read"'*)
        echo '{"id":2,"result":{"accountId":"should-never-leak","rateLimits":{"limitId":"codex","planType":"plus","primary":{"usedPercent":15,"windowDurationMins":10080,"resetsAt":1799388001}}}}'
        exit 0
        ;;
    esac
  done
  exit 0
fi
`)
	grok := writeScript(t, tmp, "mock-grok", `
if [ "$1" = "usage" ] && [ "$2" = "--json" ]; then
  echo "Error: grok usage can't show your plan's usage here yet. Run /usage inside grok instead." >&2
  exit 1
fi
`)

	srv, ts, token, root, _ := newTestServer(t, agy, codex)
	srv.grokBin = grok

	// Unauthenticated request must fail closed.
	unauthResp, err := http.Get(ts.URL + "/api/usage")
	if err != nil {
		t.Fatalf("GET /api/usage unauth: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauthResp.StatusCode)
	}

	// Create a session with persisted usage.
	sess, err := srv.sessions.create("agy", root, "gemini-neon", "", "Usage check", "")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := srv.sessions.appendMessage(sess.ID, Message{
		ID:   "m1",
		Role: "assistant",
		Text: "done",
		Usage: &Usage{
			ContextTokens:   123456,
			InputTokens:     123456,
			OutputTokens:    1200,
			CacheReadTokens: 100000,
			ThinkingTokens:  4000,
			TotalTokens:     128656,
		},
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("appendMessage: %v", err)
	}

	fetchUsage := func(query string) UsageReport {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/usage"+query, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /api/usage%s: %v", query, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		var rep UsageReport
		if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
			t.Fatalf("decode UsageReport: %v", err)
		}
		return rep
	}

	first := fetchUsage("?session=" + sess.ID)
	if first.Cached {
		t.Fatalf("expected first fetch not cached")
	}
	if first.Session == nil || first.Session.ContextTokens != 123456 || first.Session.Turns != 1 {
		t.Fatalf("unexpected session usage: %+v", first.Session)
	}
	byID := map[string]HarnessUsageReport{}
	for _, h := range first.Harnesses {
		byID[h.ID] = h
	}
	if byID["agy"].State != "ok" || len(byID["agy"].Groups) != 1 || byID["agy"].Groups[0].Buckets[0].RemainingPercent != 92 {
		t.Fatalf("unexpected agy usage: %+v", byID["agy"])
	}
	if byID["codex"].State != "ok" || byID["codex"].Plan != "plus" || byID["codex"].Groups[0].Buckets[0].UsedPercent != 15 {
		t.Fatalf("unexpected codex usage: %+v", byID["codex"])
	}
	if byID["grok"].State != "tui_only" {
		t.Fatalf("unexpected grok usage: %+v", byID["grok"])
	}

	// Second call within TTL must hit cache.
	second := fetchUsage("")
	if !second.Cached || second.CooldownSec <= 0 {
		t.Fatalf("expected second fetch to be cached with cooldown, got cached=%v cooldown=%d", second.Cached, second.CooldownSec)
	}

	// refresh=1 inside the cooldown window must still return cached (rate-limit guard).
	throttled := fetchUsage("?refresh=1")
	if !throttled.Cached || throttled.CooldownSec <= 0 {
		t.Fatalf("expected refresh=1 within cooldown to stay cached, got cached=%v cooldown=%d", throttled.Cached, throttled.CooldownSec)
	}

	// Once cooldown passes, refresh=1 bypasses cache.
	srv.usageCache.mu.Lock()
	srv.usageCache.cooldownOverride = 5 * time.Millisecond
	srv.usageCache.mu.Unlock()
	time.Sleep(15 * time.Millisecond)
	refreshed := fetchUsage("?refresh=1")
	if refreshed.Cached {
		t.Fatalf("expected refresh=1 after cooldown to bypass cache")
	}
}

func TestUsageSingleflightAndStaleFallback(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	countFile := filepath.Join(tmp, "agy-calls.log")
	failFlag := filepath.Join(tmp, "fail-agy")

	agy := writeScript(t, tmp, "mock-agy", `
if [ "$1" = "usage" ]; then
  echo call >> "`+countFile+`"
  sleep 0.15
  if [ -f "`+failFlag+`" ]; then
    exit 1
  fi
  echo '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.91,"reset_time":"2027-01-01T15:00:00Z"}]}]}}}'
  exit 0
fi
[ "$1" = "models" ] && exit 0
`)
	codex := writeScript(t, tmp, "mock-codex", `[ "$1" = "app-server" ] && exit 1`)

	srv, ts, token, _, _ := newTestServer(t, agy, codex)
	srv.grokBin = filepath.Join(tmp, "missing-grok")

	// 4 concurrent requests must coalesce into exactly 1 agy CLI invocation.
	errCh := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() {
			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/usage", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errCh <- err
				return
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errCh <- http.ErrHandlerTimeout
				return
			}
			errCh <- nil
		}()
	}
	for i := 0; i < 4; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent /api/usage failed: %v", err)
		}
	}
	rawCount, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("read countFile: %v", err)
	}
	calls := len(strings.Split(strings.TrimSpace(string(rawCount)), "\n"))
	if calls != 1 {
		t.Fatalf("singleflight agy calls = %d, want 1", calls)
	}

	// Simulate transient upstream error after cooldown: last good buckets stay visible with stale=true.
	if err := os.WriteFile(failFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.usageCache.mu.Lock()
	srv.usageCache.cooldownOverride = 5 * time.Millisecond
	srv.usageCache.mu.Unlock()
	time.Sleep(15 * time.Millisecond)

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/usage?refresh=1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/usage?refresh=1: %v", err)
	}
	defer resp.Body.Close()
	var rep UsageReport
	if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(rep.Harnesses) == 0 || rep.Harnesses[0].ID != "agy" || !rep.Harnesses[0].Stale || len(rep.Harnesses[0].Groups) != 1 {
		t.Fatalf("expected stale fallback preserving agy groups, got %+v", rep.Harnesses)
	}
}

func TestCommandsAndUsageBrowser(t *testing.T) {
	if os.Getenv("MBX_BROWSER_TEST") != "1" {
		t.Skip("opt-in Chromium test")
	}
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	// Seed isolated user skills for both agy and codex.
	for _, dir := range []string{
		filepath.Join(tmp, ".gemini", "config", "skills", "lean-engineering"),
		filepath.Join(tmp, ".codex", "skills", "lean-engineering"),
		filepath.Join(tmp, ".gemini", "config", "skills", "frontend-design"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(dir)
		content := "---\nname: " + name + "\ndescription: Test skill " + name + " for browser verification.\n---\n# " + name + "\n"
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	agy := writeScript(t, tmp, "mock-agy", `
if [ "$1" = "usage" ]; then
  echo '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","description":"Models within this group: Gemini Neon, Gemini Helium","buckets":[{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.96,"reset_time":"2027-01-01T15:30:00Z"},{"id":"gemini-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.88,"reset_time":"2027-01-08T09:00:00Z"}]}]}}}'
  exit 0
fi
[ "$1" = "models" ] && exit 0
echo '{"event":"init","conversation_id":"usage-browser-conv"}'
echo '{"event":"step_update","step_update":{"step_index":1,"state":"RUNNING","text_delta":"Working on your task..."}}'
sleep 8
echo '{"event":"step_update","step_update":{"step_index":2,"state":"DONE","text_delta":" All done!"}}'
echo '{"event":"result","result":{"status":"SUCCESS","response":"Working on your task... All done!"}}'
`)
	codex := writeScript(t, tmp, "mock-codex", `
if [ "$1" = "app-server" ]; then
  while IFS= read -r line; do
    case "$line" in
      *'"method":"initialize"'*)
        echo '{"id":1,"result":{"userAgent":"mock"}}'
        ;;
      *'"method":"model/list"'*)
        echo '{"id":2,"result":{"data":[{"id":"gpt-5.4","model":"gpt-5.4","displayName":"GPT-5.4","defaultReasoningEffort":"medium","isDefault":true,"supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"medium"},{"reasoningEffort":"high"}]}]}}'
        ;;
      *'"method":"config/read"'*)
        echo '{"id":3,"result":{"config":{"model":"gpt-5.4","model_reasoning_effort":"medium"}}}'
        ;;
      *'"method":"account/rateLimits/read"'*)
        echo '{"id":2,"result":{"rateLimits":{"limitId":"codex","planType":"prolite","primary":{"usedPercent":7,"windowDurationMins":10080,"resetsAt":1799388001}}}}'
        exit 0
        ;;
    esac
  done
  exit 0
fi
echo '{"type":"thread.started","thread_id":"019afbad-1234-7777-8888-0123456789cd"}'
read -r _prompt
echo '{"type":"item.completed","item":{"type":"agent_message","text":"Codex reply"}}'
echo '{"type":"turn.completed"}'
`)

	srv, ts, token, root, _ := newTestServer(t, agy, codex)
	srv.skillsHome = tmp
	defer func() {
		srv.runs.cancelAll()
		srv.turnWG.Wait()
	}()
	if err := os.MkdirAll(filepath.Join(root, "demo"), 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "testdata/commands_usage.cjs", ts.URL, filepath.Join(root, "demo"))
	cmd.Stdin = strings.NewReader(token)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("commands_usage browser test failed: %v\n%s", err, out)
	}
}
