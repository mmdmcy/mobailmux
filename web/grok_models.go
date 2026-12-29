package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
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

func defaultGrokEfforts() []modelOption {
	return []modelOption{
		{ID: "low", Label: "Low"},
		{ID: "medium", Label: "Medium"},
		{ID: "high", Label: "High"},
		{ID: "xhigh", Label: "Extra High"},
	}
}

func parseGrokModelsOutput(raw string) ([]string, string) {
	var (
		ids      []string
		defModel string
		seen     = map[string]bool{}
	)
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "default model:") {
			val := strings.TrimSpace(trimmed[len("default model:"):])
			if safeModelRe.MatchString(val) {
				defModel = val
			}
			continue
		}
		if !strings.HasPrefix(trimmed, "*") && !strings.HasPrefix(trimmed, "-") {
			continue
		}
		rest := strings.TrimSpace(trimmed[1:])
		if rest == "" {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		id := fields[0]
		if !safeModelRe.MatchString(id) || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
		if strings.HasPrefix(trimmed, "*") || strings.Contains(strings.ToLower(rest), "(default)") {
			if defModel == "" {
				defModel = id
			}
		}
	}
	return ids, defModel
}

type grokCacheModelInfo struct {
	ID                      string `json:"id"`
	Name                    string `json:"name"`
	Hidden                  bool   `json:"hidden"`
	ReasoningEffort         string `json:"reasoning_effort"`
	SupportsReasoningEffort bool   `json:"supports_reasoning_effort"`
	ReasoningEfforts        []struct {
		ID      string `json:"id"`
		Value   string `json:"value"`
		Label   string `json:"label"`
		Default bool   `json:"default"`
	} `json:"reasoning_efforts"`
}

func readGrokModelsCache(grokHome string) map[string]grokCacheModelInfo {
	if grokHome == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(grokHome, "models_cache.json"))
	if err != nil || len(raw) == 0 || len(raw) > 2<<20 {
		return nil
	}
	// Only decode the model catalog map; never read identity or auth fields.
	var doc struct {
		Models map[string]struct {
			Info grokCacheModelInfo `json:"info"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Models) == 0 {
		return nil
	}
	out := make(map[string]grokCacheModelInfo, len(doc.Models))
	for k, entry := range doc.Models {
		id := strings.TrimSpace(entry.Info.ID)
		if id == "" {
			id = strings.TrimSpace(k)
		}
		if id == "" || !safeModelRe.MatchString(id) {
			continue
		}
		info := entry.Info
		info.ID = id
		out[id] = info
	}
	return out
}

func buildGrokModelOption(id string, cached map[string]grokCacheModelInfo) modelOption {
	opt := modelOption{
		ID:            id,
		Label:         id,
		Efforts:       defaultGrokEfforts(),
		DefaultEffort: "high",
	}
	meta, ok := cached[id]
	if !ok {
		return opt
	}
	if name := strings.TrimSpace(meta.Name); name != "" {
		opt.Label = name
	}
	if len(meta.ReasoningEfforts) > 0 {
		efforts := make([]modelOption, 0, len(meta.ReasoningEfforts))
		seen := map[string]bool{}
		defEffort := ""
		// Present from lowest to highest effort in the UI.
		order := map[string]int{"none": 0, "minimal": 1, "low": 2, "medium": 3, "high": 4, "xhigh": 5, "max": 6}
		for _, e := range meta.ReasoningEfforts {
			eid := strings.TrimSpace(e.ID)
			if eid == "" {
				eid = strings.TrimSpace(e.Value)
			}
			if eid == "" || !safeIDRe.MatchString(eid) || seen[eid] {
				continue
			}
			seen[eid] = true
			label := strings.TrimSpace(e.Label)
			if label == "" {
				label = strings.ToUpper(eid[:1]) + eid[1:]
			}
			efforts = append(efforts, modelOption{ID: eid, Label: label})
			if e.Default {
				defEffort = eid
			}
		}
		sort.SliceStable(efforts, func(i, j int) bool {
			oi, oki := order[strings.ToLower(efforts[i].ID)]
			oj, okj := order[strings.ToLower(efforts[j].ID)]
			if oki && okj && oi != oj {
				return oi < oj
			}
			return false
		})
		if len(efforts) > 0 {
			opt.Efforts = efforts
			if defEffort != "" {
				opt.DefaultEffort = defEffort
			} else if meta.ReasoningEffort != "" && seen[meta.ReasoningEffort] {
				opt.DefaultEffort = meta.ReasoningEffort
			} else {
				opt.DefaultEffort = efforts[len(efforts)-1].ID
			}
		}
	} else if !meta.SupportsReasoningEffort {
		opt.Efforts = nil
		opt.DefaultEffort = ""
	}
	return opt
}

func readGrokCatalog(ctx context.Context, bin, grokHome string) (harnessInfo, error) {
	info := harnessInfo{ID: "grok", Label: "grok", Available: true, HasEffort: true}
	cmd := exec.CommandContext(ctx, bin, "models")
	env := filteredEnv()
	env = append(env, "GROK_DISABLE_AUTOUPDATER=1")
	if grokHome != "" {
		env = append(env, "GROK_HOME="+grokHome)
	}
	cmd.Env = env
	out, cmdErr := cmd.Output()
	ids, defModel := parseGrokModelsOutput(string(out))
	cached := readGrokModelsCache(grokHome)

	if len(ids) == 0 && len(cached) > 0 {
		for id, meta := range cached {
			if meta.Hidden {
				continue
			}
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool {
			fi := strings.Contains(strings.ToLower(ids[i]), "fast")
			fj := strings.Contains(strings.ToLower(ids[j]), "fast")
			if fi != fj {
				return !fi
			}
			return ids[i] > ids[j]
		})
	}
	if len(ids) == 0 {
		if cmdErr != nil {
			return info, cmdErr
		}
		return info, errors.New("no visible Grok models")
	}

	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		info.Models = append(info.Models, buildGrokModelOption(id, cached))
	}

	// Prefer a non-fast default so users do not unknowingly burn 2x fast quota.
	if defModel != "" && seen[defModel] && !strings.Contains(strings.ToLower(defModel), "fast") {
		info.DefaultModel = defModel
	} else {
		for _, m := range info.Models {
			if !strings.Contains(strings.ToLower(m.ID), "fast") {
				info.DefaultModel = m.ID
				break
			}
		}
		if info.DefaultModel == "" && defModel != "" && seen[defModel] {
			info.DefaultModel = defModel
		}
		if info.DefaultModel == "" {
			info.DefaultModel = info.Models[0].ID
		}
	}
	for _, m := range info.Models {
		if m.ID == info.DefaultModel {
			info.Efforts = m.Efforts
			info.DefaultEffort = m.DefaultEffort
			break
		}
	}
	return info, nil
}
