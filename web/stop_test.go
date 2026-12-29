package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStopThenCorrect(t *testing.T) {
	for _, harness := range []string{"agy", "codex"} {
		t.Run(harness, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			bin := writeScript(t, dir, "mock", mockCatalog+`
if [ "$1" = exec ]; then
  read -r prompt
else
  for prompt; do :; done
fi
if [ "$prompt" = wrong ]; then
  on_stop() {
    echo '{"event":"error","error":"interrupted"}'
    sleep 0.15
    exit 0
  }
  trap on_stop TERM
  touch ready
  sleep 5
elif [ "$1" = exec ]; then
  echo '{"type":"item.completed","item":{"type":"agent_message","text":"corrected"}}'
else
  echo '{"event":"result","result":{"status":"SUCCESS","response":"corrected"}}'
fi
`)
			s, ts, token, root, _ := newTestServer(t, bin, bin)
			sess, err := s.sessions.create(harness, root, "", "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { s.runs.cancelAll(); s.turnWG.Wait() }()
			path := "/api/sessions/" + sess.ID
			post := func(route, prompt string) string {
				t.Helper()
				rec := authedRequest(t, s, token, http.MethodPost, path+route, map[string]string{"text": prompt})
				if rec.Code >= 300 {
					t.Fatalf("%s: %d %s", route, rec.Code, rec.Body.String())
				}
				return rec.Body.String()
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+path+"/send", strings.NewReader(`{"text":"wrong"}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			res, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != 200 {
				t.Fatal(res.Status)
			}

			for deadline := time.Now().Add(3 * time.Second); ; {
				if _, err := os.Stat(filepath.Join(root, "ready")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("mock did not start")
				}
				time.Sleep(5 * time.Millisecond)
			}
			post("/queue", "paused")
			if !strings.Contains(post("/cancel", ""), `"cancelled":true`) {
				t.Fatal("stop failed")
			}
			rec := authedRequest(t, s, token, http.MethodPost, path+"/send", map[string]string{"text": "correction"})
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), "corrected") || rec.Header().Get("X-Mbx-Session-Id") != sess.ID || rec.Header().Get("X-Mbx-Turn-Id") == "" {
				t.Fatalf("immediate send: %d %s", rec.Code, rec.Body.String())
			}
			raw, err := io.ReadAll(res.Body)
			if err != nil || strings.Contains(string(raw), "event: error") || !strings.Contains(string(raw), `"cancelled":true`) {
				t.Errorf("unexpected stop stream: %s %v", raw, err)
			}
			msgs, err := s.sessions.readHistory(sess.ID)
			if err != nil || len(msgs) != 4 || msgs[1].StopReason != "cancelled" || msgs[2].Text != "correction" || msgs[3].Text != "corrected" {
				t.Fatalf("history: %+v %v", msgs, err)
			}
			if s.runs.isActive(sess.ID) || s.runs.queueCount(sess.ID) != 1 || !s.runs.queuePaused(sess.ID) {
				t.Fatal("correction drained paused queue")
			}
			var drained struct{ Started bool }
			if err := json.Unmarshal([]byte(post("/queue/drain", "")), &drained); err != nil || !drained.Started || s.runs.queuePaused(sess.ID) {
				t.Fatal("could not resume queue")
			}
		})
	}
}

func TestStopBeforeStart(t *testing.T) {
	for _, harness := range []string{"agy", "codex"} {
		ctx, cancel := context.WithCancel(t.Context())
		m := newRunManager()
		run, _ := m.start("session", cancel)
		m.cancel("session")
		var events []StreamEvent
		executeTurn(ctx, run, RunRequest{Harness: harness, Binary: "/bin/false", Cwd: t.TempDir()}, func(ev StreamEvent) { events = append(events, ev) })
		if len(events) != 1 || events[0].Type != "done" || !events[0].Cancelled {
			t.Errorf("%s: %+v", harness, events)
		}
	}
}

func TestStopStaleTurnID(t *testing.T) {
	s, _, token, _, _ := newTestServer(t, "/bin/false", "/bin/false")
	m := s.runs
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	run, _ := m.start("session", cancel)
	defer m.finish("session", run)
	id := m.snapshotLite("session").TurnID
	if id == "" || id != m.snapshot("session").TurnID {
		t.Fatal("missing or inconsistent run ID")
	}
	request := httptest.NewRequest(http.MethodPost, "/api/sessions/session/cancel", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-Mbx-Turn-Id", "earlier-turn")
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, request)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"cancelled":false`) || ctx.Err() != nil {
		t.Fatalf("stale stop affected next turn: %s", rec.Body.String())
	}
	if m.cancelTurn("session", id, false) != run || ctx.Err() == nil {
		t.Fatal("matching stop ignored")
	}
}

func TestStopImportedHistory(t *testing.T) {
	s, _, _, root, _ := newTestServer(t, "/bin/false", "/bin/false")
	s.agyBase = t.TempDir()
	sess, err := s.sessions.create("agy", root, "", "", "", "conversation")
	if err != nil {
		t.Fatal(err)
	}
	path, err := transcriptPathForBase(s.agyBase, sess.ExternalID)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for i, m := range []Message{{Role: "user", Text: "wrong"}, {Role: "assistant", Text: "partial", StopReason: "cancelled"}, {Role: "user", Text: "correction"}, {Role: "assistant", Text: "answer"}} {
		m.CreatedAt = base.Add(time.Duration(i) * time.Minute)
		if err = s.sessions.appendMessage(sess.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	earlier := `{"type":"USER_INPUT","created_at":"2026-01-01T11:00:00Z","content":"earlier"}
{"type":"PLANNER_RESPONSE","created_at":"2026-01-01T11:00:01Z","content":"before"}
`
	interrupted := `{"type":"USER_INPUT","created_at":"2026-01-01T12:00:01Z","content":"wrong"}
{"type":"PLANNER_RESPONSE","created_at":"2026-01-01T12:00:02Z","content":"partial"}
`
	corrected := `{"type":"USER_INPUT","created_at":"2026-01-01T12:02:01Z","content":"correction"}
{"type":"PLANNER_RESPONSE","created_at":"2026-01-01T12:02:02Z","content":"answer"}
`
	for _, body := range []string{earlier, earlier + interrupted, earlier + interrupted + corrected, strings.Replace(earlier, "11:00:", "12:00:", -1) + interrupted + corrected} {
		if err = os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		for i, want := range []string{"earlier", "before", "wrong", "partial", "correction", "answer"} {
			win, err := s.loadSessionWindow(sess, messageWindowQuery{limit: 1, hasBefore: true, before: i + 1}, nil)
			if err != nil || win.Total != 6 || len(win.Messages) != 1 || win.Messages[0].Text != want || (i == 3 && win.Messages[0].StopReason != "cancelled") {
				t.Fatalf("page %d: %+v %v", i, win, err)
			}
		}
	}
}

func TestStopDoesNotHideUnrequestedInterruption(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	bin := writeScript(t, dir, "agy", `echo '{"event":"error","error":"interrupted"}'`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var got string
	executeTurn(ctx, newActiveRun(cancel), RunRequest{Harness: "agy", Binary: bin, Cwd: dir}, func(ev StreamEvent) {
		if ev.Type == "error" {
			got = ev.Error
		}
	})
	if got != "interrupted" {
		t.Fatalf("expected genuine error, got %q", got)
	}
}
