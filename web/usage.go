package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	usageCacheTTL        = 2 * time.Minute
	usageRefreshCooldown = 15 * time.Second
	usageErrorBackoff    = 60 * time.Second
	usageGrokTUIOnlyTTL  = 30 * time.Minute
)

// UsageBucket represents one quota window (e.g., 5-hour or 7-day limit).
type UsageBucket struct {
	ID               string  `json:"id"`
	Label            string  `json:"label"`
	Window           string  `json:"window,omitempty"`
	UsedPercent      float64 `json:"used_percent"`
	RemainingPercent float64 `json:"remaining_percent"`
	ResetsAt         string  `json:"resets_at,omitempty"`
	Detail           string  `json:"detail,omitempty"`
}

// UsageGroup groups quota buckets that share a model pool.
type UsageGroup struct {
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Buckets     []UsageBucket `json:"buckets"`
}

// HarnessUsageReport describes live account quota for one CLI harness.
type HarnessUsageReport struct {
	ID        string       `json:"id"`
	Label     string       `json:"label"`
	Available bool         `json:"available"`
	State     string       `json:"state"` // "ok", "tui_only", "unavailable", "error"
	Stale     bool         `json:"stale,omitempty"`
	Plan      string       `json:"plan,omitempty"`
	Detail    string       `json:"detail,omitempty"`
	Groups    []UsageGroup `json:"groups,omitempty"`
}

// SessionUsageSummary summarizes token usage for the currently open chat session.
type SessionUsageSummary struct {
	ID              string `json:"id"`
	Title           string `json:"title,omitempty"`
	Harness         string `json:"harness"`
	Model           string `json:"model,omitempty"`
	Active          bool   `json:"active"`
	Turns           int    `json:"turns"`
	ContextTokens   int64  `json:"context_tokens,omitempty"`
	InputTokens     int64  `json:"input_tokens,omitempty"`
	OutputTokens    int64  `json:"output_tokens,omitempty"`
	CacheReadTokens int64  `json:"cache_read_tokens,omitempty"`
	ThinkingTokens  int64  `json:"thinking_tokens,omitempty"`
	TotalTokens     int64  `json:"total_tokens,omitempty"`
}

// UsageReport is the response payload for GET /api/usage.
type UsageReport struct {
	FetchedAt   string               `json:"fetched_at"`
	Cached      bool                 `json:"cached"`
	CooldownSec int                  `json:"cooldown_sec,omitempty"`
	Session     *SessionUsageSummary `json:"session,omitempty"`
	Harnesses   []HarnessUsageReport `json:"harnesses"`
}

type usageCache struct {
	mu               sync.Mutex
	harnesses        []HarnessUsageReport
	fetchedAt        time.Time
	grokTUIOnlyUntil time.Time
	errorUntil       map[string]time.Time
	inFlight         chan struct{}
	ttlOverride      time.Duration // optional test override
	cooldownOverride time.Duration // optional test override
}

func (c *usageCache) ttl() time.Duration {
	if c.ttlOverride > 0 {
		return c.ttlOverride
	}
	return usageCacheTTL
}

func (c *usageCache) cooldown() time.Duration {
	if c.cooldownOverride > 0 {
		return c.cooldownOverride
	}
	return usageRefreshCooldown
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func clampPercent(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return round1(v)
}

func formatWindowDuration(mins int) string {
	if mins <= 0 {
		return "Limit"
	}
	if mins%(24*60) == 0 {
		days := mins / (24 * 60)
		if days == 1 {
			return "24-hour limit"
		}
		return fmt.Sprintf("%d-day limit", days)
	}
	if mins%60 == 0 {
		hrs := mins / 60
		if hrs == 1 {
			return "1-hour limit"
		}
		return fmt.Sprintf("%d-hour limit", hrs)
	}
	return fmt.Sprintf("%d-minute limit", mins)
}

func parseAgyUsageJSON(raw []byte) (HarnessUsageReport, error) {
	rep := HarnessUsageReport{
		ID:        "agy",
		Label:     "Antigravity (agy)",
		Available: true,
		State:     "ok",
	}
	// agy may prefix output with spinner/CR lines before the JSON object.
	trimmed := bytes.TrimSpace(raw)
	if idx := bytes.IndexByte(trimmed, '{'); idx > 0 {
		trimmed = trimmed[idx:]
	}
	var env struct {
		Status  string          `json:"status"`
		Error   json.RawMessage `json:"error"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Description string `json:"description"`
				Groups      []struct {
					Name        string `json:"name"`
					Description string `json:"description"`
					Buckets     []struct {
						ID                string  `json:"id"`
						Name              string  `json:"name"`
						Description       string  `json:"description"`
						Window            string  `json:"window"`
						RemainingFraction float64 `json:"remaining_fraction"`
						ResetTime         string  `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return rep, fmt.Errorf("parse agy usage: %w", err)
	}
	if env.Status != "" && !strings.EqualFold(env.Status, "SUCCESS") {
		rep.State = "error"
		rep.Detail = strings.TrimSpace(string(env.Error))
		if rep.Detail == "" {
			rep.Detail = "agy usage returned status " + env.Status
		}
		return rep, nil
	}
	for _, g := range env.Command.Data.Groups {
		grp := UsageGroup{
			Name:        strings.TrimSpace(g.Name),
			Description: strings.TrimSpace(g.Description),
		}
		for _, b := range g.Buckets {
			rem := clampPercent(b.RemainingFraction * 100)
			used := clampPercent(100 - rem)
			lbl := strings.TrimSpace(b.Name)
			switch strings.ToLower(strings.TrimSpace(b.Window)) {
			case "5h":
				lbl = "5-hour limit"
			case "weekly":
				lbl = "Weekly limit"
			default:
				lbl = strings.TrimSuffix(lbl, " Remaining")
			}
			grp.Buckets = append(grp.Buckets, UsageBucket{
				ID:               strings.TrimSpace(b.ID),
				Label:            lbl,
				Window:           strings.TrimSpace(b.Window),
				UsedPercent:      used,
				RemainingPercent: rem,
				ResetsAt:         strings.TrimSpace(b.ResetTime),
				Detail:           strings.TrimSpace(b.Description),
			})
		}
		if len(grp.Buckets) > 0 {
			rep.Groups = append(rep.Groups, grp)
		}
	}
	if len(rep.Groups) == 0 {
		rep.State = "unavailable"
		rep.Detail = "No quota buckets reported by agy."
	}
	return rep, nil
}

type codexRateWindow struct {
	UsedPercent        float64 `json:"usedPercent"`
	WindowDurationMins int     `json:"windowDurationMins"`
	ResetsAt           int64   `json:"resetsAt"`
}

type codexRateLimitEntry struct {
	LimitID   string           `json:"limitId"`
	LimitName string           `json:"limitName"`
	PlanType  string           `json:"planType"`
	Primary   *codexRateWindow `json:"primary"`
	Secondary *codexRateWindow `json:"secondary"`
}

func codexWindowBucket(prefix string, w *codexRateWindow) *UsageBucket {
	if w == nil {
		return nil
	}
	used := clampPercent(w.UsedPercent)
	rem := clampPercent(100 - used)
	var resets string
	if w.ResetsAt > 0 {
		resets = time.Unix(w.ResetsAt, 0).UTC().Format(time.RFC3339)
	}
	return &UsageBucket{
		ID:               prefix,
		Label:            formatWindowDuration(w.WindowDurationMins),
		UsedPercent:      used,
		RemainingPercent: rem,
		ResetsAt:         resets,
	}
}

func parseCodexRateLimitsResult(raw json.RawMessage) (HarnessUsageReport, error) {
	rep := HarnessUsageReport{
		ID:        "codex",
		Label:     "Codex",
		Available: true,
		State:     "ok",
	}
	// Only decode rate-limit fields; never read accountId, email, or tokens.
	var res struct {
		RateLimits          *codexRateLimitEntry            `json:"rateLimits"`
		RateLimitsByLimitID map[string]*codexRateLimitEntry `json:"rateLimitsByLimitId"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return rep, fmt.Errorf("parse codex rateLimits: %w", err)
	}

	seen := make(map[string]bool)
	addEntry := func(e *codexRateLimitEntry) {
		if e == nil {
			return
		}
		key := strings.TrimSpace(e.LimitID)
		if key == "" {
			key = "codex"
		}
		if seen[key] {
			return
		}
		seen[key] = true
		if rep.Plan == "" && strings.TrimSpace(e.PlanType) != "" {
			rep.Plan = strings.TrimSpace(e.PlanType)
		}
		name := strings.TrimSpace(e.LimitName)
		if name == "" {
			if strings.EqualFold(key, "codex") {
				name = "Codex"
			} else {
				name = key
			}
		}
		grp := UsageGroup{Name: name}
		if b := codexWindowBucket(key+"-primary", e.Primary); b != nil {
			grp.Buckets = append(grp.Buckets, *b)
		}
		if b := codexWindowBucket(key+"-secondary", e.Secondary); b != nil {
			grp.Buckets = append(grp.Buckets, *b)
		}
		if len(grp.Buckets) > 0 {
			rep.Groups = append(rep.Groups, grp)
		}
	}

	addEntry(res.RateLimits)
	for _, e := range res.RateLimitsByLimitID {
		addEntry(e)
	}
	if len(rep.Groups) == 0 {
		rep.State = "unavailable"
		rep.Detail = "No Codex rate-limit windows reported."
	}
	return rep, nil
}

func (s *server) fetchAgyUsage(ctx context.Context) HarnessUsageReport {
	bin, ok := s.resolveBinary(s.agyBin)
	if !ok {
		return HarnessUsageReport{ID: "agy", Label: "Antigravity (agy)", Available: false, State: "unavailable", Detail: "agy CLI is not installed."}
	}
	qctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	out, err := filteredCommand(qctx, bin, "usage", "--json").Output()
	if err != nil {
		return HarnessUsageReport{ID: "agy", Label: "Antigravity (agy)", Available: true, State: "error", Detail: "Could not read agy quota right now."}
	}
	rep, err := parseAgyUsageJSON(out)
	if err != nil {
		return HarnessUsageReport{ID: "agy", Label: "Antigravity (agy)", Available: true, State: "error", Detail: "Could not parse agy quota output."}
	}
	return rep
}

func (s *server) fetchCodexUsage(ctx context.Context) HarnessUsageReport {
	bin, ok := s.resolveBinary(s.codexBin)
	if !ok {
		return HarnessUsageReport{ID: "codex", Label: "Codex", Available: false, State: "unavailable", Detail: "codex CLI is not installed."}
	}
	qctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	cmd := exec.CommandContext(qctx, bin, "app-server")
	cmd.Env = filteredEnv()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return HarnessUsageReport{ID: "codex", Label: "Codex", Available: true, State: "error", Detail: "Could not start codex app-server."}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return HarnessUsageReport{ID: "codex", Label: "Codex", Available: true, State: "error", Detail: "Could not connect to codex app-server."}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		_ = stdout.Close()
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err := cmd.Start(); err != nil {
		return HarnessUsageReport{ID: "codex", Label: "Codex", Available: true, State: "error", Detail: "Could not launch codex app-server."}
	}
	defer func() {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		_ = cmd.Wait()
	}()

	enc := json.NewEncoder(stdin)
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 64*1024), 4*1024*1024)

	rpc := func(id int, method string, params any) (json.RawMessage, error) {
		if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
			return nil, err
		}
		for scan.Scan() {
			var reply struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(scan.Bytes(), &reply) != nil || reply.ID != id {
				continue
			}
			if reply.Error != nil {
				return nil, errors.New(strings.TrimSpace(reply.Error.Message))
			}
			return reply.Result, nil
		}
		return nil, errors.New("codex app-server closed before responding")
	}

	if _, err := rpc(1, "initialize", map[string]any{"clientInfo": map[string]string{"name": "mbx_web", "version": "1"}}); err != nil {
		return HarnessUsageReport{ID: "codex", Label: "Codex", Available: true, State: "error", Detail: "Codex app-server failed to initialize."}
	}
	_ = enc.Encode(map[string]string{"method": "initialized"})

	raw, err := rpc(2, "account/rateLimits/read", map[string]any{})
	if err != nil {
		msg := strings.TrimSpace(err.Error())
		if msg == "" {
			msg = "Could not read Codex rate limits."
		}
		return HarnessUsageReport{ID: "codex", Label: "Codex", Available: true, State: "error", Detail: msg}
	}
	rep, err := parseCodexRateLimitsResult(raw)
	if err != nil {
		return HarnessUsageReport{ID: "codex", Label: "Codex", Available: true, State: "error", Detail: "Could not parse Codex rate limits."}
	}
	return rep
}

func (s *server) fetchGrokUsage(ctx context.Context) HarnessUsageReport {
	bin, ok := s.resolveBinary(s.grokBin)
	if !ok {
		return HarnessUsageReport{ID: "grok", Label: "Grok Build", Available: false, State: "unavailable", Detail: "grok CLI is not installed."}
	}
	qctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	out, err := filteredCommand(qctx, bin, "usage", "--json").CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil || !strings.HasPrefix(text, "{") {
		if strings.Contains(strings.ToLower(text), "run /usage inside grok") ||
			strings.Contains(strings.ToLower(text), "can't show your plan's usage") {
			return HarnessUsageReport{
				ID:        "grok",
				Label:     "Grok Build",
				Available: true,
				State:     "tui_only",
				Detail:    "Plan limits are only available inside the interactive Grok TUI (/usage). Open a Grok chat to see its session tokens above.",
			}
		}
		return HarnessUsageReport{
			ID:        "grok",
			Label:     "Grok Build",
			Available: true,
			State:     "unavailable",
			Detail:    "Grok plan usage is unavailable outside the Grok TUI.",
		}
	}
	// If a future Grok CLI returns structured JSON with buckets/windows, surface it gracefully.
	var probe map[string]any
	if json.Unmarshal([]byte(text), &probe) == nil && len(probe) > 0 {
		return HarnessUsageReport{
			ID:        "grok",
			Label:     "Grok Build",
			Available: true,
			State:     "tui_only",
			Detail:    "Plan limits are only available inside the interactive Grok TUI (/usage).",
		}
	}
	return HarnessUsageReport{
		ID:        "grok",
		Label:     "Grok Build",
		Available: true,
		State:     "unavailable",
		Detail:    "Grok plan usage is unavailable outside the Grok TUI.",
	}
}

func (s *server) fetchGrokSessionUsage(ctx context.Context, externalID string) (*Usage, int) {
	externalID = strings.TrimSpace(externalID)
	if externalID == "" || strings.HasPrefix(externalID, "-") || !safeIDRe.MatchString(externalID) {
		return nil, 0
	}
	bin, ok := s.resolveBinary(s.grokBin)
	if !ok {
		return nil, 0
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := filteredCommand(qctx, bin, "usage", externalID).Output()
	if err != nil {
		return nil, 0
	}
	var payload struct {
		Session struct {
			InputTokens      int64 `json:"inputTokens"`
			OutputTokens     int64 `json:"outputTokens"`
			CachedReadTokens int64 `json:"cachedReadTokens"`
			ReasoningTokens  int64 `json:"reasoningTokens"`
			TotalTokens      int64 `json:"totalTokens"`
			TurnCount        int   `json:"turnCount"`
		} `json:"session"`
	}
	if json.Unmarshal(out, &payload) != nil {
		return nil, 0
	}
	if payload.Session.TotalTokens == 0 && payload.Session.InputTokens == 0 && payload.Session.OutputTokens == 0 {
		return nil, 0
	}
	return &Usage{
		InputTokens:     payload.Session.InputTokens,
		OutputTokens:    payload.Session.OutputTokens,
		CacheReadTokens: payload.Session.CachedReadTokens,
		ThinkingTokens:  payload.Session.ReasoningTokens,
		TotalTokens:     payload.Session.TotalTokens,
	}, payload.Session.TurnCount
}

func (s *server) sessionUsageSummary(ctx context.Context, sessionID string) *SessionUsageSummary {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	sess, ok := s.sessions.get(sessionID)
	var msgs []Message
	if ok {
		msgs, _ = s.sessions.readHistory(sess.ID)
		if len(msgs) == 0 && sess.Harness == "agy" && sess.ExternalID != "" {
			msgs, _ = readAgyTranscriptFromBase(s.agyBaseDir(), sess.ExternalID)
		}
	} else if strings.HasPrefix(sessionID, agySessionPrefix) {
		extID := strings.TrimPrefix(sessionID, agySessionPrefix)
		if existing, found := s.sessions.findByExternalID("agy", extID); found {
			sess = existing
			msgs, _ = s.sessions.readHistory(sess.ID)
			if len(msgs) == 0 {
				msgs, _ = readAgyTranscriptFromBase(s.agyBaseDir(), extID)
			}
		} else {
			meta, found := lookupAgySummaryByID(ctx, s.agyBaseDir(), extID, s.agyServiceTitles(ctx))
			if !found {
				meta = Session{
					ID:         sessionID,
					Harness:    "agy",
					ExternalID: extID,
					Source:     "agy-db",
				}
			}
			var err error
			msgs, err = readAgyTranscriptFromBase(s.agyBaseDir(), extID)
			if err != nil && !found {
				return nil
			}
			if meta.Model == "" {
				meta.Model = readAgyTranscriptLatestModelFromBase(s.agyBaseDir(), extID)
			}
			sess = &meta
		}
	} else {
		return nil
	}

	s.populateModelLabel(sess)
	activeSnap := s.runs.snapshot(sess.ID)
	sum := &SessionUsageSummary{
		ID:      sess.ID,
		Title:   sess.Title,
		Harness: sess.Harness,
		Model:   sess.ModelLabel,
		Active:  activeSnap != nil,
	}
	if sum.Model == "" {
		sum.Model = sess.Model
	}

	for _, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		sum.Turns++
		if m.Usage == nil {
			continue
		}
		sum.InputTokens += m.Usage.InputTokens
		sum.OutputTokens += m.Usage.OutputTokens
		sum.CacheReadTokens += m.Usage.CacheReadTokens
		sum.ThinkingTokens += m.Usage.ThinkingTokens
		if m.Usage.TotalTokens > 0 {
			sum.TotalTokens += m.Usage.TotalTokens
		} else {
			sum.TotalTokens += m.Usage.InputTokens + m.Usage.OutputTokens
		}
		if ctxTok := usageContextTokens(m.Usage, sess.Harness); ctxTok > 0 {
			sum.ContextTokens = ctxTok
		}
	}
	if activeSnap != nil && activeSnap.Usage != nil {
		u := activeSnap.Usage
		sum.InputTokens += u.InputTokens
		sum.OutputTokens += u.OutputTokens
		sum.CacheReadTokens += u.CacheReadTokens
		sum.ThinkingTokens += u.ThinkingTokens
		if u.TotalTokens > 0 {
			sum.TotalTokens += u.TotalTokens
		} else {
			sum.TotalTokens += u.InputTokens + u.OutputTokens
		}
		if ctxTok := usageContextTokens(u, sess.Harness); ctxTok > 0 {
			sum.ContextTokens = ctxTok
		}
	}
	// Enrich Grok sessions with persisted CLI usage when local history lacks totals.
	if sess.Harness == "grok" && sess.ExternalID != "" {
		if gu, turns := s.fetchGrokSessionUsage(ctx, sess.ExternalID); gu != nil {
			if gu.TotalTokens > sum.TotalTokens {
				sum.InputTokens = gu.InputTokens
				sum.OutputTokens = gu.OutputTokens
				sum.CacheReadTokens = gu.CacheReadTokens
				sum.ThinkingTokens = gu.ThinkingTokens
				sum.TotalTokens = gu.TotalTokens
			}
			if turns > sum.Turns {
				sum.Turns = turns
			}
		}
	}
	return sum
}

func usageContextTokens(u *Usage, harness string) int64 {
	if u == nil {
		return 0
	}
	if u.ContextTokens > 0 {
		return u.ContextTokens
	}
	if harness == "codex" {
		return 0
	}
	return u.InputTokens
}

func cloneHarnessUsage(in []HarnessUsageReport) []HarnessUsageReport {
	out := make([]HarnessUsageReport, len(in))
	copy(out, in)
	return out
}

func (s *server) fetchAllHarnessUsage(ctx context.Context, forceRefresh bool) ([]HarnessUsageReport, time.Time, bool, int) {
	c := &s.usageCache
	for {
		c.mu.Lock()
		now := time.Now().UTC()
		hasCache := len(c.harnesses) > 0
		age := now.Sub(c.fetchedAt)
		ttl := c.ttl()
		cooldown := c.cooldown()

		// Serve cached results inside TTL, or during server-enforced Refresh cooldown
		// so repeated clicks or multiple tabs can never spam upstream quota endpoints.
		if hasCache && ((!forceRefresh && age < ttl) || (forceRefresh && age < cooldown)) {
			out := cloneHarnessUsage(c.harnesses)
			at := c.fetchedAt
			rem := 0
			if age < cooldown {
				rem = int(math.Ceil((cooldown - age).Seconds()))
			}
			c.mu.Unlock()
			return out, at, true, rem
		}

		// Coalesce concurrent requests onto a single upstream fetch (singleflight).
		if c.inFlight != nil {
			ch := c.inFlight
			c.mu.Unlock()
			select {
			case <-ch:
				// Loop to read the freshly populated cache.
				forceRefresh = false
				continue
			case <-ctx.Done():
				return nil, time.Now().UTC(), false, 0
			}
		}

		ch := make(chan struct{})
		c.inFlight = ch
		prev := make(map[string]HarnessUsageReport, len(c.harnesses))
		for _, h := range c.harnesses {
			prev[h.ID] = h
		}
		grokSkipUntil := c.grokTUIOnlyUntil
		errUntil := make(map[string]time.Time, len(c.errorUntil))
		for k, v := range c.errorUntil {
			errUntil[k] = v
		}
		c.mu.Unlock()

		// Run upstream CLI calls under a bounded detached context so one closing
		// browser tab never aborts an in-flight coalesced fetch for another tab.
		fetchCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		results := make([]HarnessUsageReport, 3)
		var wg sync.WaitGroup

		runOrReuse := func(idx int, id string, fetch func(context.Context) HarnessUsageReport) {
			if !forceRefresh {
				if until, ok := errUntil[id]; ok && now.Before(until) {
					if old, ok := prev[id]; ok {
						results[idx] = old
						return
					}
				}
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[idx] = fetch(fetchCtx)
			}()
		}

		runOrReuse(0, "agy", s.fetchAgyUsage)
		runOrReuse(1, "codex", s.fetchCodexUsage)
		if !forceRefresh && now.Before(grokSkipUntil) {
			if old, ok := prev["grok"]; ok && old.State == "tui_only" {
				results[2] = old
			} else {
				runOrReuse(2, "grok", s.fetchGrokUsage)
			}
		} else {
			runOrReuse(2, "grok", s.fetchGrokUsage)
		}
		wg.Wait()
		cancel()

		doneAt := time.Now().UTC()
		c.mu.Lock()
		if c.errorUntil == nil {
			c.errorUntil = make(map[string]time.Time)
		}
		for i, rep := range results {
			if rep.State == "error" {
				c.errorUntil[rep.ID] = doneAt.Add(usageErrorBackoff)
				// Preserve last known good quota buckets with a stale flag so a
				// transient error or rate limit never blanks out visible limits.
				if old, ok := prev[rep.ID]; ok && old.State == "ok" && len(old.Groups) > 0 {
					preserved := old
					preserved.Stale = true
					preserved.Detail = rep.Detail
					results[i] = preserved
				}
			} else {
				delete(c.errorUntil, rep.ID)
			}
			if rep.ID == "grok" && rep.State == "tui_only" {
				c.grokTUIOnlyUntil = doneAt.Add(usageGrokTUIOnlyTTL)
			}
		}
		c.harnesses = cloneHarnessUsage(results)
		c.fetchedAt = doneAt
		close(ch)
		c.inFlight = nil
		cooldownSec := int(math.Ceil(c.cooldown().Seconds()))
		c.mu.Unlock()
		return results, doneAt, false, cooldownSec
	}
}

func (s *server) handleUsage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	refresh := r.URL.Query().Get("refresh") == "1" || strings.EqualFold(r.URL.Query().Get("refresh"), "true")
	sessionID := strings.TrimSpace(r.URL.Query().Get("session"))

	var (
		harnesses   []HarnessUsageReport
		fetchedAt   time.Time
		cached      bool
		cooldownSec int
		sessSum     *SessionUsageSummary
		wg          sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		harnesses, fetchedAt, cached, cooldownSec = s.fetchAllHarnessUsage(ctx, refresh)
	}()
	if sessionID != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sessSum = s.sessionUsageSummary(ctx, sessionID)
		}()
	}
	wg.Wait()

	writeJSON(w, http.StatusOK, UsageReport{
		FetchedAt:   fetchedAt.UTC().Format(time.RFC3339),
		Cached:      cached,
		CooldownSec: cooldownSec,
		Session:     sessSum,
		Harnesses:   harnesses,
	})
}
