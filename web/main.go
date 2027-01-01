package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"mobailmux/web/aiview"
	"mobailmux/web/harness"
)

const reloadFlushGrace = 350 * time.Millisecond

//go:embed static/*
var staticFS embed.FS

type harnessInfo struct {
	DefaultModel  string        `json:"default_model,omitempty"`
	DefaultEffort string        `json:"default_effort,omitempty"`
	ModelWarning  string        `json:"model_warning,omitempty"`
	ID            string        `json:"id"`
	Label         string        `json:"label"`
	Available     bool          `json:"available"`
	HasEffort     bool          `json:"has_effort,omitempty"`
	Models        []modelOption `json:"models"`
	Efforts       []modelOption `json:"efforts,omitempty"`
}

type server struct {
	catalog            codexCatalog
	grokCatalog        grokCatalog
	agentScopes        bool
	auth               *TokenAuth
	oidc               *OIDCManager
	hostName           string
	staticDevices      []DeviceLink
	devicesFile        string
	sessions                     *SessionStore
	uploads                      *UploadStore
	runs                         *RunManager
	fileRoots                    []string
	fileBlocked                  []string
	disableDefaultAgentFileRoots bool
	agyBin             string
	codexBin           string
	grokBin            string
	agySkipPermissions bool
	grokAlwaysApprove  bool
	agyBase            string // optional override for tests
	grokHome           string // optional override for tests
	skillsHome         string // optional override for tests
	agyLSAddr          string // optional override for Antigravity ConversationService host:port
	agyCSRFToken       string // optional override for Antigravity CSRF token

	usageCache         usageCache

	modelMu          sync.Mutex
	agyModels        []modelOption
	agyModelsAt      time.Time
	agyModelsLoaded  bool
	agyModelsRefresh chan struct{}

	svcTitleMu         sync.Mutex
	agySvcTitles       map[string]agyServiceMeta
	agySvcTitlesAt     time.Time
	agySvcTitlesLoaded bool

	reloadPending atomic.Bool
	turnWG        sync.WaitGroup
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func resolveSelfExecutableFrom(arg0 string, osExec func() (string, error), lookPath func(string) (string, error)) string {
	// Prefer os.Args[0] without dereferencing symlinks so launcher symlinks
	// (e.g. ~/.local/bin/mbx-web -> ~/.local/opt/mbx-web/<ver>/bin/mbx-web)
	// pick up newly installed versions on SIGUSR1 in-place reload instead of
	// re-executing the old symlink target returned by /proc/self/exe.
	if arg0 != "" {
		if strings.ContainsRune(arg0, os.PathSeparator) {
			if abs, err := filepath.Abs(arg0); err == nil && isExecutableFile(abs) {
				return abs
			}
		} else if lookPath != nil {
			if p, err := lookPath(arg0); err == nil && p != "" {
				if abs, err := filepath.Abs(p); err == nil && isExecutableFile(abs) {
					return abs
				}
				if isExecutableFile(p) {
					return p
				}
			}
		}
	}
	if osExec != nil {
		if p, err := osExec(); err == nil && p != "" {
			return strings.TrimSuffix(p, " (deleted)")
		}
	}
	if arg0 != "" {
		if abs, err := filepath.Abs(arg0); err == nil {
			return abs
		}
		return arg0
	}
	return ""
}

func resolveSelfExecutable() string {
	var arg0 string
	if len(os.Args) > 0 {
		arg0 = os.Args[0]
	}
	return resolveSelfExecutableFrom(arg0, os.Executable, exec.LookPath)
}

// drainForReload waits until runs stays idle continuously across grace.
// If a signal arrives on sigCh before drain completes, that signal is returned
// with ready=false so the caller can perform a normal shutdown.
func drainForReload(runs *RunManager, sigCh <-chan os.Signal, grace time.Duration, logf func(string, ...any)) (os.Signal, bool) {
	if active, queued := runs.activeCount(), runs.totalQueuedCount(); active == 0 && queued == 0 {
		logf("received SIGUSR1: reloading immediately (idle)")
	} else if queued > 0 {
		logf("received SIGUSR1: draining %d active turn(s) and %d queued item(s) before in-place reload", active, queued)
	} else {
		logf("received SIGUSR1: draining %d active turn(s) before in-place reload", active)
	}

	for {
		if !runs.isIdle() {
			idleCh := runs.idleSignal()
			select {
			case sig := <-sigCh:
				return sig, false
			case <-idleCh:
				continue
			}
		}
		timer := time.NewTimer(grace)
		select {
		case sig := <-sigCh:
			timer.Stop()
			return sig, false
		case <-timer.C:
			if runs.isIdle() {
				return nil, true
			}
		}
	}
}

func (s *server) agyBaseDir() string {
	if s.agyBase != "" {
		return s.agyBase
	}
	return agyBaseDir()
}

func (s *server) agyServiceTitles(ctx context.Context) map[string]agyServiceMeta {
	addr := strings.TrimSpace(s.agyLSAddr)
	token := strings.TrimSpace(s.agyCSRFToken)
	if addr == "" && s.agyBase == "" {
		addr = strings.TrimSpace(os.Getenv("ANTIGRAVITY_LS_ADDRESS"))
		token = strings.TrimSpace(os.Getenv("ANTIGRAVITY_CSRF_TOKEN"))
	}
	if addr == "" || token == "" {
		return nil
	}
	s.svcTitleMu.Lock()
	if s.agySvcTitlesLoaded && time.Since(s.agySvcTitlesAt) < 5*time.Second {
		out := s.agySvcTitles
		s.svcTitleMu.Unlock()
		return out
	}
	s.svcTitleMu.Unlock()

	fetched := fetchAgyServiceTitles(ctx, addr, token)
	s.svcTitleMu.Lock()
	s.agySvcTitles = fetched
	s.agySvcTitlesAt = time.Now()
	s.agySvcTitlesLoaded = true
	s.svcTitleMu.Unlock()
	return fetched
}

func (s *server) enrichManagedAgyTitle(sess *Session, svcTitles map[string]agyServiceMeta) {
	if sess == nil || sess.Harness != "agy" || sess.ExternalID == "" {
		return
	}
	if !isGenericAgyTitle(sess.Title) {
		return
	}
	resolved := resolveAgyTitleWithService(s.agyBaseDir(), sess.ExternalID, "", "", svcTitles)
	if !isGenericAgyTitle(resolved) {
		sess.Title = resolved
	}
}

type presenceSnapshot struct {
	procLocks        map[string]bool
	ignoredOnlyLocks map[string]bool
	parentIDs        map[string]bool
}

func (s *server) currentProcLocks() map[string]bool {
	locks, _ := s.currentProcLocksDetailed()
	return locks
}

func (s *server) currentProcLocksDetailed() (map[string]bool, map[string]bool) {
	ignore := s.runs.activePIDs()
	if ignore == nil {
		ignore = map[int]bool{os.Getpid(): true}
	} else {
		ignore[os.Getpid()] = true
	}
	return readProcLocksDetailed(ignore)
}

func (s *server) currentPresence(ctx context.Context) presenceSnapshot {
	locks, ignored := s.currentProcLocksDetailed()
	return presenceSnapshot{
		procLocks:        locks,
		ignoredOnlyLocks: ignored,
		parentIDs:        lockedAgyParentIDs(ctx, s.agyBaseDir(), locks),
	}
}

func (s *server) sessionPresence(ctx context.Context, sess *Session) presenceSnapshot {
	if sess != nil && sess.Harness == "agy" && sess.ExternalID != "" && !sess.Active {
		return s.currentPresence(ctx)
	}
	locks, ignored := s.currentProcLocksDetailed()
	return presenceSnapshot{procLocks: locks, ignoredOnlyLocks: ignored}
}

func (s *server) markSessionPresence(sess *Session, pres presenceSnapshot) {
	if sess == nil {
		return
	}
	if sess.Harness == "agy" && sess.ExternalID != "" && !sess.Active && !s.runs.isActive(sess.ID) {
		sess.OpenInTerminal = pres.parentIDs[sess.ExternalID] ||
			isAgySessionLockedDetailed(s.agyBaseDir(), sess.ExternalID, pres.procLocks, pres.ignoredOnlyLocks)
	} else {
		sess.OpenInTerminal = false
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes":
		return true
	case "0", "false", "no":
		return false
	default:
		return fallback
	}
}

func defaultPaths() (tokenFile, dataDir, roots string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".mbx-web.token", ".mbx-web-data", "."
	}
	configHome := envOr("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	dataHome := envOr("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	tokenFile = filepath.Join(configHome, "mobailmux", "web.token")
	dataDir = filepath.Join(dataHome, "mbx-web")
	roots = strings.Join([]string{
		filepath.Join(home, "Documents"),
		filepath.Join(home, "Code"),
		home,
	}, ",")
	return tokenFile, dataDir, roots
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "consult" {
		os.Exit(runConsultCLI(os.Args[2:]))
	}
	initialExecPath := resolveSelfExecutable()
	defToken, defData, defRoots := defaultPaths()
	configHome, _ := os.UserConfigDir()

	agentScopes := flag.Bool("agent-scopes", envBool("MBX_WEB_AGENT_SCOPES", workerSliceInstalled(configHome)), "Run turns in separate Linux systemd user scopes under mbxagents.slice")
	listen := flag.String("listen", envOr("MBX_WEB_LISTEN", "127.0.0.1:7348"), "HTTP listen address")
	tokenFile := flag.String("token-file", envOr("MBX_WEB_TOKEN_FILE", defToken), "Path to bearer access token file (0600)")
	initToken := flag.Bool("init-token", false, "Create token file if missing, print its path, and exit")
	dataDir := flag.String("data-dir", envOr("MBX_WEB_DATA_DIR", defData), "Directory for sessions, history, and uploads")
	rootsFlag := flag.String("roots", envOr("MBX_WEB_ROOTS", defRoots), "Comma-separated allowed workspace root directories")
	workspacesFlag := flag.String("workspaces", envOr("MBX_WEB_WORKSPACES", ""), "Optional comma-separated name=path workspace shortcuts shown in New chat")
	workspacesFile := flag.String("workspaces-file", envOr("MBX_WEB_WORKSPACES_FILE", ""), "Optional JSON file listing [{name,path}] workspace shortcuts (defaults to workspaces.json beside token file when present)")
	fileRootsFlag := flag.String("file-roots", envOr("MBX_WEB_FILE_ROOTS", ""), "Optional comma-separated extra read-only root directories for the file/media viewer")
	agyBin := flag.String("agy-bin", envOr("MBX_WEB_AGY_BIN", "agy"), "Path or name of the agy CLI binary")
	codexBin := flag.String("codex-bin", envOr("MBX_WEB_CODEX_BIN", "codex"), "Path or name of the codex CLI binary")
	grokBin := flag.String("grok-bin", envOr("MBX_WEB_GROK_BIN", "grok"), "Path or name of the grok CLI binary")
	agySkipPermissions := flag.Bool("agy-skip-permissions", envBool("MBX_WEB_AGY_SKIP_PERMISSIONS", false), "Pass --dangerously-skip-permissions to agy CLI")
	grokAlwaysApprove := flag.Bool("grok-always-approve", envBool("MBX_WEB_GROK_ALWAYS_APPROVE", false), "Pass --always-approve to grok CLI")
	hostName := flag.String("host-name", envOr("MBX_WEB_HOST_NAME", defaultHostName()), "Display name of this device shown in the UI")
	devicesFlag := flag.String("devices", envOr("MBX_WEB_DEVICES", ""), "Optional comma-separated name=url list for the UI device switcher")
	devicesFile := flag.String("devices-file", envOr("MBX_WEB_DEVICES_FILE", ""), "Optional JSON file listing [{name,url}] entries for the UI device switcher")
	oidcIssuer := flag.String("oidc-issuer", envOr("MBX_WEB_OIDC_ISSUER", ""), "Optional OpenID Connect issuer URL")
	oidcClientID := flag.String("oidc-client-id", envOr("MBX_WEB_OIDC_CLIENT_ID", ""), "Optional OpenID Connect client ID")
	oidcClientSecret := flag.String("oidc-client-secret", envOr("MBX_WEB_OIDC_CLIENT_SECRET", ""), "Optional OpenID Connect client secret")
	oidcClientSecretFile := flag.String("oidc-client-secret-file", envOr("MBX_WEB_OIDC_CLIENT_SECRET_FILE", ""), "Optional file containing the OpenID Connect client secret")
	oidcRedirectURL := flag.String("oidc-redirect-url", envOr("MBX_WEB_OIDC_REDIRECT_URL", ""), "Optional OpenID Connect callback URL (/auth/oidc/callback)")
	oidcAllowedSubjects := flag.String("oidc-allowed-subjects", envOr("MBX_WEB_OIDC_ALLOWED_SUBJECTS", ""), "Optional comma-separated allowed OIDC subject IDs")
	oidcAllowedEmails := flag.String("oidc-allowed-emails", envOr("MBX_WEB_OIDC_ALLOWED_EMAILS", ""), "Optional comma-separated allowed OIDC email addresses")
	oidcAutoLogin := flag.Bool("oidc-auto-login", envBool("MBX_WEB_OIDC_AUTO_LOGIN", true), "Automatically redirect unauthenticated browser visits to OIDC when configured")
	flag.Parse()

	if *initToken {
		_, created, err := loadOrCreateToken(*tokenFile, true)
		if err != nil {
			log.Fatalf("init token: %v", err)
		}
		if created {
			fmt.Printf("created %s\n", *tokenFile)
		} else {
			fmt.Printf("exists %s\n", *tokenFile)
		}
		return
	}

	token := strings.TrimSpace(os.Getenv("MBX_WEB_TOKEN"))
	if token == "" {
		var created bool
		var err error
		token, created, err = loadOrCreateToken(*tokenFile, true)
		if err != nil {
			log.Fatalf("load token: %v", err)
		}
		if created {
			log.Printf("generated access token at %s", *tokenFile)
		}
	}
	auth, err := newTokenAuth(token)
	if err != nil {
		log.Fatalf("invalid token: %v", err)
	}
	oidcCfg, err := loadOIDCConfig(
		*oidcIssuer,
		*oidcClientID,
		*oidcClientSecret,
		*oidcClientSecretFile,
		*oidcRedirectURL,
		*oidcAllowedSubjects,
		*oidcAllowedEmails,
		*oidcAutoLogin,
	)
	if err != nil {
		log.Fatalf("invalid oidc config: %v", err)
	}
	staticDevices, err := parseDevicesFlag(*devicesFlag)
	if err != nil {
		log.Fatalf("invalid devices config: %v", err)
	}
	if strings.TrimSpace(*devicesFile) != "" {
		if _, err := loadDevicesFile(*devicesFile); err != nil {
			log.Fatalf("invalid devices file: %v", err)
		}
	}
	staticWorkspaces, err := parseWorkspacesFlag(*workspacesFlag)
	if err != nil {
		log.Fatalf("invalid workspaces config: %v", err)
	}
	wsFile := strings.TrimSpace(*workspacesFile)
	if wsFile != "" {
		if _, err := loadWorkspacesFile(wsFile); err != nil {
			log.Fatalf("invalid workspaces file: %v", err)
		}
	} else if strings.TrimSpace(*tokenFile) != "" {
		wsFile = filepath.Join(filepath.Dir(*tokenFile), "workspaces.json")
	}

	var roots []string
	for _, part := range strings.Split(*rootsFlag, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			roots = append(roots, trimmed)
		}
	}
	var fileRoots []string
	for _, part := range strings.Split(*fileRootsFlag, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			fileRoots = append(fileRoots, trimmed)
		}
	}
	var fileBlocked []string
	if strings.TrimSpace(*tokenFile) != "" {
		fileBlocked = append(fileBlocked, *tokenFile)
	}
	if strings.TrimSpace(*oidcClientSecretFile) != "" {
		fileBlocked = append(fileBlocked, *oidcClientSecretFile)
	}
	sessions, err := newSessionStore(*dataDir, roots)
	if err != nil {
		log.Fatalf("init session store: %v", err)
	}
	sessions.setShortcuts(staticWorkspaces, wsFile)
	uploads, err := newUploadStore(*dataDir)
	if err != nil {
		log.Fatalf("init upload store: %v", err)
	}

	srv := &server{
		agentScopes:        *agentScopes,
		auth:               auth,
		oidc:               newOIDCManager(oidcCfg, auth.deriveKey(oidcFlowKeyTag)),
		hostName:           strings.TrimSpace(*hostName),
		staticDevices:      staticDevices,
		devicesFile:        strings.TrimSpace(*devicesFile),
		sessions:           sessions,
		uploads:            uploads,
		runs:               newRunManager(),
		fileRoots:          fileRoots,
		fileBlocked:        fileBlocked,
		agyBin:             *agyBin,
		codexBin:           *codexBin,
		grokBin:            *grokBin,
		agySkipPermissions: *agySkipPermissions,
		grokAlwaysApprove:  *grokAlwaysApprove,
	}

	httpServer := &http.Server{
		Addr:              *listen,
		Handler:           srv.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0, // SSE streams remain open for the length of a turn
		IdleTimeout:       120 * time.Second,
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	reloadCh, stopReloadSig := registerReloadSignal()
	defer stopReloadSig()

	var shouldReexec atomic.Bool
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		normalShutdown := func(sig os.Signal) {
			killed := srv.runs.cancelAllForShutdown()
			if killed > 0 {
				log.Printf("received %v: shutting down with %d active turn(s)", sig, killed)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = httpServer.Shutdown(ctx)
			// Wait briefly for interrupted turns to finish persisting messages/errors.
			turnsDone := make(chan struct{})
			go func() {
				srv.turnWG.Wait()
				close(turnsDone)
			}()
			select {
			case <-turnsDone:
			case <-time.After(4 * time.Second):
				log.Printf("shutdown: timed out waiting for active turns to persist")
			}
		}

		select {
		case sig := <-sigCh:
			normalShutdown(sig)
			return
		case <-reloadCh:
			srv.reloadPending.Store(true)
			sig, ready := drainForReload(srv.runs, sigCh, reloadFlushGrace, log.Printf)
			if !ready {
				normalShutdown(sig)
				return
			}
			select {
			case sig := <-sigCh:
				normalShutdown(sig)
				return
			default:
			}
			shouldReexec.Store(true)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = httpServer.Shutdown(ctx)
			srv.turnWG.Wait()
			select {
			case sig := <-sigCh:
				shouldReexec.Store(false)
				log.Printf("received %v during reload shutdown: aborting in-place reload", sig)
			default:
			}
		}
	}()

	// Pre-warm agy, codex, and grok model discovery in parallel so the first /api/meta is instant.
	if agyPath, ok := srv.resolveBinary(srv.agyBin); ok {
		go srv.triggerAgyModelsRefresh(agyPath)
	}
	go srv.codexInfo(context.Background())
	go srv.grokInfo(context.Background())

	log.Printf("mbx-web listening on http://%s", *listen)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
	<-shutdownDone

	if shouldReexec.Load() {
		if initialExecPath == "" {
			log.Printf("in-place reload failed: executable path unknown")
			os.Exit(1)
		}
		info, err := os.Stat(initialExecPath)
		if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			log.Printf("in-place reload failed: executable %q missing or not executable (err=%v)", initialExecPath, err)
			os.Exit(1)
		}
		log.Printf("re-executing %s in place (pid=%d)", initialExecPath, os.Getpid())
		if err := reexecSelf(initialExecPath, os.Args, os.Environ()); err != nil {
			log.Printf("in-place reload exec failed: %v", err)
			os.Exit(1)
		}
	}
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"shell":          embeddedShellVersion(),
			"version":        embeddedBuildVersion(),
			"active_turns":   s.runs.activeCount(),
			"agent_scopes":   s.agentScopes,
			"reload_pending": s.reloadPending.Load(),
		})
	})
	mux.HandleFunc("GET /api/auth/info", s.handleAuthInfo)
	mux.HandleFunc("POST /api/auth/login", s.auth.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", s.auth.handleLogout)
	mux.HandleFunc("GET /auth/oidc/start", s.handleOIDCStart)
	mux.HandleFunc("GET /auth/oidc/callback", s.handleOIDCCallback)

	mux.HandleFunc("GET /api/meta", s.auth.require(s.handleMeta))
	mux.HandleFunc("GET /api/usage", s.auth.require(s.handleUsage))
	mux.HandleFunc("GET /api/skills", s.auth.require(s.handleSkills))
	mux.HandleFunc("GET /api/sessions", s.auth.require(s.handleListSessions))
	mux.HandleFunc("POST /api/sessions", s.auth.require(s.handleCreateSession))
	mux.HandleFunc("GET /api/sessions/{id}", s.auth.require(s.handleGetSession))
	mux.HandleFunc("GET /api/sessions/{id}/worktree", s.auth.require(s.handleGetSessionWorktree))
	mux.HandleFunc("GET /api/sessions/{id}/subagents/{subid}", s.auth.require(s.handleGetSessionSubagent))
	mux.HandleFunc("PATCH /api/sessions/{id}", s.auth.require(s.handleUpdateSession))
	mux.HandleFunc("DELETE /api/sessions/{id}", s.auth.require(s.handleDeleteSession))
	mux.HandleFunc("POST /api/sessions/{id}/send", s.auth.require(s.handleSend))
	mux.HandleFunc("POST /api/sessions/{id}/queue", s.auth.require(s.handleEnqueueMessage))
	mux.HandleFunc("PATCH /api/sessions/{id}/queue/{qid}", s.auth.require(s.handleUpdateQueuedMessage))
	mux.HandleFunc("DELETE /api/sessions/{id}/queue/{qid}", s.auth.require(s.handleDeleteQueuedMessage))
	mux.HandleFunc("POST /api/sessions/{id}/queue/drain", s.auth.require(s.handleDrainQueue))
	mux.HandleFunc("POST /api/sessions/{id}/cancel", s.auth.require(s.handleCancel))

	mux.HandleFunc("POST /api/upload", s.auth.require(s.uploads.handleUpload))
	mux.HandleFunc("GET /api/uploads/{id}", s.auth.require(s.uploads.handleGet))
	mux.HandleFunc("GET /api/files/raw", s.auth.require(s.handleFileRaw))
	mux.HandleFunc("GET /api/files/sandbox", s.auth.require(s.handleFileSandbox))
	mux.HandleFunc("GET /api/files/preview", s.auth.require(s.handleFilePreview))
	mux.HandleFunc("GET /api/files/open", s.auth.require(s.handleFileOpen))
	mux.HandleFunc("GET /p/{token}/{rel...}", s.handleFilePreviewSite)
	mux.HandleFunc("HEAD /p/{token}/{rel...}", s.handleFilePreviewSite)
	mux.HandleFunc("OPTIONS /p/{token}/{rel...}", s.handleFilePreviewSite)
	mux.HandleFunc("GET /aiview.js", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		aiview.ServeViewerJS(w, r)
	})

	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	staticAssets := getStaticAssets(sub)
	fileServer := http.FileServer(http.FS(sub))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/auth/") || strings.HasPrefix(p, "/p/") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if (p == "/" || p == "/index.html") && s.shouldAutoRedirectOIDC(r) {
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, "/auth/oidc/start", http.StatusSeeOther)
			return
		}
		if (p == "/app.js" || p == "/boot.js" || p == "/style.css") && r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else if p == "/" || p == "/index.html" || p == "/app.js" || p == "/boot.js" || p == "/style.css" || p == "/sw.js" || p == "/manifest.webmanifest" {
			w.Header().Set("Cache-Control", "no-cache")
		} else if strings.HasPrefix(p, "/icon") || strings.HasPrefix(p, "/apple-touch-icon") {
			w.Header().Set("Cache-Control", "public, max-age=86400")
		}
		if p == "/manifest.webmanifest" {
			w.Header().Set("Content-Type", "application/manifest+json")
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			rel := strings.TrimPrefix(p, "/")
			if rel == "" {
				rel = "index.html"
			} else if rel == "apple-touch-icon.png" || rel == "apple-touch-icon-precomposed.png" || rel == "apple-touch-icon-180x180.png" || rel == "apple-touch-icon-180x180-precomposed.png" {
				rel = "icon-180.png"
			}
			if meta, ok := staticAssets[rel]; ok {
				useGzip := r.Method == http.MethodGet && len(meta.gzipBody) > 0 && acceptsGzip(r)
				etag := meta.etag
				if useGzip && meta.gzipETag != "" {
					etag = meta.gzipETag
				}
				w.Header().Set("ETag", etag)
				if etagMatches(r.Header.Get("If-None-Match"), etag) {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				if useGzip {
					if meta.contentType != "" {
						w.Header().Set("Content-Type", meta.contentType)
					}
					w.Header().Set("Content-Encoding", "gzip")
					w.Header().Add("Vary", "Accept-Encoding")
					w.Header().Set("Content-Length", strconv.Itoa(len(meta.gzipBody)))
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(meta.gzipBody)
					return
				}
				if len(meta.rawBody) > 0 {
					if meta.contentType != "" {
						w.Header().Set("Content-Type", meta.contentType)
					}
					w.Header().Set("Content-Length", strconv.Itoa(len(meta.rawBody)))
					w.WriteHeader(http.StatusOK)
					if r.Method == http.MethodGet {
						_, _ = w.Write(meta.rawBody)
					}
					return
				}
			}
		}
		fileServer.ServeHTTP(w, r)
	})

	return securityHeaders(gzipMiddleware(mux))
}

func (s *server) resolveBinary(name string) (string, bool) {
	if strings.ContainsRune(name, filepath.Separator) {
		info, err := os.Stat(name)
		if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			return "", false
		}
		return name, true
	}
	p, err := exec.LookPath(name)
	return p, err == nil
}

func parseAgyModelsOutput(raw string) []modelOption {
	discovered := harness.ParseAgyModels(raw)
	models := make([]modelOption, 0, len(discovered))
	for _, m := range discovered {
		models = append(models, modelOption{ID: m.ID, Label: m.Label})
	}
	return models
}

func (s *server) triggerAgyModelsRefresh(bin string) <-chan struct{} {
	s.modelMu.Lock()
	if s.agyModelsRefresh != nil {
		ch := s.agyModelsRefresh
		s.modelMu.Unlock()
		return ch
	}
	ch := make(chan struct{})
	s.agyModelsRefresh = ch
	s.modelMu.Unlock()

	go func() {
		defer func() {
			s.modelMu.Lock()
			close(ch)
			if s.agyModelsRefresh == ch {
				s.agyModelsRefresh = nil
			}
			s.modelMu.Unlock()
		}()
		qctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out, err := filteredCommand(qctx, bin, "models").Output()
		var models []modelOption
		if err == nil {
			models = parseAgyModelsOutput(string(out))
		} else {
			log.Printf("discoverAgyModels failed: %v", err)
		}
		s.modelMu.Lock()
		if len(models) > 0 || !s.agyModelsLoaded {
			s.agyModels = models
		}
		s.agyModelsAt = time.Now()
		s.agyModelsLoaded = true
		s.modelMu.Unlock()
	}()
	return ch
}

func (s *server) discoverAgyModels(ctx context.Context, bin string) []modelOption {
	s.modelMu.Lock()
	loaded := s.agyModelsLoaded
	cached := append([]modelOption(nil), s.agyModels...)
	age := time.Since(s.agyModelsAt)
	s.modelMu.Unlock()

	ttl := 5 * time.Minute
	if len(cached) == 0 {
		ttl = 30 * time.Second
	}
	if loaded && age < ttl {
		return cached
	}

	done := s.triggerAgyModelsRefresh(bin)
	// If we already have cached models, return immediately and let the refresh update in background.
	if len(cached) > 0 {
		return cached
	}

	// On first cold call, wait briefly for fast local/mock CLIs without killing the background fetch.
	select {
	case <-done:
	case <-ctx.Done():
	case <-time.After(1500 * time.Millisecond):
	}
	s.modelMu.Lock()
	out := append([]modelOption(nil), s.agyModels...)
	s.modelMu.Unlock()
	return out
}

func (s *server) resolveAgyDefault(models []modelOption) (string, string) {
	hm := make([]harness.Model, 0, len(models))
	for _, m := range models {
		hm = append(hm, harness.Model{ID: m.ID, Label: m.Label})
	}
	return harness.ResolveAgyDefaultModel(s.agyBaseDir(), hm)
}

func (s *server) handleMeta(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	agyBin, hasAgy := s.resolveBinary(s.agyBin)

	var (
		wg              sync.WaitGroup
		discoveredAgy   []modelOption
		codexH          harnessInfo
		grokH           harnessInfo
		dirs            []string
		workspaceGroups []WorkspaceGroup
	)
	if hasAgy {
		wg.Add(1)
		go func() {
			defer wg.Done()
			discoveredAgy = s.discoverAgyModels(ctx, agyBin)
		}()
	}
	wg.Add(3)
	go func() {
		defer wg.Done()
		codexH = s.codexInfoFast(ctx)
	}()
	go func() {
		defer wg.Done()
		grokH = s.grokInfoFast(ctx)
	}()
	go func() {
		defer wg.Done()
		dirs, workspaceGroups = s.sessions.discoverWorkspaces()
	}()
	wg.Wait()

	var (
		agyDefaultID    string
		agyDefaultLabel string
	)
	if hasAgy {
		agyDefaultID, agyDefaultLabel = s.resolveAgyDefault(discoveredAgy)
	}
	defaultOptionLabel := "Default"
	if agyDefaultLabel != "" {
		defaultOptionLabel = "Default (" + agyDefaultLabel + ")"
	}
	agyModels := make([]modelOption, 0, 1+len(discoveredAgy))
	agyModels = append(agyModels, modelOption{ID: "", Label: defaultOptionLabel})
	agyModels = append(agyModels, discoveredAgy...)

	harnesses := []harnessInfo{
		{ID: "agy", Label: "agy", Available: hasAgy, DefaultModel: agyDefaultID, Models: agyModels},
		codexH,
		grokH,
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"host":             s.hostName,
		"version":          embeddedBuildVersion(),
		"devices":          s.resolveDevices(),
		"harnesses":        harnesses,
		"roots":            s.sessions.roots(),
		"files_enabled":    len(s.allowedFileRoots()) > 0,
		"dirs":             dirs,
		"workspace_groups": workspaceGroups,
	})
}

func (s *server) shouldAutoRedirectOIDC(r *http.Request) bool {
	if s.oidc == nil || !s.oidc.config.AutoLogin {
		return false
	}
	if r.Method != http.MethodGet {
		return false
	}
	if s.auth.isAuthorized(r) {
		return false
	}
	q := r.URL.Query()
	if q.Get("local") != "" || q.Get("logged_out") != "" || q.Get("auth_error") != "" {
		return false
	}
	// Do not hijack background service-worker cache fetches.
	if mode := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode"))); mode != "" && mode != "navigate" {
		return false
	}
	return true
}

func (s *server) handleAuthInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	oidcEnabled := s.oidc != nil
	oidcAuto := oidcEnabled && s.oidc.config.AutoLogin
	writeJSON(w, http.StatusOK, map[string]any{
		"host":          s.hostName,
		"authenticated": s.auth.isAuthorized(r),
		"oidc":          oidcEnabled,
		"oidc_auto":     oidcAuto,
		"oidc_start":    "/auth/oidc/start",
	})
}

func (s *server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	svcTitles := s.agyServiceTitles(r.Context())
	agySummaries := listAgySummariesFromBaseWithService(r.Context(), s.agyBaseDir(), 25, svcTitles)
	agyUserInputAt := make(map[string]*time.Time, len(agySummaries))
	for _, dbSess := range agySummaries {
		if dbSess.ExternalID != "" && dbSess.ActiveAt != nil {
			agyUserInputAt[dbSess.ExternalID] = dbSess.ActiveAt
		}
	}
	// Snapshot /proc/locks right before inspecting session active state so
	// sqlite3 latency above never widens a turn-start/turn-finish race.
	pres := s.currentPresence(r.Context())
	subagentCounts := countRunningAgySubagentsByParent(r.Context(), s.agyBaseDir(), pres.procLocks)
	managed := s.sessions.list()
	seenAgy := make(map[string]bool)
	for _, sess := range managed {
		sess.Activity = s.runs.activity(sess.ID)
		sess.Active = sess.Activity != nil
		sess.QueuedCount = s.runs.queueCount(sess.ID)
		sess.Empty = !sess.Active && sess.QueuedCount == 0 && s.sessions.isEmpty(sess)
		markWorktreeRemoved(sess)
		s.markSessionPresence(sess, pres)
		s.enrichManagedAgyTitle(sess, svcTitles)
		if sess.Harness == "agy" {
			if sess.ExternalID != "" {
				seenAgy[sess.ExternalID] = true
			}
			n := 0
			if sess.ExternalID != "" {
				n = subagentCounts[sess.ExternalID]
			}
			if liveN := s.runs.runningSubagentCount(sess.ID); liveN > n {
				n = liveN
			}
			if n > 0 {
				sess.RunningSubagents = n
			}
		}
		if sess.Active && sess.Activity != nil && sess.Activity.StartedAt != nil {
			sess.ActiveAt = sess.Activity.StartedAt
		} else if sess.OpenInTerminal || sess.RunningSubagents > 0 {
			if t := agyUserInputAt[sess.ExternalID]; t != nil {
				sess.ActiveAt = t
			}
		} else if sess.QueuedCount > 0 {
			if qt := s.runs.firstQueuedAt(sess.ID); !qt.IsZero() {
				t := qt
				sess.ActiveAt = &t
			}
		}
	}
	out := make([]*Session, 0, len(managed)+len(agySummaries))
	out = append(out, managed...)
	for _, dbSess := range agySummaries {
		if seenAgy[dbSess.ExternalID] {
			continue
		}
		cp := dbSess
		s.markSessionPresence(&cp, pres)
		if n := subagentCounts[cp.ExternalID]; n > 0 {
			cp.RunningSubagents = n
		}
		if !cp.OpenInTerminal && cp.RunningSubagents == 0 {
			cp.ActiveAt = nil
		}
		out = append(out, &cp)
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

func (s *server) cachedAgyModels() []modelOption {
	s.modelMu.Lock()
	defer s.modelMu.Unlock()
	if len(s.agyModels) == 0 {
		return nil
	}
	return append([]modelOption(nil), s.agyModels...)
}

func (s *server) formatModelLabel(harness, rawModel string) string {
	switch harness {
	case "codex":
		return normalizeModelLabel(rawModel, s.catalog.cached().Models)
	case "grok":
		return normalizeModelLabel(rawModel, s.grokCatalog.cached().Models)
	case "agy":
		return normalizeModelLabel(rawModel, s.cachedAgyModels())
	default:
		return strings.TrimSpace(rawModel)
	}
}

func (s *server) harnessBinary(harness string) (string, bool) {
	switch harness {
	case "agy":
		return s.resolveBinary(s.agyBin)
	case "codex":
		return s.resolveBinary(s.codexBin)
	case "grok":
		return s.resolveBinary(s.grokBin)
	default:
		return "", false
	}
}

func (s *server) populateModelLabel(sess *Session) {
	if sess == nil {
		return
	}
	sess.ModelLabel = s.formatModelLabel(sess.Harness, sess.Model)
}

func (s *server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Harness        string `json:"harness"`
		Cwd            string `json:"cwd"`
		Model          string `json:"model"`
		Effort         string `json:"effort"`
		Title          string `json:"title"`
		ExternalID     string `json:"external_id"`
		Worktree       bool   `json:"worktree"`
		WorktreeBranch string `json:"worktree_branch"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	if req.ExternalID != "" {
		if req.Worktree {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot create a worktree when resuming an existing conversation"})
			return
		}
		if existing, ok := s.sessions.findByExternalID(req.Harness, req.ExternalID); ok {
			existing.Active = s.runs.isActive(existing.ID)
			markWorktreeRemoved(existing)
			s.populateModelLabel(existing)
			writeJSON(w, http.StatusOK, existing)
			return
		}
	}
	model, effort, err := s.validateSelection(r.Context(), req.Harness, req.Model, req.Effort)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	cwd := req.Cwd
	var repoRoot, worktreeBranch string
	if req.Worktree {
		validBase, err := s.sessions.validateCwd(req.Cwd)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		resolvedRepo, err := resolveGitRepoRoot(r.Context(), validBase)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		validRepo, err := s.sessions.validateCwd(resolvedRepo)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repository root is outside allowed roots"})
			return
		}
		wtPath, branch, err := createManagedWorktree(r.Context(), validRepo, req.WorktreeBranch, req.Title, s.sessions.roots(), s.sessions.worktreeFallbackRoot())
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		cwd = wtPath
		repoRoot = validRepo
		worktreeBranch = branch
	}
	sess, err := s.sessions.createWithWorktree(req.Harness, cwd, model, effort, req.Title, req.ExternalID, repoRoot, worktreeBranch)
	if err != nil {
		if req.Worktree {
			rollbackManagedWorktree(r.Context(), repoRoot, cwd, worktreeBranch)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	sess.Empty = s.sessions.isEmpty(sess)
	s.populateModelLabel(sess)
	writeJSON(w, http.StatusCreated, sess)
}

func (s *server) handleGetSessionWorktree(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, ok := s.sessions.get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}
	if sess.RepoRoot == "" || sess.WorktreeBranch == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session does not use a managed worktree"})
		return
	}
	st := inspectWorktree(r.Context(), sess, s.sessions.roots(), s.sessions.worktreeFallbackRoot())
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleUpdateSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Model    *string `json:"model"`
		Effort   *string `json:"effort"`
		Archived *bool   `json:"archived"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	sess, err := s.ensureManagedSession(r, id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.Archived != nil && *req.Archived && s.runs.isActive(sess.ID) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Stop the running turn before archiving."})
		return
	}
	if req.Archived != nil && req.Model == nil && req.Effort == nil {
		updated, err := s.sessions.setArchived(sess.ID, *req.Archived)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to update session"})
			return
		}
		updated.Active = s.runs.isActive(updated.ID)
		updated.QueuedCount = s.runs.queueCount(updated.ID)
		updated.Empty = !updated.Active && updated.QueuedCount == 0 && s.sessions.isEmpty(updated)
		s.populateModelLabel(updated)
		writeJSON(w, http.StatusOK, updated)
		return
	}
	nextModel := sess.Model
	if req.Model != nil {
		nextModel = strings.TrimSpace(*req.Model)
	}
	nextEffort := sess.Effort
	if nextModel != sess.Model {
		nextEffort = ""
	}
	if req.Effort != nil {
		nextEffort = strings.TrimSpace(*req.Effort)
	}
	validModel, validEffort, err := s.validateSelection(r.Context(), sess.Harness, nextModel, nextEffort)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// A partial update was validated against a particular pair. Do not mix
	// it with a concurrent model change from another browser.
	conflict := false
	updated, err := s.sessions.update(sess.ID, func(cur *Session) {
		if (req.Model == nil || req.Effort == nil) && (cur.Model != sess.Model || cur.Effort != sess.Effort) {
			conflict = true
			return
		}
		cur.Model, cur.Effort = validModel, validEffort
		if req.Archived != nil {
			cur.Archived = *req.Archived
		}
	})
	if conflict {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Model choice changed elsewhere. Refresh and retry."})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to update session"})
		return
	}
	updated.Active = s.runs.isActive(updated.ID)
	updated.QueuedCount = s.runs.queueCount(updated.ID)
	updated.Empty = !updated.Active && updated.QueuedCount == 0 && s.sessions.isEmpty(updated)
	updated.QueuedCount = s.runs.queueCount(updated.ID)
	s.populateModelLabel(updated)
	writeJSON(w, http.StatusOK, updated)
}

type messageWindowQuery struct {
	limit     int
	hasBefore bool
	before    int
	minProse  int
}

func parseMessageWindowQuery(r *http.Request) (messageWindowQuery, error) {
	q := r.URL.Query()
	var out messageWindowQuery
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		v, convErr := strconv.Atoi(rawLimit)
		if convErr != nil || v < 0 {
			return messageWindowQuery{}, errors.New("limit must be a non-negative integer")
		}
		out.limit = v
	}
	if q.Has("before") {
		rawBefore := strings.TrimSpace(q.Get("before"))
		if rawBefore != "" {
			v, convErr := strconv.Atoi(rawBefore)
			if convErr != nil || v < 0 {
				return messageWindowQuery{}, errors.New("before must be a non-negative integer")
			}
			out.hasBefore = true
			out.before = v
		}
	}
	if q.Has("min_prose") {
		rawMin := strings.TrimSpace(q.Get("min_prose"))
		if rawMin != "" {
			v, convErr := strconv.Atoi(rawMin)
			if convErr != nil || v < 0 || v > 20 {
				return messageWindowQuery{}, errors.New("min_prose must be an integer between 0 and 20")
			}
			out.minProse = v
		}
	} else if !out.hasBefore && (out.limit == 0 || out.limit >= defaultMessageLimit) {
		out.minProse = defaultMinProseMessages
	}
	return out, nil
}

// trimInProgressAgyTail strips trailing non-user transcript entries written
// during an active mbx-web run (at or after activeRun.StartedAt) so polling
// GET /api/sessions/{id} does not duplicate the in-progress active_run bubble.
func trimInProgressAgyTail(win messageWindow, activeRun *ActiveRunSnapshot) messageWindow {
	if activeRun == nil || activeRun.StartedAt.IsZero() || len(win.Messages) == 0 {
		return win
	}
	cutoff := activeRun.StartedAt.Add(-2 * time.Second)
	end := len(win.Messages)
	for end > 0 {
		m := win.Messages[end-1]
		if m.Role == "user" || m.StopReason != "" {
			break
		}
		if !m.CreatedAt.IsZero() && m.CreatedAt.Before(cutoff) {
			break
		}
		end--
	}
	if end == len(win.Messages) {
		return win
	}
	trimmed := len(win.Messages) - end
	win.Messages = win.Messages[:end]
	if win.Total >= trimmed {
		win.Total -= trimmed
	}
	if win.End >= trimmed {
		win.End -= trimmed
	}
	return win
}

func (s *server) loadSessionWindow(sess *Session, wq messageWindowQuery, activeRun *ActiveRunSnapshot) (messageWindow, error) {
	localPath, history, _, err := s.sessions.getOrBuildHistoryIndex(sess.ID)
	if err != nil {
		return messageWindow{}, err
	}
	if sess.Harness == "agy" && sess.ExternalID != "" {
		var inProgressCutoff time.Time
		if !wq.hasBefore && activeRun != nil && !activeRun.StartedAt.IsZero() {
			inProgressCutoff = activeRun.StartedAt.Add(-2 * time.Second)
		}
		if agyWin, agyErr := readManagedAgyWindowWithOptions(s.agyBaseDir(), sess.ExternalID, wq.limit, wq.hasBefore, wq.before, wq.minProse, inProgressCutoff, localPath, history); agyErr == nil && agyWin.Total > len(history) {
			if !wq.hasBefore && activeRun != nil {
				agyWin = trimInProgressAgyTail(agyWin, activeRun)
			}
			return agyWin, nil
		}
	}
	win, err := readLocalWindowWithProse(localPath, history, wq.limit, wq.hasBefore, wq.before, wq.minProse)
	if err == nil && !wq.hasBefore {
		for i := len(win.Messages) - 1; i >= 0; i-- {
			m := win.Messages[i]
			if m.Role == "assistant" && m.Usage != nil {
				switch sess.Harness {
				case "codex":
					attachCodexContext(sess.ExternalID, m.Usage)
				case "agy":
					attachAgyContext(s.agyBaseDir(), sess.ExternalID, m.Usage)
				}
				break
			}
		}
	}
	return win, err
}

func (s *server) listSessionSubagents(ctx context.Context, sess *Session, activeRun *ActiveRunSnapshot, pres presenceSnapshot) []SubagentInfo {
	if sess == nil || sess.Harness != "agy" {
		return nil
	}
	var (
		tools       []ToolEntry
		activeStart time.Time
	)
	if sess.Source == "managed" || sess.Source == "" {
		tools = append(tools, s.sessions.readSubagentTools(sess.ID)...)
	}
	if activeRun != nil {
		tools = append(tools, activeRun.Tools...)
		activeStart = activeRun.StartedAt
	}
	if sess.ExternalID == "" && len(tools) == 0 {
		return nil
	}
	return listAgySubagents(ctx, s.agyBaseDir(), sess.ExternalID, tools, activeStart, pres.procLocks)
}

func countRunningSubagents(subs []SubagentInfo) int {
	n := 0
	for _, sub := range subs {
		if sub.Status == "running" || sub.Status == "waiting" {
			n++
		}
	}
	return n
}

func writeSessionWindow(w http.ResponseWriter, sess any, active bool, activeRun *ActiveRunSnapshot, win messageWindow, queued []QueuedMessage, subagents []SubagentInfo) {
	if win.Messages == nil {
		win.Messages = []Message{}
	}
	if queued == nil {
		queued = []QueuedMessage{}
	}
	if subagents == nil {
		subagents = []SubagentInfo{}
	}
	payload := map[string]any{
		"session":         sess,
		"messages":        win.Messages,
		"active":          active,
		"total_messages":  win.Total,
		"has_more":        win.HasMore,
		"next_before":     win.NextBefore,
		"window_start":    win.Start,
		"window_end":      win.End,
		"queued_messages": queued,
		"subagents":       subagents,
	}
	if active && activeRun != nil {
		if len(subagents) > 0 && len(activeRun.Subagents) == 0 {
			cp := *activeRun
			cp.Subagents = subagents
			activeRun = &cp
		}
		payload["active_run"] = activeRun
	}
	writeJSON(w, http.StatusOK, payload)
}

// applyAgyFinishTime refines the latest assistant message timestamp on an idle
// agy conversation using the session's completion timestamp (conversation_summaries
// last_modified_time or managed turn finish time) when it falls shortly after
// the final PLANNER_RESPONSE created_at.
func applyAgyFinishTime(win *messageWindow, updatedAt time.Time, active bool) {
	if active || win == nil || updatedAt.IsZero() || len(win.Messages) == 0 {
		return
	}
	if win.Total > 0 && win.End < win.Total {
		return
	}
	last := &win.Messages[len(win.Messages)-1]
	if last.Role != "assistant" {
		return
	}
	if last.CreatedAt.IsZero() {
		last.CreatedAt = updatedAt
		return
	}
	if updatedAt.After(last.CreatedAt) && updatedAt.Sub(last.CreatedAt) <= 15*time.Minute {
		last.CreatedAt = updatedAt
	}
}

func (s *server) serveManagedSession(w http.ResponseWriter, r *http.Request, sess *Session, svcTitles map[string]agyServiceMeta, wq messageWindowQuery, lite bool) {
	var activeRun *ActiveRunSnapshot
	if lite {
		activeRun = s.runs.snapshotLite(sess.ID)
	} else {
		activeRun = s.runs.snapshot(sess.ID)
	}
	sess.Active = activeRun != nil
	sess.Activity = s.runs.activity(sess.ID)
	queued := s.runs.listQueue(sess.ID)
	sess.QueuedCount = len(queued)
	sess.Empty = !sess.Active && sess.QueuedCount == 0 && s.sessions.isEmpty(sess)
	markWorktreeRemoved(sess)
	sess.QueuePaused = s.runs.queuePaused(sess.ID)
	pres := s.sessionPresence(r.Context(), sess)
	s.markSessionPresence(sess, pres)
	s.enrichManagedAgyTitle(sess, svcTitles)
	subagents := s.listSessionSubagents(r.Context(), sess, activeRun, pres)
	sess.RunningSubagents = countRunningSubagents(subagents)
	win, err := s.loadSessionWindow(sess, wq, activeRun)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read history"})
		return
	}
	if sess.Harness == "agy" {
		finishAt := sess.UpdatedAt
		if sm, ok := svcTitles[sess.ExternalID]; ok && sm.UpdatedAt.After(finishAt) {
			finishAt = sm.UpdatedAt
		}
		applyAgyFinishTime(&win, finishAt, sess.Active)
	}
	if sess.Model == "" && win.Model != "" {
		sess.Model = win.Model
	}
	s.populateModelLabel(sess)
	writeSessionWindow(w, sess, sess.Active, activeRun, win, queued, subagents)
}

func (s *server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	wq, qerr := parseMessageWindowQuery(r)
	if qerr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": qerr.Error()})
		return
	}

	lite := r.URL.Query().Get("lite") == "1"
	if sess, ok := s.sessions.get(id); ok {
		s.serveManagedSession(w, r, sess, s.agyServiceTitles(r.Context()), wq, lite)
		return
	}

	if strings.HasPrefix(id, agySessionPrefix) {
		extID := strings.TrimPrefix(id, agySessionPrefix)
		svcTitles := s.agyServiceTitles(r.Context())
		if existing, ok := s.sessions.findByExternalID("agy", extID); ok {
			s.serveManagedSession(w, r, existing, svcTitles, wq, lite)
			return
		}
		win, err := readAgyTranscriptWindowWithProse(s.agyBaseDir(), extID, wq.limit, wq.hasBefore, wq.before, wq.minProse)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
		meta, found := lookupAgySummaryByID(r.Context(), s.agyBaseDir(), extID, svcTitles)
		if !found {
			title := resolveAgyTitleWithService(s.agyBaseDir(), extID, "", "", svcTitles)
			if title == untitledSessionTitle {
				for _, m := range win.Messages {
					if m.Role == "user" {
						if clean := firstLineTitle(m.Text, maxAutoTitleLen); !isGenericAgyTitle(clean) {
							title = clean
							break
						}
					}
				}
			}
			var ts time.Time
			if sm, ok := svcTitles[extID]; ok {
				ts = sm.UpdatedAt
			}
			meta = Session{
				ID:         id,
				Harness:    "agy",
				ExternalID: extID,
				Title:      title,
				Source:     "agy-db",
				CreatedAt:  ts,
				UpdatedAt:  ts,
			}
		}
		if meta.Model == "" && win.Model != "" {
			meta.Model = win.Model
		}
		s.populateModelLabel(&meta)
		pres := s.currentPresence(r.Context())
		s.markSessionPresence(&meta, pres)
		applyAgyFinishTime(&win, meta.UpdatedAt, meta.Active)
		subagents := s.listSessionSubagents(r.Context(), &meta, nil, pres)
		meta.RunningSubagents = countRunningSubagents(subagents)
		writeSessionWindow(w, meta, false, nil, win, nil, subagents)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
}

func (s *server) handleGetSessionSubagent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	subID := r.PathValue("subid")
	if !safeIDRe.MatchString(subID) || strings.Contains(subID, "..") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid subagent id"})
		return
	}
	wq, qerr := parseMessageWindowQuery(r)
	if qerr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": qerr.Error()})
		return
	}

	var (
		sess      *Session
		activeRun *ActiveRunSnapshot
	)
	if managed, ok := s.sessions.get(id); ok {
		sess = managed
		activeRun = s.runs.snapshot(managed.ID)
	} else if strings.HasPrefix(id, agySessionPrefix) {
		extID := strings.TrimPrefix(id, agySessionPrefix)
		if !safeIDRe.MatchString(extID) || strings.Contains(extID, "..") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
		if existing, ok := s.sessions.findByExternalID("agy", extID); ok {
			sess = existing
			activeRun = s.runs.snapshot(existing.ID)
		} else {
			sess = &Session{
				ID:         id,
				Harness:    "agy",
				ExternalID: extID,
				Source:     "agy-db",
			}
		}
	}
	if sess == nil || sess.Harness != "agy" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "subagent not found"})
		return
	}

	pres := s.sessionPresence(r.Context(), sess)
	subs := s.listSessionSubagents(r.Context(), sess, activeRun, pres)
	var matched *SubagentInfo
	for i := range subs {
		if subs[i].ID == subID {
			cp := subs[i]
			matched = &cp
			break
		}
	}
	if matched == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "subagent not found"})
		return
	}

	win, err := readAgyTranscriptWindowWithProse(s.agyBaseDir(), subID, wq.limit, wq.hasBefore, wq.before, wq.minProse)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusOK, map[string]any{
				"subagent":       matched,
				"messages":       []Message{},
				"total_messages": 0,
				"has_more":       false,
				"next_before":    0,
			})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read subagent transcript"})
		return
	}
	if matched.Status != "running" && matched.Status != "waiting" {
		applyAgyFinishTime(&win, matched.UpdatedAt, false)
	}
	msgs := win.Messages
	if msgs == nil {
		msgs = []Message{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"subagent":       matched,
		"messages":       msgs,
		"total_messages": win.Total,
		"has_more":       win.HasMore,
		"next_before":    win.Start,
	})
}

func (s *server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	emptyOnly := r.URL.Query().Get("empty_only") == "1" || r.URL.Query().Get("empty_only") == "true"
	existing, _ := s.sessions.get(id)
	writeDeleteResult := func(sess *Session) {
		resp := map[string]any{"ok": true}
		if sess != nil && sess.RepoRoot != "" && sess.WorktreeBranch != "" {
			removed, keptReason := cleanupManagedWorktreeIfSafe(r.Context(), sess, s.sessions.roots(), s.sessions.worktreeFallbackRoot())
			if removed {
				resp["worktree_removed"] = true
			} else if keptReason != "" {
				resp["worktree_kept"] = true
				resp["worktree_reason"] = keptReason
				resp["worktree_path"] = sess.Cwd
				resp["worktree_branch"] = sess.WorktreeBranch
			}
		}
		writeJSON(w, http.StatusOK, resp)
	}
	if emptyOnly {
		if !s.runs.tryBeginEmptyDelete(id) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "Conversation is active or has queued messages. Refreshing list."})
			return
		}
		defer s.runs.endDelete(id)
		if err := s.sessions.deleteIfEmpty(id); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
				return
			}
			if errors.Is(err, errSessionNotEmpty) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "Conversation is no longer empty. Refreshing list."})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete session"})
			return
		}
		writeDeleteResult(existing)
		return
	}
	s.runs.beginDelete(id)
	defer s.runs.endDelete(id)
	if run := s.runs.cancelTurn(id, "", false); run != nil {
		select {
		case <-run.done:
		case <-r.Context().Done():
			return
		case <-time.After(6 * time.Second):
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "Turn is still stopping. Retry delete in a moment."})
			return
		}
	}
	s.runs.clearQueue(id)
	if err := s.sessions.delete(id); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete session"})
		return
	}
	s.runs.clearQueue(id)
	writeDeleteResult(existing)
}

func (s *server) handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	run := s.runs.cancelTurn(id, r.Header.Get("X-Mbx-Turn-Id"), false)
	if run != nil {
		// Wait for this turn's history and slot release, including SIGKILL
		// escalation after three seconds. Never wait for a later turn.
		select {
		case <-run.done:
		case <-r.Context().Done():
			return
		case <-time.After(6 * time.Second):
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "Turn is still stopping. Refresh the session before sending again."})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"cancelled": run != nil})
}

func (s *server) ensureManagedSession(r *http.Request, id string) (*Session, error) {
	if sess, ok := s.sessions.get(id); ok {
		return sess, nil
	}
	if !strings.HasPrefix(id, agySessionPrefix) {
		return nil, os.ErrNotExist
	}
	extID := strings.TrimPrefix(id, agySessionPrefix)
	if existing, ok := s.sessions.findByExternalID("agy", extID); ok {
		return existing, nil
	}
	var cwd, title string
	svcTitles := s.agyServiceTitles(r.Context())
	for _, dbSess := range listAgySummariesFromBaseWithService(r.Context(), s.agyBaseDir(), 50, svcTitles) {
		if dbSess.ExternalID == extID {
			cwd = dbSess.Cwd
			title = dbSess.Title
			break
		}
	}
	if cwd == "" {
		if dbSess, ok := lookupAgySummaryByID(r.Context(), s.agyBaseDir(), extID, svcTitles); ok {
			cwd = dbSess.Cwd
			if isGenericAgyTitle(title) && !isGenericAgyTitle(dbSess.Title) {
				title = dbSess.Title
			}
		}
	}
	if isGenericAgyTitle(title) {
		title = resolveAgyTitleWithService(s.agyBaseDir(), extID, "", "", svcTitles)
	}
	if cwd == "" {
		return nil, errors.New("workspace not found for resumed session")
	}
	validCwd, err := s.sessions.validateCwd(cwd)
	if err != nil {
		return nil, errors.New("session workspace is outside allowed roots")
	}
	model := readAgyTranscriptLatestModelFromBase(s.agyBaseDir(), extID)
	return s.sessions.create("agy", validCwd, model, "", title, extID)
}

type preparedTurn struct {
	sess       *Session
	prompt     string
	model      string
	effort     string
	binPath    string
	imagePaths []string
	imageRefs  []ImageRef
}

func (s *server) prepareTurn(r *http.Request, sessionID, rawText string, imageIDs []string, reqModel string, reqEffort *string) (*preparedTurn, int, string) {
	prompt := strings.TrimSpace(rawText)
	if prompt == "" && len(imageIDs) == 0 {
		return nil, http.StatusBadRequest, "message cannot be empty"
	}
	if len(imageIDs) > 12 {
		return nil, http.StatusBadRequest, "too many attached files"
	}

	sess, err := s.ensureManagedSession(r, sessionID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, http.StatusNotFound, "session not found"
		}
		return nil, http.StatusBadRequest, err.Error()
	}
	validCwd, err := s.sessions.validateCwd(sess.Cwd)
	if err != nil {
		if sess.RepoRoot != "" {
			if _, serr := os.Stat(sess.Cwd); errors.Is(serr, os.ErrNotExist) {
				return nil, http.StatusGone, "This session's worktree was removed. Start a new chat in " + filepath.Base(sess.RepoRoot) + "."
			}
		}
		return nil, http.StatusForbidden, "session workspace is outside allowed roots"
	}
	sessCopy := *sess
	sessCopy.Cwd = validCwd
	sess = &sessCopy

	model := sess.Model
	if strings.TrimSpace(reqModel) != "" {
		model = strings.TrimSpace(reqModel)
	}
	effort := sess.Effort
	if model != sess.Model {
		effort = ""
	}
	if reqEffort != nil {
		effort = strings.TrimSpace(*reqEffort)
	}
	model, effort, err = s.validateSelection(r.Context(), sess.Harness, model, effort)
	if err != nil {
		return nil, http.StatusBadRequest, err.Error()
	}

	binPath, ok := s.harnessBinary(sess.Harness)
	if !ok {
		return nil, http.StatusBadRequest, sess.Harness + " binary not found"
	}

	imagePaths := make([]string, 0, len(imageIDs))
	imageRefs := make([]ImageRef, 0, len(imageIDs))
	for _, imgID := range imageIDs {
		p, err := s.uploads.resolve(imgID)
		if err != nil {
			return nil, http.StatusBadRequest, "invalid or missing upload: " + imgID
		}
		imagePaths = append(imagePaths, p)
		imageRefs = append(imageRefs, ImageRef{
			ID:   imgID,
			URL:  "/api/uploads/" + imgID,
			Mime: mimeForUploadID(imgID),
		})
	}

	return &preparedTurn{
		sess:       sess,
		prompt:     prompt,
		model:      model,
		effort:     effort,
		binPath:    binPath,
		imagePaths: imagePaths,
		imageRefs:  imageRefs,
	}, http.StatusOK, ""
}

func (s *server) persistTurnStart(sess *Session, prompt, model, effort string, imageRefs []ImageRef) (*Session, error) {
	if (sess.Title == "New conversation" || sess.Title == untitledSessionTitle || strings.TrimSpace(sess.Title) == "") && prompt != "" {
		title := firstLineTitle(prompt, maxAutoTitleLen)
		if title != "" {
			if updated, err := s.sessions.update(sess.ID, func(cur *Session) {
				cur.Title = title
				cur.Model = model
				cur.Effort = effort
			}); err == nil {
				sess = updated
			}
		}
	} else if model != sess.Model || effort != sess.Effort {
		if updated, err := s.sessions.update(sess.ID, func(cur *Session) {
			cur.Model = model
			cur.Effort = effort
		}); err == nil {
			sess = updated
		}
	}

	userMsg := Message{
		Role:   "user",
		Text:   prompt,
		Images: imageRefs,
	}
	if err := s.sessions.appendMessage(sess.ID, userMsg); err != nil {
		return sess, err
	}
	return sess, nil
}

func (s *server) runSessionTurnAsync(runCtx context.Context, cancelRun context.CancelFunc, run *ActiveRun, sess *Session, runReq RunRequest) {
	runReq.AgentScopes = s.agentScopes
	s.turnWG.Add(1)
	go func() {
		defer s.turnWG.Done()
		defer cancelRun()

		var (
			lastErr     string
			extMu       sync.Mutex
			savedExtID  = sess.ExternalID
			savedModel  = sess.Model
			doneEv      *StreamEvent
			subPollStop = make(chan struct{})
			subPollDone = make(chan struct{})
			subPollWake = make(chan struct{}, 1)
		)

		if sess.Harness == "agy" {
			go func() {
				defer close(subPollDone)
				ticker := time.NewTicker(1500 * time.Millisecond)
				defer ticker.Stop()
				pollOnce := func() {
					extMu.Lock()
					extID := savedExtID
					extMu.Unlock()
					tools, startedAt := run.toolsSnapshot()
					if extID == "" && len(tools) == 0 {
						return
					}
					locks := s.currentProcLocks()
					subs := listAgySubagents(runCtx, s.agyBaseDir(), extID, tools, startedAt, locks)
					if len(subs) > 0 {
						if run.setSubagents(subs) {
							run.emit(StreamEvent{Type: "subagents", Subagents: subs})
						}
					}
				}
				for {
					select {
					case <-subPollStop:
						return
					case <-runCtx.Done():
						return
					case <-subPollWake:
						pollOnce()
					case <-ticker.C:
						pollOnce()
					}
				}
			}()
		} else {
			close(subPollDone)
		}

		executeTurn(runCtx, run, runReq, func(ev StreamEvent) {
			switch ev.Type {
			case "meta":
				if ev.ExternalID != "" {
					extMu.Lock()
					changed := ev.ExternalID != savedExtID
					if changed {
						savedExtID = ev.ExternalID
					}
					extMu.Unlock()
					if changed {
						_, _ = s.sessions.update(sess.ID, func(cur *Session) {
							cur.ExternalID = ev.ExternalID
						})
					}
				}
				if ev.Model != "" {
					extMu.Lock()
					fillModel := savedModel == ""
					if fillModel {
						savedModel = ev.Model
					}
					extMu.Unlock()
					if fillModel {
						_, _ = s.sessions.update(sess.ID, func(cur *Session) {
							if cur.Model == "" {
								cur.Model = ev.Model
							}
						})
					}
				}
			case "delta", "thinking", "tool", "usage":
				if ev.Type == "usage" && ev.Usage != nil {
					extMu.Lock()
					id := savedExtID
					extMu.Unlock()
					switch sess.Harness {
					case "codex":
						attachCodexContext(id, ev.Usage)
					case "agy":
						attachAgyContext(s.agyBaseDir(), id, ev.Usage)
					}
				}
				run.recordEvent(ev)
				if sess.Harness == "agy" && ev.Type == "tool" && ev.Tool != nil &&
					strings.Contains(strings.ToLower(ev.Tool.Name), "subagent") {
					select {
					case subPollWake <- struct{}{}:
					default:
					}
				}
			case "error":
				lastErr = ev.Error
			case "done":
				cp := ev
				doneEv = &cp
				return
			}
			run.emit(ev)
		})

		close(subPollStop)
		<-subPollDone

		extMu.Lock()
		finalExtID := savedExtID
		extMu.Unlock()

		// Final subagent snapshot refresh for agy turns before emitting done.
		if sess.Harness == "agy" && finalExtID != "" && !run.wasKilled() {
			tools, startedAt := run.toolsSnapshot()
			locks := s.currentProcLocks()
			if subs := listAgySubagents(context.Background(), s.agyBaseDir(), finalExtID, tools, startedAt, locks); len(subs) > 0 {
				if run.setSubagents(subs) {
					run.emit(StreamEvent{Type: "subagents", Subagents: subs})
				}
			}
		}

		shutdownKilled := run.wasShutdownKilled()
		cancelled := shutdownKilled || run.wasKilled() || (doneEv != nil && doneEv.Cancelled)
		finalText, finalThinking, finalTools, finalUsage := run.finalize(cancelled)
		if sess.Harness == "agy" && finalUsage != nil && finalUsage.ContextTokens == 0 {
			attachAgyContext(s.agyBaseDir(), finalExtID, finalUsage)
		}
		stopReason := ""
		if shutdownKilled {
			stopReason = "server_restart"
			if lastErr == "" {
				lastErr = "Server restarted while this turn was running."
			}
		} else if cancelled {
			stopReason = "cancelled"
			doneEv = &StreamEvent{Type: "done", Cancelled: true}
		}
		if cancelled || finalText != "" || finalThinking != "" || len(finalTools) > 0 {
			if err := s.sessions.appendMessage(sess.ID, Message{
				Role:       "assistant",
				Text:       finalText,
				Thinking:   finalThinking,
				Tools:      finalTools,
				Usage:      finalUsage,
				StopReason: stopReason,
			}); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Printf("session %s: failed to persist assistant message: %v", sess.ID, err)
			}
		}
		if lastErr != "" {
			if err := s.sessions.appendMessage(sess.ID, Message{
				Role: "error",
				Text: lastErr,
			}); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Printf("session %s: failed to persist error message: %v", sess.ID, err)
			}
		}
		if _, err := s.sessions.update(sess.ID, func(cur *Session) {
			if finalExtID != "" {
				cur.ExternalID = finalExtID
			}
		}); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("session %s: failed to update session metadata: %v", sess.ID, err)
		}

		allowDrain := !cancelled && lastErr == ""
		if allowDrain && s.runs.hasQueued(sess.ID) {
			cur, ok := s.sessions.get(sess.ID)
			if !ok {
				allowDrain = false
			} else if _, err := s.sessions.validateCwd(cur.Cwd); err != nil {
				allowDrain = false
				_ = s.sessions.appendMessage(cur.ID, Message{Role: "error", Text: "Session workspace is outside allowed roots."})
			}
		}
		nextItem, nextRun, nextCtx, nextCancel := s.runs.finishAndPopNext(sess.ID, run, allowDrain, doneEv)
		if nextItem != nil && nextRun != nil {
			_ = s.startQueuedTurn(nextCtx, nextCancel, nextRun, sess.ID, *nextItem)
		}
	}()
}

func (s *server) startQueuedTurn(runCtx context.Context, cancelRun context.CancelFunc, run *ActiveRun, sessionID string, item QueuedMessage) error {
	sess, ok := s.sessions.get(sessionID)
	if !ok {
		cancelRun()
		s.runs.finish(sessionID, run)
		return os.ErrNotExist
	}
	validCwd, err := s.sessions.validateCwd(sess.Cwd)
	if err != nil {
		msg := "Session workspace is outside allowed roots."
		if sess.RepoRoot != "" {
			if _, serr := os.Stat(sess.Cwd); errors.Is(serr, os.ErrNotExist) {
				msg = "This session's worktree was removed. Start a new chat in " + filepath.Base(sess.RepoRoot) + "."
			}
		}
		_ = s.sessions.appendMessage(sess.ID, Message{Role: "error", Text: msg})
		cancelRun()
		s.runs.requeueFrontPaused(sessionID, run, item)
		return errors.New(msg)
	}
	sessCopy := *sess
	sessCopy.Cwd = validCwd
	sess = &sessCopy
	// The queue holds the exact pair validated at submission, including empty defaults.
	validModel, validEffort, err := validateModelAndEffort(sess.Harness, item.Model, item.Effort)
	if err != nil {
		cancelRun()
		s.runs.finish(sessionID, run)
		return err
	}
	binPath, ok := s.harnessBinary(sess.Harness)
	if !ok {
		msg := sess.Harness + " binary not found"
		_ = s.sessions.appendMessage(sess.ID, Message{Role: "error", Text: msg})
		cancelRun()
		s.runs.finish(sessionID, run)
		return errors.New(msg)
	}

	imagePaths := make([]string, 0, len(item.ImageIDs))
	imageRefs := make([]ImageRef, 0, len(item.ImageIDs))
	for _, imgID := range item.ImageIDs {
		p, err := s.uploads.resolve(imgID)
		if err != nil {
			continue
		}
		imagePaths = append(imagePaths, p)
		imageRefs = append(imageRefs, ImageRef{
			ID:   imgID,
			URL:  "/api/uploads/" + imgID,
			Mime: mimeForUploadID(imgID),
		})
	}

	updatedSess, err := s.persistTurnStart(sess, item.Text, validModel, validEffort, imageRefs)
	if err != nil {
		log.Printf("startQueuedTurn %s: persistTurnStart failed: %v", sessionID, err)
		_ = s.sessions.appendMessage(sess.ID, Message{Role: "error", Text: "Failed to start queued message."})
		cancelRun()
		s.runs.finish(sessionID, run)
		return err
	}
	runReq := RunRequest{
		SessionID:          updatedSess.ID,
		Harness:            updatedSess.Harness,
		Binary:             binPath,
		Cwd:                updatedSess.Cwd,
		Model:              validModel,
		Effort:             validEffort,
		ExternalID:         updatedSess.ExternalID,
		Prompt:             item.Text,
		ImagePaths:         imagePaths,
		AgySkipPermissions: s.agySkipPermissions,
		GrokAlwaysApprove:  s.grokAlwaysApprove,
	}
	s.runSessionTurnAsync(runCtx, cancelRun, run, updatedSess, runReq)
	return nil
}

func (s *server) handleSend(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Text     string   `json:"text"`
		ImageIDs []string `json:"image_ids"`
		Model    string   `json:"model"`
		Effort   *string  `json:"effort"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024)).Decode(&req); err != nil {
		log.Printf("handleSend %s: invalid request body: %v", id, err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	prep, status, errMsg := s.prepareTurn(r, id, req.Text, req.ImageIDs, req.Model, req.Effort)
	if errMsg != "" {
		log.Printf("handleSend %s: rejected (%d): %s", id, status, errMsg)
		writeJSON(w, status, map[string]string{"error": errMsg})
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		log.Printf("handleSend %s: streaming unsupported", id)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	run, err := s.runs.start(prep.sess.ID, cancelRun)
	if err != nil {
		cancelRun()
		log.Printf("handleSend %s: conflict: %v", prep.sess.ID, err)
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}

	sess, err := s.persistTurnStart(prep.sess, prep.prompt, prep.model, prep.effort, prep.imageRefs)
	if err != nil {
		log.Printf("handleSend %s: persistTurnStart failed: %v", prep.sess.ID, err)
		s.runs.finish(prep.sess.ID, run)
		cancelRun()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist user message"})
		return
	}

	subCh, unsub := run.subscribe()
	defer unsub()

	runReq := RunRequest{
		SessionID:          sess.ID,
		Harness:            sess.Harness,
		Binary:             prep.binPath,
		Cwd:                sess.Cwd,
		Model:              prep.model,
		Effort:             prep.effort,
		ExternalID:         sess.ExternalID,
		Prompt:             prep.prompt,
		ImagePaths:         prep.imagePaths,
		AgySkipPermissions: s.agySkipPermissions,
		GrokAlwaysApprove:  s.grokAlwaysApprove,
	}

	// Send initial session meta event immediately before streaming CLI output.
	w.Header().Set("X-Mbx-Session-Id", sess.ID)
	w.Header().Set("X-Mbx-Turn-Id", run.id)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	initMeta, _ := json.Marshal(map[string]any{
		"type":        "meta",
		"session_id":  sess.ID,
		"external_id": sess.ExternalID,
		"title":       sess.Title,
		"model":       sess.Model,
		"model_label": s.formatModelLabel(sess.Harness, sess.Model),
		"effort":      sess.Effort,
	})
	_, _ = fmt.Fprintf(w, "event: meta\ndata: %s\n\n", initMeta)
	flusher.Flush()

	s.runSessionTurnAsync(runCtx, cancelRun, run, sess, runReq)

	copyStream(w, flusher.Flush, subCh, r.Context().Done())
}

func (s *server) handleEnqueueMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Text     string   `json:"text"`
		ImageIDs []string `json:"image_ids"`
		Model    string   `json:"model"`
		Effort   *string  `json:"effort"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	prep, status, errMsg := s.prepareTurn(r, id, req.Text, req.ImageIDs, req.Model, req.Effort)
	if errMsg != "" {
		writeJSON(w, status, map[string]string{"error": errMsg})
		return
	}

	item := QueuedMessage{
		ID:        newID(),
		Text:      prep.prompt,
		ImageIDs:  append([]string(nil), req.ImageIDs...),
		Images:    prep.imageRefs,
		Model:     prep.model,
		Effort:    prep.effort,
		CreatedAt: time.Now().UTC(),
	}

	queued, queueCopy, run, runCtx, cancelRun, err := s.runs.enqueueOrStart(prep.sess.ID, item)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if queued {
		writeJSON(w, http.StatusAccepted, map[string]any{
			"queued":          true,
			"started":         false,
			"session_id":      prep.sess.ID,
			"item":            item,
			"queued_messages": queueCopy,
		})
		return
	}

	// Session was idle: start the turn immediately so the message never sits stranded.
	sess, err := s.persistTurnStart(prep.sess, prep.prompt, prep.model, prep.effort, prep.imageRefs)
	if err != nil {
		s.runs.finish(prep.sess.ID, run)
		cancelRun()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist user message"})
		return
	}
	runReq := RunRequest{
		SessionID:          sess.ID,
		Harness:            sess.Harness,
		Binary:             prep.binPath,
		Cwd:                sess.Cwd,
		Model:              prep.model,
		Effort:             prep.effort,
		ExternalID:         sess.ExternalID,
		Prompt:             prep.prompt,
		ImagePaths:         prep.imagePaths,
		AgySkipPermissions: s.agySkipPermissions,
		GrokAlwaysApprove:  s.grokAlwaysApprove,
	}
	s.runSessionTurnAsync(runCtx, cancelRun, run, sess, runReq)

	writeJSON(w, http.StatusOK, map[string]any{
		"queued":          false,
		"started":         true,
		"session_id":      sess.ID,
		"queued_messages": queueCopy,
	})
}

func (s *server) handleDeleteQueuedMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	qid := r.PathValue("qid")
	if strings.HasPrefix(id, agySessionPrefix) {
		extID := strings.TrimPrefix(id, agySessionPrefix)
		if existing, ok := s.sessions.findByExternalID("agy", extID); ok {
			id = existing.ID
		}
	}
	removed, remaining := s.runs.removeQueued(id, qid)
	if !removed {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "queued message not found", "queued_messages": remaining})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": true, "queued_messages": remaining})
}

func (s *server) handleUpdateQueuedMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	qid := r.PathValue("qid")
	if strings.HasPrefix(id, agySessionPrefix) {
		extID := strings.TrimPrefix(id, agySessionPrefix)
		if existing, ok := s.sessions.findByExternalID("agy", extID); ok {
			id = existing.ID
		}
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	updated, remaining, err := s.runs.updateQueued(id, qid, req.Text)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		writeJSON(w, code, map[string]any{"error": err.Error(), "queued_messages": remaining})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"updated": true, "item": updated, "queued_messages": remaining})
}

func (s *server) handleDrainQueue(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if strings.HasPrefix(id, agySessionPrefix) {
		extID := strings.TrimPrefix(id, agySessionPrefix)
		if existing, ok := s.sessions.findByExternalID("agy", extID); ok {
			id = existing.ID
		}
	}
	sess, ok := s.sessions.get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}
	if _, err := s.sessions.validateCwd(sess.Cwd); err != nil {
		status := http.StatusForbidden
		msg := "Session workspace is outside allowed roots."
		if sess.RepoRoot != "" {
			if _, serr := os.Stat(sess.Cwd); errors.Is(serr, os.ErrNotExist) {
				status = http.StatusGone
				msg = "This session's worktree was removed. Start a new chat in " + filepath.Base(sess.RepoRoot) + "."
			}
		}
		writeJSON(w, status, map[string]any{
			"started":         false,
			"error":           msg,
			"queued_messages": s.runs.listQueue(id),
		})
		return
	}
	item, remaining, run, runCtx, cancelRun, err := s.runs.drainNextIfIdle(id)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if item == nil {
		writeJSON(w, http.StatusOK, map[string]any{"started": false, "queued_messages": remaining})
		return
	}
	if err := s.startQueuedTurn(runCtx, cancelRun, run, id, *item); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) {
			status = http.StatusNotFound
		} else if strings.Contains(err.Error(), "allowed roots") {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]any{
			"started":         false,
			"error":           err.Error(),
			"queued_messages": s.runs.listQueue(id),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"started": true, "session_id": id, "queued_messages": remaining})
}
