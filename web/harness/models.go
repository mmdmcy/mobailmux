package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

var (
	safeModelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/+() -]{0,79}$`)
	safeIDRe    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// Effort is one reasoning effort choice supported by a model.
type Effort struct {
	ID    string
	Label string
}

// Model is one discovered model entry from a local CLI harness.
type Model struct {
	ID            string
	Label         string
	Efforts       []Effort
	DefaultEffort string
}

// SupportsEffort reports whether m accepts effort.
func (m Model) SupportsEffort(effort string) bool {
	for _, e := range m.Efforts {
		if e.ID == effort {
			return true
		}
	}
	return false
}

// Catalog is the full model catalog discovered from a harness CLI.
type Catalog struct {
	Models        []Model
	DefaultModel  string
	Efforts       []Effort
	DefaultEffort string
	Warning       string
}

// IsSafeModelID reports whether id is safe to pass as a CLI --model flag.
func IsSafeModelID(id string) bool {
	id = strings.TrimSpace(id)
	return id != "" && !strings.HasPrefix(id, "-") && safeModelRe.MatchString(id)
}

// IsSafeEffortID reports whether effort is safe to pass as a CLI effort flag.
func IsSafeEffortID(effort string) bool {
	effort = strings.TrimSpace(effort)
	return effort != "" && safeIDRe.MatchString(effort)
}

// SplitModelEffort splits an optional "model@effort" identifier.
func SplitModelEffort(raw string) (model, effort string) {
	if m, e, ok := strings.Cut(raw, "@"); ok {
		return strings.TrimSpace(m), strings.TrimSpace(e)
	}
	return strings.TrimSpace(raw), ""
}

// ParseAgyModels parses `agy models` stdout (stripping CR spinner prefixes).
func ParseAgyModels(raw string) []Model {
	var models []Model
	seen := make(map[string]bool)
	for _, line := range strings.Split(raw, "\n") {
		if idx := strings.LastIndexByte(line, '\r'); idx >= 0 {
			line = line[idx+1:]
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Fetching") || strings.Contains(line, "Fetching available models") {
			continue
		}
		var id, label string
		if tabIdx := strings.IndexByte(line, '\t'); tabIdx > 0 {
			id = strings.TrimSpace(line[:tabIdx])
			label = strings.TrimSpace(line[tabIdx+1:])
		} else if spIdx := strings.IndexByte(line, ' '); spIdx > 0 {
			id = strings.TrimSpace(line[:spIdx])
			label = strings.TrimSpace(line[spIdx+1:])
		} else {
			id = line
		}
		if !IsSafeModelID(id) || seen[id] {
			continue
		}
		if label == "" {
			label = id
		}
		seen[id] = true
		models = append(models, Model{ID: id, Label: label})
	}
	return models
}

// DiscoverAgy invokes `bin models` and returns parsed Antigravity models.
func DiscoverAgy(ctx context.Context, bin string, env []string) ([]Model, error) {
	cmd := exec.CommandContext(ctx, bin, "models")
	if len(env) > 0 {
		cmd.Env = env
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return ParseAgyModels(string(out)), nil
}

// ResolveAgyDefaultModel reads the configured "model" field from
// agyBaseDir/settings.json and matches it against discovered models (by ID or
// label, case-insensitively). When matched it returns the canonical (id, label);
// when configured but not in models (e.g. cold discovery) it returns ("", raw)
// so callers can display the configured default without passing an unverified
// --model flag.
func ResolveAgyDefaultModel(agyBaseDir string, models []Model) (id, label string) {
	if strings.TrimSpace(agyBaseDir) == "" {
		return "", ""
	}
	raw, err := os.ReadFile(filepath.Join(agyBaseDir, "settings.json"))
	if err != nil || len(raw) == 0 || len(raw) > 256<<10 {
		return "", ""
	}
	var cfg struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", ""
	}
	configured := strings.TrimSpace(cfg.Model)
	if configured == "" {
		return "", ""
	}
	lower := strings.ToLower(configured)
	for _, m := range models {
		if strings.ToLower(strings.TrimSpace(m.ID)) == lower ||
			strings.ToLower(strings.TrimSpace(m.Label)) == lower {
			lbl := strings.TrimSpace(m.Label)
			if lbl == "" {
				lbl = m.ID
			}
			return m.ID, lbl
		}
	}
	return "", configured
}

// DiscoverCodex queries `bin app-server` over stdio JSON-RPC for visible models
// and configured defaults.
func DiscoverCodex(ctx context.Context, bin string, env []string, clientName string) (Catalog, error) {
	var cat Catalog
	if clientName == "" {
		clientName = "aiview"
	}
	cmd := exec.CommandContext(ctx, bin, "app-server")
	if len(env) > 0 {
		cmd.Env = env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return cat, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return cat, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		_ = stdout.Close()
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err = cmd.Start(); err != nil {
		return cat, err
	}
	defer func() {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = cmd.Wait()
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
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
			}
			if json.Unmarshal(scan.Bytes(), &reply) != nil || reply.ID != id {
				continue
			}
			return json.Unmarshal(reply.Result, target)
		}
		return errors.New("Codex stopped before responding")
	}

	if err = call("initialize", map[string]any{"clientInfo": map[string]string{"name": clientName, "version": "1"}}, &struct{}{}); err != nil {
		return cat, err
	}
	if err = enc.Encode(map[string]string{"method": "initialized"}); err != nil {
		return cat, err
	}

	params := map[string]any{"includeHidden": false, "limit": 100}
	seen := map[string]bool{}
	for page := 0; ; page++ {
		if page >= 32 {
			return cat, errors.New("too many Codex model pages")
		}
		var list struct {
			Data []struct {
				ID                        string `json:"id"`
				Model                     string `json:"model"`
				DisplayName               string `json:"displayName"`
				DefaultReasoningEffort    string `json:"defaultReasoningEffort"`
				Hidden                    bool   `json:"hidden"`
				IsDefault                 bool   `json:"isDefault"`
				SupportedReasoningEfforts []struct {
					ReasoningEffort string `json:"reasoningEffort"`
				} `json:"supportedReasoningEfforts"`
			} `json:"data"`
			NextCursor string `json:"nextCursor"`
		}
		if err = call("model/list", params, &list); err != nil {
			return cat, err
		}
		for _, entry := range list.Data {
			mid := strings.TrimSpace(entry.Model)
			if mid == "" {
				mid = strings.TrimSpace(entry.ID)
			}
			if entry.Hidden || !IsSafeModelID(mid) || seen[mid] {
				continue
			}
			seen[mid] = true
			m := Model{ID: mid, Label: strings.TrimSpace(entry.DisplayName)}
			if m.Label == "" {
				m.Label = m.ID
			}
			for _, e := range entry.SupportedReasoningEfforts {
				v := strings.TrimSpace(e.ReasoningEffort)
				if !IsSafeEffortID(v) || m.SupportsEffort(v) {
					continue
				}
				m.Efforts = append(m.Efforts, Effort{ID: v, Label: strings.ToUpper(v[:1]) + v[1:]})
			}
			if m.SupportsEffort(entry.DefaultReasoningEffort) {
				m.DefaultEffort = entry.DefaultReasoningEffort
			}
			if entry.IsDefault || cat.DefaultModel == "" {
				cat.DefaultModel = m.ID
			}
			cat.Models = append(cat.Models, m)
		}
		if list.NextCursor == "" {
			break
		}
		params["cursor"] = list.NextCursor
	}
	if len(cat.Models) == 0 {
		return cat, errors.New("no visible Codex models")
	}

	var cfg struct {
		Config struct {
			Model  string `json:"model"`
			Effort string `json:"model_reasoning_effort"`
		} `json:"config"`
	}
	if call("config/read", struct{}{}, &cfg) != nil {
		cat.Warning = "Could not read Codex settings. Using the catalog defaults."
	} else if seen[cfg.Config.Model] {
		cat.DefaultModel = cfg.Config.Model
	} else if cfg.Config.Model != "" {
		cat.Warning = "Configured Codex model is unavailable. Using the catalog default."
		cfg.Config.Effort = ""
	}
	for _, m := range cat.Models {
		if m.ID == cat.DefaultModel {
			cat.Efforts = m.Efforts
			cat.DefaultEffort = m.DefaultEffort
			if m.SupportsEffort(cfg.Config.Effort) {
				cat.DefaultEffort = cfg.Config.Effort
			}
		}
	}
	return cat, nil
}

// DefaultGrokEfforts returns standard Grok Build reasoning effort options.
func DefaultGrokEfforts() []Effort {
	return []Effort{
		{ID: "low", Label: "Low"},
		{ID: "medium", Label: "Medium"},
		{ID: "high", Label: "High"},
		{ID: "xhigh", Label: "Extra High"},
	}
}

// FormatGrokLabel turns a slug like "grok-4.7" into "Grok 4.7".
func FormatGrokLabel(id string) string {
	parts := strings.Split(id, "-")
	for i, p := range parts {
		if len(p) > 0 && p[0] >= 'a' && p[0] <= 'z' {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

// ParseGrokModels parses `grok models` stdout into model IDs and default ID.
func ParseGrokModels(raw string) ([]string, string) {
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
			if IsSafeModelID(val) {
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
		if !IsSafeModelID(id) || seen[id] {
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
		if !IsSafeModelID(id) {
			continue
		}
		info := entry.Info
		info.ID = id
		out[id] = info
	}
	return out
}

func buildGrokModel(id string, cached map[string]grokCacheModelInfo) Model {
	opt := Model{
		ID:            id,
		Label:         id,
		Efforts:       DefaultGrokEfforts(),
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
		efforts := make([]Effort, 0, len(meta.ReasoningEfforts))
		seen := map[string]bool{}
		defEffort := ""
		order := map[string]int{"none": 0, "minimal": 1, "low": 2, "medium": 3, "high": 4, "xhigh": 5, "max": 6}
		for _, e := range meta.ReasoningEfforts {
			eid := strings.TrimSpace(e.ID)
			if eid == "" {
				eid = strings.TrimSpace(e.Value)
			}
			if !IsSafeEffortID(eid) || seen[eid] {
				continue
			}
			seen[eid] = true
			label := strings.TrimSpace(e.Label)
			if label == "" {
				label = strings.ToUpper(eid[:1]) + eid[1:]
			}
			efforts = append(efforts, Effort{ID: eid, Label: label})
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

// DiscoverGrok runs `bin models` (with GROK_DISABLE_AUTOUPDATER=1) and enriches
// with optional grokHome/models_cache.json metadata.
func DiscoverGrok(ctx context.Context, bin, grokHome string, env []string) (Catalog, error) {
	var cat Catalog
	cmd := exec.CommandContext(ctx, bin, "models")
	runEnv := env
	if len(runEnv) == 0 {
		runEnv = os.Environ()
	}
	runEnv = append(append([]string(nil), runEnv...), "GROK_DISABLE_AUTOUPDATER=1")
	if grokHome != "" {
		runEnv = append(runEnv, "GROK_HOME="+grokHome)
	}
	cmd.Env = runEnv
	out, cmdErr := cmd.Output()
	ids, defModel := ParseGrokModels(string(out))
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
			return cat, cmdErr
		}
		return cat, errors.New("no visible Grok models")
	}

	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		cat.Models = append(cat.Models, buildGrokModel(id, cached))
	}

	if defModel != "" && seen[defModel] && !strings.Contains(strings.ToLower(defModel), "fast") {
		cat.DefaultModel = defModel
	} else {
		for _, m := range cat.Models {
			if !strings.Contains(strings.ToLower(m.ID), "fast") {
				cat.DefaultModel = m.ID
				break
			}
		}
		if cat.DefaultModel == "" && defModel != "" && seen[defModel] {
			cat.DefaultModel = defModel
		}
		if cat.DefaultModel == "" {
			cat.DefaultModel = cat.Models[0].ID
		}
	}
	for _, m := range cat.Models {
		if m.ID == cat.DefaultModel {
			cat.Efforts = m.Efforts
			cat.DefaultEffort = m.DefaultEffort
			break
		}
	}
	return cat, nil
}
