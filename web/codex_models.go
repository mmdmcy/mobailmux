package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"mobailmux/web/harness"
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

func catalogToHarnessInfo(id, label string, cat harness.Catalog) harnessInfo {
	info := harnessInfo{
		ID:            id,
		Label:         label,
		Available:     true,
		HasEffort:     true,
		DefaultModel:  cat.DefaultModel,
		DefaultEffort: cat.DefaultEffort,
		ModelWarning:  cat.Warning,
	}
	for _, m := range cat.Models {
		opt := modelOption{ID: m.ID, Label: m.Label, DefaultEffort: m.DefaultEffort}
		for _, e := range m.Efforts {
			opt.Efforts = append(opt.Efforts, modelOption{ID: e.ID, Label: e.Label})
		}
		info.Models = append(info.Models, opt)
	}
	for _, e := range cat.Efforts {
		info.Efforts = append(info.Efforts, modelOption{ID: e.ID, Label: e.Label})
	}
	return info
}

// Use the signed-in CLI's stdio app server via the shared harness package.
func readCodexCatalog(ctx context.Context, bin string) (harnessInfo, error) {
	cat, err := harness.DiscoverCodex(ctx, bin, filteredEnv(), "mbx_web")
	info := catalogToHarnessInfo("codex", "codex", cat)
	return info, err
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
