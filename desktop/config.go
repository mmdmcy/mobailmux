package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultListenAddr = "127.0.0.1:7348"
	defaultWidth      = 1280
	defaultHeight     = 860
	minWindowWidth    = 420
	minWindowHeight   = 560
)

// Config holds persisted desktop client settings in app.json.
type Config struct {
	URL    string `json:"url"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

// TargetOptions describes inputs to URL resolution.
type TargetOptions struct {
	FlagURL       string
	EnvURL        string
	ConfigPath    string
	WebListen     string
	ForceSetup    bool
	HealthChecker func(ctx context.Context, baseURL string) bool
}

// TargetResult reports the resolved URL and where it came from.
type TargetResult struct {
	URL        string `json:"url"`
	Source     string `json:"source"`
	ConfigPath string `json:"config_path"`
	LocalURL   string `json:"local_url"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	NeedsSetup bool   `json:"needs_setup"`
}

// ValidateURL enforces an explicit http or https URL with a host and no userinfo.
func ValidateURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("URL is empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported URL scheme %q (must be http or https)", parsed.Scheme)
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return "", errors.New("URL must include a hostname")
	}
	if parsed.User != nil {
		return "", errors.New("URL must not embed credentials")
	}
	parsed.Scheme = scheme
	if parsed.Path == "" {
		parsed.Path = "/"
	}
	return parsed.String(), nil
}

// ResolveConfigPath picks the config file path for the current platform.
func ResolveConfigPath(explicit, xdgConfigHome, homeDir, userConfigDir, goos string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		return p
	}
	if goos == "windows" {
		if userConfigDir != "" {
			winPath := filepath.Join(userConfigDir, "mobailmux", "app.json")
			if _, err := os.Stat(winPath); err == nil {
				return winPath
			}
			if homeDir != "" {
				unixFallback := filepath.Join(homeDir, ".config", "mobailmux", "app.json")
				if _, err := os.Stat(unixFallback); err == nil {
					return unixFallback
				}
			}
			return winPath
		}
	}
	if xdgConfigHome != "" {
		return filepath.Join(xdgConfigHome, "mobailmux", "app.json")
	}
	if homeDir != "" {
		return filepath.Join(homeDir, ".config", "mobailmux", "app.json")
	}
	if userConfigDir != "" {
		return filepath.Join(userConfigDir, "mobailmux", "app.json")
	}
	return "app.json"
}

// LocalListenURL normalizes an mbx-web listen address into a loopback HTTP URL.
func LocalListenURL(listen string) string {
	addr := strings.TrimSpace(listen)
	if addr == "" {
		addr = defaultListenAddr
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://" + defaultListenAddr + "/"
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		host = "127.0.0.1"
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("http://%s:%s/", host, port)
}

// LoadConfig reads app.json if present. Missing files return (Config{}, false, nil).
func LoadConfig(path string) (Config, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Config{}, false, nil
		}
		return Config{}, false, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, false, fmt.Errorf("parse %s: %w", path, err)
	}
	if strings.TrimSpace(cfg.URL) != "" {
		clean, err := ValidateURL(cfg.URL)
		if err != nil {
			return Config{}, false, fmt.Errorf("config %s: %w", path, err)
		}
		cfg.URL = clean
	}
	return cfg, true, nil
}

// SaveConfig validates and writes app.json atomically with 0600 permissions.
func SaveConfig(path string, cfg Config) error {
	clean, err := ValidateURL(cfg.URL)
	if err != nil {
		return err
	}
	cfg.URL = clean

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".app-*.json.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// ProbeHealth checks whether an mbx-web instance answers 200 OK on /api/health.
func ProbeHealth(ctx context.Context, baseURL string, client *http.Client) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/health"
	u.RawQuery = ""
	u.Fragment = ""

	reqCtx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false
	}
	if client == nil {
		client = &http.Client{Timeout: 800 * time.Millisecond}
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// ResolveTarget selects the mbx-web URL by priority:
// flag > env > app.json > running local mbx-web > built-in setup page.
func ResolveTarget(ctx context.Context, opts TargetOptions) (TargetResult, error) {
	localURL := LocalListenURL(opts.WebListen)
	res := TargetResult{
		ConfigPath: opts.ConfigPath,
		LocalURL:   localURL,
		Width:      defaultWidth,
		Height:     defaultHeight,
	}

	var saved Config
	if opts.ConfigPath != "" {
		cfg, found, err := LoadConfig(opts.ConfigPath)
		if err != nil {
			return res, err
		}
		if found {
			saved = cfg
			if cfg.Width >= minWindowWidth {
				res.Width = cfg.Width
			}
			if cfg.Height >= minWindowHeight {
				res.Height = cfg.Height
			}
		}
	}

	if opts.ForceSetup {
		res.URL = saved.URL
		res.Source = "setup"
		res.NeedsSetup = true
		return res, nil
	}

	if strings.TrimSpace(opts.FlagURL) != "" {
		clean, err := ValidateURL(opts.FlagURL)
		if err != nil {
			return res, fmt.Errorf("--url: %w", err)
		}
		res.URL = clean
		res.Source = "flag"
		return res, nil
	}

	if strings.TrimSpace(opts.EnvURL) != "" {
		clean, err := ValidateURL(opts.EnvURL)
		if err != nil {
			return res, fmt.Errorf("MBX_APP_URL: %w", err)
		}
		res.URL = clean
		res.Source = "env"
		return res, nil
	}

	if saved.URL != "" {
		res.URL = saved.URL
		res.Source = "config"
		return res, nil
	}

	checker := opts.HealthChecker
	if checker == nil {
		checker = func(c context.Context, u string) bool {
			return ProbeHealth(c, u, nil)
		}
	}
	if checker(ctx, localURL) {
		res.URL = localURL
		res.Source = "local"
		return res, nil
	}

	res.Source = "setup"
	res.NeedsSetup = true
	return res, nil
}
