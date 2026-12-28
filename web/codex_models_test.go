package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Both pages, the configured model and the model-specific efforts matter.
// A fabricated model ensures tests cannot pass by shipping a static list.
const mockCatalog = `
if [ "$1" = app-server ]; then
 read -r init
 echo '{"id":1,"result":{}}'
 read -r initialized
 read -r list
 echo '{"method":"notice"}'
 echo '{"id":2,"result":{"data":[{"model":"gpt-6-luna","displayName":"Luna","defaultReasoningEffort":"medium","supportedReasoningEfforts":[{"reasoningEffort":"medium"},{"reasoningEffort":"high"}]},{"model":"hidden","hidden":true},{"model":"--invalid"}],"nextCursor":"page2"}}'
 read -r next
 case "$next" in *page2*) ;; *) exit 1 ;; esac
 echo '{"id":3,"result":{"data":[{"model":"gpt-6.1-terra","defaultReasoningEffort":"low","supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"high"}]},{"model":"qa-model","isDefault":true,"defaultReasoningEffort":"max","supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"xhigh"},{"reasoningEffort":"max"},{"reasoningEffort":"ultra"},{"reasoningEffort":"persistent"}]},{"model":"qa-no-effort"}]}}'
 read -r config
 echo '{"id":4,"result":{"config":{"model":"gpt-6-luna","model_reasoning_effort":"medium"}}}'
 exit
fi
`

func TestCodexDynamicCatalog(t *testing.T) {
	dir := t.TempDir()
	bin := writeScript(t, dir, "cli", mockCatalog)
	srv := &server{codexBin: bin}
	info := srv.codexInfo(t.Context())
	if len(info.Models) != 4 || info.DefaultModel != "gpt-6-luna" || info.DefaultEffort != "medium" || info.ModelWarning != "" {
		t.Fatalf("catalog: %+v", info)
	}
	for _, tc := range []struct{ model, effort, want string }{
		{"qa-model", "", "max"}, {"qa-model", "persistent", "persistent"}, {"qa-no-effort", "", ""}, {"gpt-6.1-terra", "", "low"},
	} {
		got, effort, err := srv.validateSelection(t.Context(), "codex", tc.model, tc.effort)
		if err != nil || got != tc.model || effort != tc.want {
			t.Errorf("%+v => %s %s %v", tc, got, effort, err)
		}
	}
	for _, bad := range [][2]string{{"qa-no-effort", "medium"}, {"gpt-6-luna", "persistent"}, {"hidden", ""}, {"--bad", ""}} {
		if _, _, err := srv.validateSelection(t.Context(), "codex", bad[0], bad[1]); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := srv.validateSelection(ctx, "codex", "qa-model", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("cancel ignored: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cli"), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	srv.catalog.mu.Lock()
	srv.catalog.expires = time.Time{}
	srv.catalog.mu.Unlock()
	if stale := srv.codexInfo(t.Context()); len(stale.Models) != 4 || stale.ModelWarning == "" {
		t.Fatal("lost cached options on refresh failure")
	}
	fresh := &server{codexBin: bin}
	if fallback := fresh.codexInfo(t.Context()); len(fallback.Models) != 0 || fallback.ModelWarning == "" {
		t.Fatal("missing discovery failure warning")
	}
	if m, e, err := fresh.validateSelection(t.Context(), "codex", "", ""); err != nil || m != "" || e != "" {
		t.Fatal("must defer to CLI defaults")
	}
}

func TestCodexCatalogWrapperTimeout(t *testing.T) {
	bin := writeScript(t, t.TempDir(), "wrapper", "sleep 3 & wait")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := readCodexCatalog(ctx, bin); err == nil || time.Since(start) > 2*time.Second {
		t.Fatal("CLI wrapper blocked catalog after timeout")
	}
}

func TestCodexClearObsoleteEffort(t *testing.T) {
	srv, _, _, root, _ := newTestServer(t, "/bin/true", writeScript(t, t.TempDir(), "codex", mockCatalog))
	sess, err := srv.sessions.create("codex", root, "qa-no-effort", "high", "", "")
	if err != nil {
		t.Fatal(err)
	}
	blank := ""
	turn, status, reason := srv.prepareTurn(httptest.NewRequest("POST", "/", nil), sess.ID, "hi", nil, sess.Model, &blank)
	if status != 200 || turn.effort != "" {
		t.Fatalf("could not clear obsolete effort: %d %s", status, reason)
	}
}

func TestCodexConfigFailureKeepsCatalog(t *testing.T) {
	bin := writeScript(t, t.TempDir(), "cli", strings.Split(mockCatalog, " read -r config")[0]+" exit 1\nfi")
	srv := &server{codexBin: bin}
	info := srv.codexInfo(t.Context())
	if info.ModelWarning == "" || len(info.Models) != 4 || info.DefaultModel != "qa-model" || info.DefaultEffort != "max" {
		t.Fatalf("unexpected defaults after config failure: %+v", info)
	}
}
