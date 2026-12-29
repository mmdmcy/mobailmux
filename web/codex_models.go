package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Immutable after publication. A separate lock keeps a slow CLI from blocking
// session history, active turns or the other harness's model discovery.
type codexCatalog struct {
	mu      sync.Mutex
	info    harnessInfo
	expires time.Time
	ready   chan struct{}
}

func (c *codexCatalog) cached() harnessInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info
}

func (s *server) codexInfo(ctx context.Context) harnessInfo {
	bin, ok := s.resolveBinary(s.codexBin)
	empty := harnessInfo{ID: "codex", Label: "codex", Available: ok, HasEffort: true, Models: []modelOption{}}
	if !ok {
		return empty
	}
	c := &s.catalog
	c.mu.Lock()
	if time.Now().Before(c.expires) {
		info := c.info
		c.mu.Unlock()
		return info
	}
	if c.ready == nil {
		c.ready = make(chan struct{})
		go func() {
			timeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			info, err := readCodexCatalog(timeout, bin)
			c.mu.Lock()
			defer c.mu.Unlock()
			if err != nil {
				if len(c.info.Models) > 0 {
					info = c.info
					info.ModelWarning = "Codex model refresh failed. Showing the last known choices."
				} else {
					info = empty
					info.ModelWarning = "Could not load Codex models. New sessions will use the CLI defaults."
				}
				c.expires = time.Now().Add(10 * time.Second)
			} else {
				c.expires = time.Now().Add(5 * time.Minute)
			}
			c.info = info
			close(c.ready)
			c.ready = nil
		}()
	}
	ready := c.ready
	c.mu.Unlock()
	select {
	case <-ready:
		return c.cached()
	case <-ctx.Done():
		return empty
	}
}

// codexInfoFast serves cached models immediately (stale-while-revalidate) for
// /api/meta so routine metadata fetches never block on spawning codex app-server.
func (s *server) codexInfoFast(ctx context.Context) harnessInfo {
	c := &s.catalog
	c.mu.Lock()
	hasCached := len(c.info.Models) > 0 || c.info.ModelWarning != ""
	cached := c.info
	expired := !time.Now().Before(c.expires)
	c.mu.Unlock()
	if hasCached {
		if expired {
			go s.codexInfo(context.Background())
		}
		return cached
	}
	return s.codexInfo(ctx)
}

// Use the signed-in CLI's stdio app server. Never forward raw config,
// diagnostics or unrelated RPC notifications to the web client.
func readCodexCatalog(ctx context.Context, bin string) (harnessInfo, error) {
	info := harnessInfo{ID: "codex", Label: "codex", Available: true, HasEffort: true}
	cmd := exec.CommandContext(ctx, bin, "app-server")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return info, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return info, err
	}
	// A CLI launcher may leave a child holding stdout after it exits.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		stdout.Close()
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err = cmd.Start(); err != nil {
		return info, err
	}
	defer func() {
		stdin.Close()
		stdout.Close()
		// Allow the server to shut down normally on EOF. CommandContext
		// terminates its group if the wrapper does not exit before the deadline.
		cmd.Wait()
	}()
	enc := json.NewEncoder(stdin)
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 65536), 8<<20)
	id := 0
	call := func(method string, params any, target any) error {
		id++
		if err := enc.Encode(map[string]any{"method": method, "id": id, "params": params}); err != nil {
			return err
		}
		for scan.Scan() {
			var reply struct {
				ID     int
				Result json.RawMessage
			}
			if json.Unmarshal(scan.Bytes(), &reply) != nil || reply.ID != id {
				continue
			}
			return json.Unmarshal(reply.Result, target)
		}
		return errors.New("Codex stopped before responding")
	}
	if err = call("initialize", map[string]any{"clientInfo": map[string]string{"name": "mbx_web", "version": "1"}}, &struct{}{}); err != nil {
		return info, err
	}
	if err = enc.Encode(map[string]string{"method": "initialized"}); err != nil {
		return info, err
	}
	params := map[string]any{"includeHidden": false, "limit": 100}
	seen := map[string]bool{}
	for page := 0; ; page++ {
		if page >= 32 {
			return info, errors.New("too many Codex model pages")
		}
		var list struct {
			Data []struct {
				Model, DisplayName, DefaultReasoningEffort string
				Hidden, IsDefault                          bool
				SupportedReasoningEfforts                  []struct{ ReasoningEffort string }
			}
			NextCursor string
		}
		if err = call("model/list", params, &list); err != nil {
			return info, err
		}
		for _, entry := range list.Data {
			if entry.Hidden || !safeModelRe.MatchString(entry.Model) || seen[entry.Model] {
				continue
			}
			seen[entry.Model] = true
			m := modelOption{ID: entry.Model, Label: entry.DisplayName}
			if m.Label == "" {
				m.Label = m.ID
			}
			for _, e := range entry.SupportedReasoningEfforts {
				v := e.ReasoningEffort
				if !safeIDRe.MatchString(v) || m.supports(v) {
					continue
				}
				m.Efforts = append(m.Efforts, modelOption{ID: v, Label: strings.ToUpper(v[:1]) + v[1:]})
			}
			if m.supports(entry.DefaultReasoningEffort) {
				m.DefaultEffort = entry.DefaultReasoningEffort
			}
			if entry.IsDefault || info.DefaultModel == "" {
				info.DefaultModel = m.ID
			}
			info.Models = append(info.Models, m)
		}
		if list.NextCursor == "" {
			break
		}
		params["cursor"] = list.NextCursor
	}
	if len(info.Models) == 0 {
		return info, errors.New("no visible Codex models")
	}
	var cfg struct {
		Config struct {
			Model  string
			Effort string `json:"model_reasoning_effort"`
		}
	}
	if call("config/read", struct{}{}, &cfg) != nil {
		info.ModelWarning = "Could not read Codex settings. Using the catalog defaults."
	} else if seen[cfg.Config.Model] {
		info.DefaultModel = cfg.Config.Model
	} else if cfg.Config.Model != "" {
		info.ModelWarning = "Configured Codex model is unavailable. Using the catalog default."
		cfg.Config.Effort = ""
	}
	for _, m := range info.Models {
		if m.ID == info.DefaultModel {
			info.Efforts = m.Efforts
			info.DefaultEffort = m.DefaultEffort
			if m.supports(cfg.Config.Effort) {
				info.DefaultEffort = cfg.Config.Effort
			}
		}
	}
	return info, nil
}

func (m modelOption) supports(effort string) bool {
	for _, e := range m.Efforts {
		if e.ID == effort {
			return true
		}
	}
	return false
}

func (s *server) validateSelection(ctx context.Context, harness, model, effort string) (string, string, error) {
	model, effort, err := validateModelAndEffort(harness, model, effort)
	if err != nil || (harness != "codex" && harness != "grok") {
		return model, effort, err
	}
	var info harnessInfo
	if harness == "codex" {
		info = s.codexInfo(ctx)
	} else {
		info = s.grokInfo(ctx)
	}
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	// On discovery failure preserve existing explicit CLI arguments, or omit
	// both flags so the CLI can resolve its own configured defaults.
	if len(info.Models) == 0 {
		return model, effort, nil
	}
	if model == "" {
		model = info.DefaultModel
	}
	for _, m := range info.Models {
		if m.ID != model {
			continue
		}
		if effort == "" {
			effort = m.DefaultEffort
			if model == info.DefaultModel {
				effort = info.DefaultEffort
			}
		}
		if effort != "" && !m.supports(effort) {
			return "", "", errors.New("unsupported " + harness + " reasoning effort for this model")
		}
		return model, effort, nil
	}
	return "", "", errors.New("unsupported " + harness + " model")
}
