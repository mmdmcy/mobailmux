package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type consultResult struct {
	Agent      string   `json:"agent"`
	SessionID  string   `json:"session_id,omitempty"`
	Cwd        string   `json:"cwd"`
	Mode       string   `json:"mode"`
	Model      string   `json:"model,omitempty"`
	Effort     string   `json:"effort,omitempty"`
	Command    []string `json:"command,omitempty"`
	Reply      string   `json:"reply,omitempty"`
	Thinking   string   `json:"thinking,omitempty"`
	ToolsCount int      `json:"tools_count,omitempty"`
	Usage      *Usage   `json:"usage,omitempty"`
	DurationMs int64    `json:"duration_ms"`
	Error      string   `json:"error,omitempty"`
	ExitCode   int      `json:"exit_code"`
}

type stringListFlag []string

func (f *stringListFlag) String() string { return strings.Join(*f, ",") }
func (f *stringListFlag) Set(v string) error {
	if s := strings.TrimSpace(v); s != "" {
		*f = append(*f, s)
	}
	return nil
}

func parseConsultAgents(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		a := strings.ToLower(strings.TrimSpace(p))
		if a == "" {
			continue
		}
		switch a {
		case "gemini", "antigravity":
			a = "agy"
		case "chatgpt", "openai":
			a = "codex"
		case "xai":
			a = "grok"
		}
		if a != "agy" && a != "codex" && a != "grok" {
			return nil, fmt.Errorf("unsupported consult agent %q (expected agy, codex, or grok)", p)
		}
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("at least one agent is required (agy, codex, or grok)")
	}
	return out, nil
}

type consultConfig struct {
	Agents   []string
	Cwd      string
	Mode     string
	Resume   string
	Model    string
	Effort   string
	MaxTurns int
	MaxDepth int
	Timeout  time.Duration
	Format   string
	DryRun   bool
	Images   []string
	Prompt   string
	AgyBin   string
	CodexBin string
	GrokBin  string
	Depth    int
}

func buildConsultRequest(cfg consultConfig, agent, binary string) (RunRequest, []string, error) {
	model := strings.TrimSpace(cfg.Model)
	effort := strings.TrimSpace(cfg.Effort)
	if agent == "grok" && model == "" {
		// Default to standard-speed Grok so consults never silently hit 2x fast tiers.
		model = "grok-4.7"
	}
	if agent == "agy" && effort != "" {
		// Only codex and grok take a reasoning effort flag; omit silently in multi-agent fan-out.
		effort = ""
	}
	if _, _, err := validateModelAndEffort(agent, model, effort); err != nil {
		return RunRequest{}, nil, err
	}

	extraEnv := []string{fmt.Sprintf("MBX_CONSULT_DEPTH=%d", cfg.Depth+1)}
	if cfg.MaxDepth > 0 {
		extraEnv = append(extraEnv, fmt.Sprintf("MBX_CONSULT_MAX_DEPTH=%d", cfg.MaxDepth))
	}
	prompt := strings.TrimSpace(cfg.Prompt)
	req := RunRequest{
		Harness:    agent,
		Binary:     binary,
		Cwd:        cfg.Cwd,
		Model:      model,
		Effort:     effort,
		ExternalID: strings.TrimSpace(cfg.Resume),
		Prompt:     prompt,
		ImagePaths: append([]string(nil), cfg.Images...),
		ExtraEnv:   extraEnv,
	}

	switch agent {
	case "codex":
		if cfg.Mode == "read-only" {
			if req.ExternalID == "" {
				req.ExtraArgs = append(req.ExtraArgs, "--sandbox", "read-only")
			} else {
				req.ExtraArgs = append(req.ExtraArgs, "-c", `sandbox_mode="read-only"`)
				req.Prompt = "[Read-only peer consult: inspect only, do not modify files or run mutating commands.]\n\n" + prompt
			}
		} else {
			if req.ExternalID == "" {
				req.ExtraArgs = append(req.ExtraArgs, "--sandbox", "workspace-write")
			}
		}
		return req, append([]string{binary}, buildCodexArgsWithLastMessage(req, "")...), nil

	case "grok":
		maxTurns := cfg.MaxTurns
		if maxTurns <= 0 {
			maxTurns = 24
		}
		if cfg.Mode == "read-only" {
			req.ExtraArgs = append(req.ExtraArgs,
				"--permission-mode", "dontAsk",
				"--tools", "Read,Grep,Glob",
				"--disallowed-tools", "Bash,Edit,Write",
				"--no-memory",
				"--no-subagents",
				"--max-turns", strconv.Itoa(maxTurns),
				"--rules", "Single-turn read-only peer consult. Do not modify files or run shell commands. Skip startup checklists.",
			)
		} else {
			req.GrokAlwaysApprove = true
			req.ExtraArgs = append(req.ExtraArgs,
				"--tools", "Read,Edit,Write,Grep,Glob",
				"--disallowed-tools", "Bash",
				"--no-memory",
				"--no-subagents",
				"--max-turns", strconv.Itoa(maxTurns),
				"--rules", "Scoped peer consult with explicit edit permission. Skip startup checklists and touch only requested files.",
			)
		}
		return req, append([]string{binary}, buildGrokArgs(req)...), nil

	case "agy":
		if cfg.Mode == "read-only" {
			req.ExtraArgs = append(req.ExtraArgs, "--mode", "plan")
			req.Prompt = "[Read-only peer consult: inspect only, do not modify files or run mutating commands. Skip startup checklists.]\n\n" + prompt
		} else {
			req.AgySkipPermissions = true
		}
		return req, append([]string{binary}, buildAgyArgs(req)...), nil

	default:
		return RunRequest{}, nil, fmt.Errorf("unsupported agent: %s", agent)
	}
}

func runSingleConsult(ctx context.Context, cfg consultConfig, agent string) consultResult {
	start := time.Now()
	res := consultResult{
		Agent:  agent,
		Cwd:    cfg.Cwd,
		Mode:   cfg.Mode,
		Model:  cfg.Model,
		Effort: cfg.Effort,
	}

	var binName string
	switch agent {
	case "agy":
		binName = cfg.AgyBin
	case "codex":
		binName = cfg.CodexBin
	case "grok":
		binName = cfg.GrokBin
	}
	binPath, err := exec.LookPath(binName)
	if err != nil {
		if cfg.DryRun {
			binPath = binName
		} else {
			res.Error = fmt.Sprintf("%s CLI (%q) not found in PATH", agent, binName)
			res.ExitCode = 1
			res.DurationMs = time.Since(start).Milliseconds()
			return res
		}
	}

	req, cmdPreview, err := buildConsultRequest(cfg, agent, binPath)
	if err != nil {
		res.Error = err.Error()
		res.ExitCode = 2
		res.DurationMs = time.Since(start).Milliseconds()
		return res
	}
	res.Model = req.Model
	res.Effort = req.Effort
	if cfg.DryRun {
		res.Command = cmdPreview
		res.DurationMs = time.Since(start).Milliseconds()
		return res
	}

	runCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	run := newActiveRun(cancel)

	// Terminate the entire subprocess group on timeout or cancel so descendant
	// processes cannot hold stdout open past the deadline.
	watchStop := make(chan struct{})
	defer func() {
		close(run.done)
		close(watchStop)
	}()
	go func() {
		select {
		case <-runCtx.Done():
			run.terminateGroup()
		case <-watchStop:
		}
	}()

	var (
		mu        sync.Mutex
		extID     = req.ExternalID
		lastErr   string
		doneEv    *StreamEvent
		sawCancel bool
	)

	executeTurn(runCtx, run, req, func(ev StreamEvent) {
		mu.Lock()
		defer mu.Unlock()
		switch ev.Type {
		case "meta":
			if ev.ExternalID != "" {
				extID = ev.ExternalID
			}
			if ev.Model != "" && res.Model == "" {
				res.Model = ev.Model
			}
		case "delta", "thinking", "tool", "usage":
			run.recordEvent(ev)
		case "error":
			lastErr = ev.Error
		case "done":
			cp := ev
			doneEv = &cp
			if ev.Cancelled {
				sawCancel = true
			}
		}
	})

	cancelled := sawCancel || errors.Is(runCtx.Err(), context.DeadlineExceeded) || errors.Is(runCtx.Err(), context.Canceled)
	text, thinking, tools, usage := run.finalize(cancelled)
	res.SessionID = extID
	res.Reply = strings.TrimSpace(text)
	res.Thinking = strings.TrimSpace(thinking)
	res.ToolsCount = len(tools)
	res.Usage = usage
	res.DurationMs = time.Since(start).Milliseconds()

	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		res.Error = fmt.Sprintf("consult timed out after %s", cfg.Timeout)
		res.ExitCode = 124
	} else if lastErr != "" {
		res.Error = lastErr
		res.ExitCode = 1
	} else if cancelled || (doneEv != nil && doneEv.Cancelled) {
		res.Error = "consult cancelled"
		res.ExitCode = 130
	}
	return res
}

func runConsultCLI(args []string) int {
	return runConsultCLIWithIO(args, os.Stdin, os.Stdout, os.Stderr)
}

func runConsultCLIWithIO(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("consult", flag.ContinueOnError)
	fs.SetOutput(stderr)

	agentsFlag := fs.String("agents", "", "Comma-separated target agent(s): agy, codex, grok")
	cwdFlag := fs.String("cwd", ".", "Working directory for the consulted agent(s)")
	modeFlag := fs.String("mode", "read-only", "Permission mode: read-only (default) or edit")
	resumeFlag := fs.String("resume", "", "Resume an existing peer session ID (single agent only)")
	modelFlag := fs.String("model", "", "Optional model ID override")
	effortFlag := fs.String("effort", "", "Optional reasoning effort (codex/grok)")
	maxTurnsFlag := fs.Int("max-turns", 24, "Maximum agentic turns for grok consults")
	maxDepthFlag := fs.Int("max-depth", 2, "Maximum nested consult recursion depth")
	timeoutFlag := fs.Duration("timeout", 3*time.Minute, "Per-agent timeout (e.g. 90s, 3m)")
	formatFlag := fs.String("format", "text", "Output format: text or json")
	dryRunFlag := fs.Bool("dry-run", false, "Print the exact official CLI command(s) without executing")
	promptFileFlag := fs.String("prompt-file", "", "Read prompt text from a file")
	// Default to the unmodified official CLIs (never inherit MBX_WEB_CODEX_BIN
	// wrappers that may inject sandbox-bypass flags for interactive chats).
	agyBinFlag := fs.String("agy-bin", "agy", "Path or name of the agy CLI binary")
	codexBinFlag := fs.String("codex-bin", "codex", "Path or name of the codex CLI binary")
	grokBinFlag := fs.String("grok-bin", "grok", "Path or name of the grok CLI binary")
	var imagesFlag stringListFlag
	fs.Var(&imagesFlag, "image", "Attach an image file path (repeatable)")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage:\n  mbx consult [flags] <agy|codex|grok> <prompt...>\n  mbx consult --agents grok,codex [flags] <prompt...>\n\n")
		fmt.Fprintf(stderr, "Runs unmodified official local CLIs (agy, codex, grok) using your local login.\nRead-only by default. Use --resume <session_id> for multi-turn peer follow-ups.\n\nFlags:\n")
		fs.PrintDefaults()
	}

	// Support both `mbx consult <agent> [flags] <prompt>` and `mbx consult [flags] <agent> <prompt>`.
	leadingAgent := ""
	parseArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		if _, err := parseConsultAgents(args[0]); err == nil {
			leadingAgent = args[0]
			parseArgs = args[1:]
		}
	}

	if err := fs.Parse(parseArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	rest := fs.Args()
	rawAgents := strings.TrimSpace(*agentsFlag)
	if rawAgents == "" {
		if leadingAgent != "" {
			rawAgents = leadingAgent
		} else {
			if len(rest) == 0 {
				fs.Usage()
				return 2
			}
			rawAgents = rest[0]
			rest = rest[1:]
		}
	}
	agents, err := parseConsultAgents(rawAgents)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}

	mode := strings.ToLower(strings.TrimSpace(*modeFlag))
	if mode != "read-only" && mode != "edit" {
		fmt.Fprintf(stderr, "error: --mode must be read-only or edit\n")
		return 2
	}
	format := strings.ToLower(strings.TrimSpace(*formatFlag))
	if format != "text" && format != "json" {
		fmt.Fprintf(stderr, "error: --format must be text or json\n")
		return 2
	}
	if strings.TrimSpace(*resumeFlag) != "" && len(agents) > 1 {
		fmt.Fprintf(stderr, "error: --resume requires a single target agent\n")
		return 2
	}
	if mode == "edit" && len(agents) > 1 {
		fmt.Fprintf(stderr, "error: --mode edit requires a single target agent to avoid conflicting writes\n")
		return 2
	}
	if *timeoutFlag <= 0 {
		fmt.Fprintf(stderr, "error: --timeout must be positive\n")
		return 2
	}

	depth := 0
	if rawDepth := strings.TrimSpace(os.Getenv("MBX_CONSULT_DEPTH")); rawDepth != "" {
		if n, err := strconv.Atoi(rawDepth); err == nil && n >= 0 {
			depth = n
		}
	}
	effectiveMaxDepth := *maxDepthFlag
	if rawMax := strings.TrimSpace(os.Getenv("MBX_CONSULT_MAX_DEPTH")); rawMax != "" {
		if n, err := strconv.Atoi(rawMax); err == nil && n > 0 {
			if effectiveMaxDepth <= 0 || effectiveMaxDepth > n {
				effectiveMaxDepth = n
			}
		}
	}
	if effectiveMaxDepth > 0 && depth >= effectiveMaxDepth {
		fmt.Fprintf(stderr, "error: nested consult depth limit reached (%d >= %d); stop to avoid recursive agent loops\n", depth, effectiveMaxDepth)
		return 1
	}

	const maxConsultStdinBytes = 2 << 20
	var prompt string
	if strings.TrimSpace(*promptFileFlag) != "" {
		raw, err := os.ReadFile(strings.TrimSpace(*promptFileFlag))
		if err != nil {
			fmt.Fprintf(stderr, "error: read prompt file: %v\n", err)
			return 2
		}
		prompt = strings.TrimSpace(string(raw))
	} else if len(rest) > 0 {
		prompt = strings.TrimSpace(strings.Join(rest, " "))
	} else if stdin != nil {
		readStdin := true
		if f, ok := stdin.(*os.File); ok {
			info, err := f.Stat()
			readStdin = err == nil && info.Mode()&os.ModeCharDevice == 0
		}
		if readStdin {
			raw, err := io.ReadAll(io.LimitReader(stdin, maxConsultStdinBytes+1))
			if err != nil {
				fmt.Fprintf(stderr, "error: read stdin prompt: %v\n", err)
				return 2
			}
			if len(raw) > maxConsultStdinBytes {
				fmt.Fprintf(stderr, "error: stdin prompt exceeds %d byte limit\n", maxConsultStdinBytes)
				return 2
			}
			prompt = strings.TrimSpace(string(raw))
		}
	}
	if prompt == "" {
		fmt.Fprintf(stderr, "error: prompt is required (pass as argument, --prompt-file, or stdin)\n")
		return 2
	}

	absCwd, err := filepath.Abs(strings.TrimSpace(*cwdFlag))
	if err != nil {
		fmt.Fprintf(stderr, "error: invalid --cwd: %v\n", err)
		return 2
	}
	if info, err := os.Stat(absCwd); err != nil || !info.IsDir() {
		fmt.Fprintf(stderr, "error: --cwd is not a readable directory: %s\n", absCwd)
		return 2
	}

	absImages := make([]string, 0, len(imagesFlag))
	for _, img := range imagesFlag {
		p, err := filepath.Abs(img)
		if err != nil {
			fmt.Fprintf(stderr, "error: invalid --image %q: %v\n", img, err)
			return 2
		}
		if info, err := os.Stat(p); err != nil || info.IsDir() {
			fmt.Fprintf(stderr, "error: image file not found: %s\n", p)
			return 2
		}
		absImages = append(absImages, p)
	}

	cfg := consultConfig{
		Agents:   agents,
		Cwd:      absCwd,
		Mode:     mode,
		Resume:   strings.TrimSpace(*resumeFlag),
		Model:    strings.TrimSpace(*modelFlag),
		Effort:   strings.TrimSpace(*effortFlag),
		MaxTurns: *maxTurnsFlag,
		MaxDepth: effectiveMaxDepth,
		Timeout:  *timeoutFlag,
		Format:   format,
		DryRun:   *dryRunFlag,
		Images:   absImages,
		Prompt:   prompt,
		AgyBin:   *agyBinFlag,
		CodexBin: *codexBinFlag,
		GrokBin:  *grokBinFlag,
		Depth:    depth,
	}

	results := make([]consultResult, len(agents))
	var wg sync.WaitGroup
	for i, agent := range agents {
		wg.Add(1)
		go func(idx int, name string) {
			defer wg.Done()
			results[idx] = runSingleConsult(context.Background(), cfg, name)
		}(i, agent)
	}
	wg.Wait()

	exitCode := 0
	for _, r := range results {
		if r.ExitCode != 0 && exitCode == 0 {
			exitCode = r.ExitCode
		}
	}

	if format == "json" {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"results": results})
		return exitCode
	}

	for i, r := range results {
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		header := fmt.Sprintf("=== %s (%s", r.Agent, r.Mode)
		if r.Model != "" {
			header += ", " + r.Model
		}
		if r.Effort != "" {
			header += " " + r.Effort
		}
		if r.SessionID != "" {
			header += ", session=" + r.SessionID
		}
		header += ") ==="
		fmt.Fprintln(stdout, header)
		if cfg.DryRun {
			fmt.Fprintf(stdout, "command: %s\n", strings.Join(r.Command, " "))
			continue
		}
		if r.Error != "" {
			fmt.Fprintf(stdout, "error: %s\n", r.Error)
		}
		if r.Reply != "" {
			fmt.Fprintln(stdout, r.Reply)
		}
	}
	return exitCode
}
