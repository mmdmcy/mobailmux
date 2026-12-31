package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"mobailmux/web/harness"
)

// grokCatalog mirrors codexCatalog with its own lock so a slow CLI never blocks
// active turns or the other harnesses' model discovery.
type grokCatalog struct {
	mu      sync.Mutex
	info    harnessInfo
	expires time.Time
	ready   chan struct{}
}

func (c *grokCatalog) cached() harnessInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info
}

func (s *server) grokHomeDir() string {
	if strings.TrimSpace(s.grokHome) != "" {
		return strings.TrimSpace(s.grokHome)
	}
	if env := strings.TrimSpace(os.Getenv("GROK_HOME")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".grok")
}

func (s *server) grokInfo(ctx context.Context) harnessInfo {
	bin, ok := s.resolveBinary(s.grokBin)
	empty := harnessInfo{ID: "grok", Label: "grok", Available: ok, HasEffort: true, Models: []modelOption{}}
	if !ok {
		return empty
	}
	c := &s.grokCatalog
	c.mu.Lock()
	if time.Now().Before(c.expires) {
		info := c.info
		c.mu.Unlock()
		return info
	}
	if c.ready == nil {
		c.ready = make(chan struct{})
		grokHome := s.grokHomeDir()
		go func() {
			timeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			info, err := readGrokCatalog(timeout, bin, grokHome)
			c.mu.Lock()
			defer c.mu.Unlock()
			if err != nil {
				if len(c.info.Models) > 0 {
					info = c.info
					info.ModelWarning = "Grok model refresh failed. Showing the last known choices."
				} else {
					info = empty
					info.ModelWarning = "Could not load Grok models. New sessions will use the CLI defaults."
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

// grokInfoFast serves cached models immediately (stale-while-revalidate) for
// /api/meta so routine metadata fetches never block on spawning grok models.
func (s *server) grokInfoFast(ctx context.Context) harnessInfo {
	c := &s.grokCatalog
	c.mu.Lock()
	hasCached := len(c.info.Models) > 0 || c.info.ModelWarning != ""
	cached := c.info
	expired := !time.Now().Before(c.expires)
	c.mu.Unlock()
	if hasCached {
		if expired {
			go s.grokInfo(context.Background())
		}
		return cached
	}
	return s.grokInfo(ctx)
}

func parseGrokModelsOutput(raw string) ([]string, string) {
	return harness.ParseGrokModels(raw)
}

func readGrokCatalog(ctx context.Context, bin, grokHome string) (harnessInfo, error) {
	cat, err := harness.DiscoverGrok(ctx, bin, grokHome, filteredEnv())
	return catalogToHarnessInfo("grok", "grok", cat), err
}
