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
	"syscall"
	"time"
)

//go:embed static/*
var staticFS embed.FS

type harnessInfo struct {
	ID        string        `json:"id"`
	Label     string        `json:"label"`
	Available bool          `json:"available"`
	Models    []modelOption `json:"models"`
	Efforts   []modelOption `json:"efforts,omitempty"`
}

type server struct {
	auth               *TokenAuth
	oidc               *OIDCManager
	hostName           string
	staticDevices      []DeviceLink
	devicesFile        string
	sessions           *SessionStore
	uploads            *UploadStore
	runs               *RunManager
	agyBin             string
	codexBin           string
	agySkipPermissions bool
	agyBase            string // optional override for tests
	agyLSAddr          string // optional override for Antigravity ConversationService host:port
	agyCSRFToken       string // optional override for Antigravity CSRF token

	modelMu     sync.Mutex
	agyModels   []modelOption
	agyModelsAt time.Time

	svcTitleMu     sync.Mutex
	agySvcTitles   map[string]agyServiceMeta
	agySvcTitlesAt time.Time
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
	if time.Since(s.agySvcTitlesAt) < 5*time.Second && s.agySvcTitles != nil {
		out := s.agySvcTitles
		s.svcTitleMu.Unlock()
		return out
	}
	s.svcTitleMu.Unlock()

	fetched := fetchAgyServiceTitles(ctx, addr, token)
	if len(fetched) > 0 {
		s.svcTitleMu.Lock()
		s.agySvcTitles = fetched
		s.agySvcTitlesAt = time.Now()
		s.svcTitleMu.Unlock()
	}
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
	procLocks map[string]bool
	parentIDs map[string]bool
}

func (s *server) currentPresence(ctx context.Context) presenceSnapshot {
	ignore := s.runs.activePIDs()
	if ignore == nil {
		ignore = map[int]bool{os.Getpid(): true}
	} else {
		ignore[os.Getpid()] = true
	}
	locks := readProcLocks(ignore)
	return presenceSnapshot{
		procLocks: locks,
		parentIDs: lockedAgyParentIDs(ctx, s.agyBaseDir(), locks),
	}
}

func (s *server) markSessionPresence(sess *Session, pres presenceSnapshot) {
	if sess == nil {
		return
	}
	if sess.Harness == "agy" && sess.ExternalID != "" && !sess.Active {
		sess.OpenInTerminal = pres.parentIDs[sess.ExternalID] ||
			isAgySessionLockedInBaseWithLocks(s.agyBaseDir(), sess.ExternalID, pres.procLocks)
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
	defToken, defData, defRoots := defaultPaths()

	listen := flag.String("listen", envOr("MBX_WEB_LISTEN", "127.0.0.1:7348"), "HTTP listen address")
	tokenFile := flag.String("token-file", envOr("MBX_WEB_TOKEN_FILE", defToken), "Path to bearer access token file (0600)")
	initToken := flag.Bool("init-token", false, "Create token file if missing, print its path, and exit")
	dataDir := flag.String("data-dir", envOr("MBX_WEB_DATA_DIR", defData), "Directory for sessions, history, and uploads")
	rootsFlag := flag.String("roots", envOr("MBX_WEB_ROOTS", defRoots), "Comma-separated allowed workspace root directories")
	agyBin := flag.String("agy-bin", envOr("MBX_WEB_AGY_BIN", "agy"), "Path or name of the agy CLI binary")
	codexBin := flag.String("codex-bin", envOr("MBX_WEB_CODEX_BIN", "codex"), "Path or name of the codex CLI binary")
	agySkipPermissions := flag.Bool("agy-skip-permissions", envBool("MBX_WEB_AGY_SKIP_PERMISSIONS", false), "Pass --dangerously-skip-permissions to agy CLI")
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

	var roots []string
	for _, part := range strings.Split(*rootsFlag, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			roots = append(roots, trimmed)
		}
	}
	sessions, err := newSessionStore(*dataDir, roots)
	if err != nil {
		log.Fatalf("init session store: %v", err)
	}
	uploads, err := newUploadStore(*dataDir)
	if err != nil {
		log.Fatalf("init upload store: %v", err)
	}

	srv := &server{
		auth:               auth,
		oidc:               newOIDCManager(oidcCfg, auth.deriveKey(oidcFlowKeyTag)),
		hostName:           strings.TrimSpace(*hostName),
		staticDevices:      staticDevices,
		devicesFile:        strings.TrimSpace(*devicesFile),
		sessions:           sessions,
		uploads:            uploads,
		runs:               newRunManager(),
		agyBin:             *agyBin,
		codexBin:           *codexBin,
		agySkipPermissions: *agySkipPermissions,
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
	go func() {
		<-sigCh
		srv.runs.cancelAll()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	}()

	log.Printf("mbx-web listening on http://%s", *listen)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /api/auth/info", s.handleAuthInfo)
	mux.HandleFunc("POST /api/auth/login", s.auth.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", s.auth.handleLogout)
	mux.HandleFunc("GET /auth/oidc/start", s.handleOIDCStart)
	mux.HandleFunc("GET /auth/oidc/callback", s.handleOIDCCallback)

	mux.HandleFunc("GET /api/meta", s.auth.require(s.handleMeta))
	mux.HandleFunc("GET /api/sessions", s.auth.require(s.handleListSessions))
	mux.HandleFunc("POST /api/sessions", s.auth.require(s.handleCreateSession))
	mux.HandleFunc("GET /api/sessions/{id}", s.auth.require(s.handleGetSession))
	mux.HandleFunc("DELETE /api/sessions/{id}", s.auth.require(s.handleDeleteSession))
	mux.HandleFunc("POST /api/sessions/{id}/send", s.auth.require(s.handleSend))
	mux.HandleFunc("POST /api/sessions/{id}/cancel", s.auth.require(s.handleCancel))

	mux.HandleFunc("POST /api/upload", s.auth.require(s.uploads.handleUpload))
	mux.HandleFunc("GET /api/uploads/{id}", s.auth.require(s.uploads.handleGet))

	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/auth/") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if (p == "/" || p == "/index.html") && s.shouldAutoRedirectOIDC(r) {
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, "/auth/oidc/start", http.StatusSeeOther)
			return
		}
		if p == "/sw.js" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		if p == "/manifest.webmanifest" {
			w.Header().Set("Content-Type", "application/manifest+json")
		}
		fileServer.ServeHTTP(w, r)
	})

	return securityHeaders(mux)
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

func (s *server) discoverAgyModels(ctx context.Context, bin string) []modelOption {
	s.modelMu.Lock()
	if time.Since(s.agyModelsAt) < 5*time.Minute && len(s.agyModels) > 0 {
		out := append([]modelOption(nil), s.agyModels...)
		s.modelMu.Unlock()
		return out
	}
	s.modelMu.Unlock()

	qctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(qctx, bin, "models").Output()
	if err != nil {
		return nil
	}
	var models []modelOption
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Fetching") {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		id := strings.TrimSpace(parts[0])
		if id == "" || strings.Contains(id, " ") {
			continue
		}
		label := id
		if len(parts) == 2 && strings.TrimSpace(parts[1]) != "" {
			label = strings.TrimSpace(parts[1])
		}
		models = append(models, modelOption{ID: id, Label: label})
	}
	if len(models) > 0 {
		s.modelMu.Lock()
		s.agyModels = models
		s.agyModelsAt = time.Now()
		s.modelMu.Unlock()
	}
	return models
}

func (s *server) handleMeta(w http.ResponseWriter, r *http.Request) {
	_, hasAgy := s.resolveBinary(s.agyBin)
	_, hasCodex := s.resolveBinary(s.codexBin)

	agyModels := []modelOption{{ID: "", Label: "Default"}}
	if hasAgy {
		if agyBin, ok := s.resolveBinary(s.agyBin); ok {
			agyModels = append(agyModels, s.discoverAgyModels(r.Context(), agyBin)...)
		}
	}
	harnesses := []harnessInfo{
		{ID: "agy", Label: "agy", Available: hasAgy, Models: agyModels},
		{ID: "codex", Label: "codex", Available: hasCodex, Models: codexModels, Efforts: codexEfforts},
	}
	dirs, workspaceGroups := s.sessions.discoverWorkspaces()
	writeJSON(w, http.StatusOK, map[string]any{
		"host":             s.hostName,
		"devices":          s.resolveDevices(),
		"harnesses":        harnesses,
		"roots":            s.sessions.roots(),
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
	pres := s.currentPresence(r.Context())
	managed := s.sessions.list()
	seenAgy := make(map[string]bool)
	for _, sess := range managed {
		sess.Active = s.runs.isActive(sess.ID)
		s.markSessionPresence(sess, pres)
		s.enrichManagedAgyTitle(sess, svcTitles)
		if sess.Harness == "agy" && sess.ExternalID != "" {
			seenAgy[sess.ExternalID] = true
		}
	}
	out := make([]*Session, 0, len(managed)+20)
	out = append(out, managed...)
	for _, dbSess := range listAgySummariesFromBaseWithService(r.Context(), s.agyBaseDir(), 25, svcTitles) {
		if seenAgy[dbSess.ExternalID] {
			continue
		}
		cp := dbSess
		s.markSessionPresence(&cp, pres)
		out = append(out, &cp)
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

func (s *server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Harness    string `json:"harness"`
		Cwd        string `json:"cwd"`
		Model      string `json:"model"`
		Effort     string `json:"effort"`
		Title      string `json:"title"`
		ExternalID string `json:"external_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	if req.ExternalID != "" {
		if existing, ok := s.sessions.findByExternalID(req.Harness, req.ExternalID); ok {
			existing.Active = s.runs.isActive(existing.ID)
			writeJSON(w, http.StatusOK, existing)
			return
		}
	}
	sess, err := s.sessions.create(req.Harness, req.Cwd, req.Model, req.Effort, req.Title, req.ExternalID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, sess)
}

func parseMessageWindowQuery(r *http.Request) (limit int, hasBefore bool, before int, err error) {
	q := r.URL.Query()
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		v, convErr := strconv.Atoi(rawLimit)
		if convErr != nil || v < 0 {
			return 0, false, 0, errors.New("limit must be a non-negative integer")
		}
		limit = v
	}
	if q.Has("before") {
		rawBefore := strings.TrimSpace(q.Get("before"))
		if rawBefore != "" {
			v, convErr := strconv.Atoi(rawBefore)
			if convErr != nil || v < 0 {
				return 0, false, 0, errors.New("before must be a non-negative integer")
			}
			hasBefore = true
			before = v
		}
	}
	return limit, hasBefore, before, nil
}

func (s *server) loadSessionWindow(sess *Session, limit int, hasBefore bool, before int) (messageWindow, error) {
	localWin, err := s.sessions.readHistoryWindow(sess.ID, limit, hasBefore, before)
	if err != nil {
		return messageWindow{}, err
	}
	if sess.Harness == "agy" && sess.ExternalID != "" {
		if agyWin, agyErr := readAgyTranscriptWindowFromBase(s.agyBaseDir(), sess.ExternalID, limit, hasBefore, before); agyErr == nil && agyWin.Total > localWin.Total {
			return agyWin, nil
		}
	}
	return localWin, nil
}

func writeSessionWindow(w http.ResponseWriter, sess any, active bool, activeRun *ActiveRunSnapshot, win messageWindow) {
	if win.Messages == nil {
		win.Messages = []Message{}
	}
	payload := map[string]any{
		"session":        sess,
		"messages":       win.Messages,
		"active":         active,
		"total_messages": win.Total,
		"has_more":       win.HasMore,
		"next_before":    win.NextBefore,
		"window_start":   win.Start,
		"window_end":     win.End,
	}
	if active && activeRun != nil {
		payload["active_run"] = activeRun
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	limit, hasBefore, before, qerr := parseMessageWindowQuery(r)
	if qerr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": qerr.Error()})
		return
	}

	if sess, ok := s.sessions.get(id); ok {
		activeRun := s.runs.snapshot(sess.ID)
		sess.Active = activeRun != nil
		s.markSessionPresence(sess, s.currentPresence(r.Context()))
		s.enrichManagedAgyTitle(sess, s.agyServiceTitles(r.Context()))
		win, err := s.loadSessionWindow(sess, limit, hasBefore, before)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read history"})
			return
		}
		writeSessionWindow(w, sess, sess.Active, activeRun, win)
		return
	}

	if strings.HasPrefix(id, agySessionPrefix) {
		extID := strings.TrimPrefix(id, agySessionPrefix)
		svcTitles := s.agyServiceTitles(r.Context())
		if existing, ok := s.sessions.findByExternalID("agy", extID); ok {
			activeRun := s.runs.snapshot(existing.ID)
			existing.Active = activeRun != nil
			s.markSessionPresence(existing, s.currentPresence(r.Context()))
			s.enrichManagedAgyTitle(existing, svcTitles)
			win, err := s.loadSessionWindow(existing, limit, hasBefore, before)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read history"})
				return
			}
			writeSessionWindow(w, existing, existing.Active, activeRun, win)
			return
		}
		win, err := readAgyTranscriptWindowFromBase(s.agyBaseDir(), extID, limit, hasBefore, before)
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
		s.markSessionPresence(&meta, s.currentPresence(r.Context()))
		writeSessionWindow(w, meta, false, nil, win)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
}

func (s *server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.runs.isActive(id) {
		s.runs.cancel(id)
	}
	if err := s.sessions.delete(id); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete session"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) handleCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cancelled := s.runs.cancel(id)
	writeJSON(w, http.StatusOK, map[string]bool{"cancelled": cancelled})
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
	if isGenericAgyTitle(title) {
		title = resolveAgyTitleWithService(s.agyBaseDir(), extID, "", "", svcTitles)
	}
	if cwd == "" {
		roots := s.sessions.roots()
		if len(roots) == 0 {
			return nil, errors.New("no allowed workspace root for resumed session")
		}
		cwd = roots[0]
	}
	return s.sessions.create("agy", cwd, "", "", title, extID)
}

func (s *server) handleSend(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Text     string   `json:"text"`
		ImageIDs []string `json:"image_ids"`
		Model    string   `json:"model"`
		Effort   string   `json:"effort"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	prompt := strings.TrimSpace(req.Text)
	if prompt == "" && len(req.ImageIDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "message cannot be empty"})
		return
	}
	if len(req.ImageIDs) > 12 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "too many attached images"})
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

	model := sess.Model
	if strings.TrimSpace(req.Model) != "" {
		model = strings.TrimSpace(req.Model)
	}
	effort := sess.Effort
	if strings.TrimSpace(req.Effort) != "" {
		effort = strings.TrimSpace(req.Effort)
	}
	model, effort, err = validateModelAndEffort(sess.Harness, model, effort, sess.Harness == "codex")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	var binName string
	if sess.Harness == "agy" {
		binName = s.agyBin
	} else {
		binName = s.codexBin
	}
	binPath, ok := s.resolveBinary(binName)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": sess.Harness + " binary not found"})
		return
	}

	imagePaths := make([]string, 0, len(req.ImageIDs))
	imageRefs := make([]ImageRef, 0, len(req.ImageIDs))
	for _, imgID := range req.ImageIDs {
		p, err := s.uploads.resolve(imgID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid or missing image upload: " + imgID})
			return
		}
		imagePaths = append(imagePaths, p)
		imageRefs = append(imageRefs, ImageRef{
			ID:   imgID,
			URL:  "/api/uploads/" + imgID,
			Mime: mimeForUploadID(imgID),
		})
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	run, err := s.runs.start(sess.ID, cancelRun)
	if err != nil {
		cancelRun()
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}

	// Update title on first user turn if still generic, and persist model/effort changes.
	if (sess.Title == "New conversation" || sess.Title == untitledSessionTitle || strings.TrimSpace(sess.Title) == "") && prompt != "" {
		title := firstLineTitle(prompt, maxAutoTitleLen)
		if title != "" {
			if updated, err := s.sessions.update(sess.ID, func(cur *Session) {
				cur.Title = title
				if model != "" {
					cur.Model = model
				}
				if effort != "" {
					cur.Effort = effort
				}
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
		s.runs.finish(sess.ID, run)
		cancelRun()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to persist user message"})
		return
	}

	subCh, unsub := run.subscribe()
	defer unsub()

	runReq := RunRequest{
		SessionID:          sess.ID,
		Harness:            sess.Harness,
		Binary:             binPath,
		Cwd:                sess.Cwd,
		Model:              model,
		Effort:             effort,
		ExternalID:         sess.ExternalID,
		Prompt:             prompt,
		ImagePaths:         imagePaths,
		AgySkipPermissions: s.agySkipPermissions,
	}

	// Send initial session meta event immediately before streaming CLI output.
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
		"effort":      sess.Effort,
	})
	_, _ = fmt.Fprintf(w, "event: meta\ndata: %s\n\n", initMeta)
	flusher.Flush()

	go func() {
		defer cancelRun()
		defer s.runs.finish(sess.ID, run)

		var (
			lastErr    string
			savedExtID = sess.ExternalID
			doneEv     *StreamEvent
		)

		executeTurn(runCtx, run, runReq, func(ev StreamEvent) {
			switch ev.Type {
			case "meta":
				if ev.ExternalID != "" && ev.ExternalID != savedExtID {
					savedExtID = ev.ExternalID
					_, _ = s.sessions.update(sess.ID, func(cur *Session) {
						cur.ExternalID = ev.ExternalID
					})
				}
			case "delta", "thinking", "tool", "usage":
				run.recordEvent(ev)
			case "error":
				lastErr = ev.Error
			case "done":
				cp := ev
				doneEv = &cp
				return
			}
			run.emit(ev)
		})

		cancelled := doneEv != nil && doneEv.Cancelled
		finalText, finalThinking, finalTools, finalUsage := run.finalize(cancelled)
		if finalText != "" || finalThinking != "" || len(finalTools) > 0 {
			_ = s.sessions.appendMessage(sess.ID, Message{
				Role:     "assistant",
				Text:     finalText,
				Thinking: finalThinking,
				Tools:    finalTools,
				Usage:    finalUsage,
			})
		}
		if lastErr != "" {
			_ = s.sessions.appendMessage(sess.ID, Message{
				Role: "error",
				Text: lastErr,
			})
		}
		_, _ = s.sessions.update(sess.ID, func(cur *Session) {
			if savedExtID != "" {
				cur.ExternalID = savedExtID
			}
		})
		if doneEv != nil {
			run.emit(*doneEv)
		}
	}()

	copyStream(w, flusher.Flush, subCh, r.Context().Done())
}
