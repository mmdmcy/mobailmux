package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestValidateURL(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"https://host.example:8462", "https://host.example:8462/"},
		{"https://host.example:8462/chat", "https://host.example:8462/chat"},
		{"  HTTP://127.0.0.1:7348  ", "http://127.0.0.1:7348/"},
	}
	for _, tc := range valid {
		got, err := ValidateURL(tc.in)
		if err != nil {
			t.Fatalf("ValidateURL(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("ValidateURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/html,hi",
		"ftp://host.example/",
		"https://",
		"host.example:8462",
		"https://user:pass@host.example:8462/",
	}
	for _, in := range invalid {
		if got, err := ValidateURL(in); err == nil {
			t.Fatalf("ValidateURL(%q) succeeded with %q, expected error", in, got)
		}
	}
}

func TestLocalListenURL(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "http://127.0.0.1:7348/"},
		{"127.0.0.1:7348", "http://127.0.0.1:7348/"},
		{":9000", "http://127.0.0.1:9000/"},
		{"0.0.0.0:7348", "http://127.0.0.1:7348/"},
		{"[::]:7348", "http://127.0.0.1:7348/"},
		{"[::1]:7348", "http://[::1]:7348/"},
	}
	for _, tc := range cases {
		if got := LocalListenURL(tc.in); got != tc.want {
			t.Fatalf("LocalListenURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveConfigPath(t *testing.T) {
	dir := t.TempDir()
	gotExplicit := ResolveConfigPath("/custom/app.json", "", dir, dir, "linux")
	if gotExplicit != "/custom/app.json" {
		t.Fatalf("explicit path = %q", gotExplicit)
	}
	gotXDG := ResolveConfigPath("", filepath.Join(dir, "xdg"), dir, "", "linux")
	wantXDG := filepath.Join(dir, "xdg", "mobailmux", "app.json")
	if gotXDG != wantXDG {
		t.Fatalf("xdg path = %q, want %q", gotXDG, wantXDG)
	}
	gotWin := ResolveConfigPath("", "", dir, filepath.Join(dir, "AppData"), "windows")
	wantWin := filepath.Join(dir, "AppData", "mobailmux", "app.json")
	if gotWin != wantWin {
		t.Fatalf("windows path = %q, want %q", gotWin, wantWin)
	}
}

func TestSaveAndLoadConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mobailmux", "app.json")
	if err := SaveConfig(path, Config{URL: "https://host.example:8462", Width: 1400, Height: 900}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0600 {
			t.Fatalf("config perms = %o, want 0600", perm)
		}
	}
	cfg, found, err := LoadConfig(path)
	if err != nil || !found {
		t.Fatalf("LoadConfig = (%+v, %v, %v)", cfg, found, err)
	}
	if cfg.URL != "https://host.example:8462/" || cfg.Width != 1400 || cfg.Height != 900 {
		t.Fatalf("loaded cfg = %+v", cfg)
	}
}

func TestResolveTargetPriority(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "app.json")
	if err := SaveConfig(cfgPath, Config{URL: "https://from-config.example:8462/"}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	neverHealthy := func(context.Context, string) bool { return false }
	alwaysHealthy := func(context.Context, string) bool { return true }

	// 1. Flag beats env and config.
	res, err := ResolveTarget(context.Background(), TargetOptions{
		FlagURL:       "https://from-flag.example:8462",
		EnvURL:        "https://from-env.example:8462",
		ConfigPath:    cfgPath,
		HealthChecker: alwaysHealthy,
	})
	if err != nil || res.Source != "flag" || res.URL != "https://from-flag.example:8462/" {
		t.Fatalf("flag priority = (%+v, %v)", res, err)
	}

	// 2. Env beats config.
	res, err = ResolveTarget(context.Background(), TargetOptions{
		EnvURL:        "https://from-env.example:8462",
		ConfigPath:    cfgPath,
		HealthChecker: alwaysHealthy,
	})
	if err != nil || res.Source != "env" || res.URL != "https://from-env.example:8462/" {
		t.Fatalf("env priority = (%+v, %v)", res, err)
	}

	// 3. Config beats local health.
	res, err = ResolveTarget(context.Background(), TargetOptions{
		ConfigPath:    cfgPath,
		HealthChecker: alwaysHealthy,
	})
	if err != nil || res.Source != "config" || res.URL != "https://from-config.example:8462/" {
		t.Fatalf("config priority = (%+v, %v)", res, err)
	}

	// 4. Local health when no config exists.
	missingCfg := filepath.Join(dir, "missing.json")
	res, err = ResolveTarget(context.Background(), TargetOptions{
		ConfigPath:    missingCfg,
		HealthChecker: alwaysHealthy,
	})
	if err != nil || res.Source != "local" || res.URL != "http://127.0.0.1:7348/" || res.NeedsSetup {
		t.Fatalf("local priority = (%+v, %v)", res, err)
	}

	// 5. Setup screen when nothing is configured or healthy.
	res, err = ResolveTarget(context.Background(), TargetOptions{
		ConfigPath:    missingCfg,
		HealthChecker: neverHealthy,
	})
	if err != nil || !res.NeedsSetup || res.Source != "setup" {
		t.Fatalf("setup fallback = (%+v, %v)", res, err)
	}

	// 6. ForceSetup opens setup screen with existing URL prefilled.
	res, err = ResolveTarget(context.Background(), TargetOptions{
		ConfigPath:    cfgPath,
		ForceSetup:    true,
		HealthChecker: alwaysHealthy,
	})
	if err != nil || !res.NeedsSetup || res.URL != "https://from-config.example:8462/" {
		t.Fatalf("force setup = (%+v, %v)", res, err)
	}
}

func TestProbeHealth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	if !ProbeHealth(context.Background(), srv.URL, srv.Client()) {
		t.Fatalf("expected healthy probe for %s", srv.URL)
	}
}
