package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"mobailmux/web/aiview"
)

const (
	htmlPreviewKeyTag = "mbx-web-html-preview-v1"
	htmlPreviewTTL    = 4 * time.Hour
)

type filePreviewEntry struct {
	aiview.PreviewEntry
	PreviewURL string `json:"preview_url,omitempty"`
}

type filePreviewResponse struct {
	Path        string             `json:"path"`
	Dir         string             `json:"dir"`
	Parent      string             `json:"parent,omitempty"`
	Name        string             `json:"name"`
	Kind        string             `json:"kind"`
	Ext         string             `json:"ext,omitempty"`
	Size        int64              `json:"size"`
	ModTime     string             `json:"mod_time"`
	RawURL      string             `json:"raw_url,omitempty"`
	DownloadURL string             `json:"download_url,omitempty"`
	SandboxURL  string             `json:"sandbox_url,omitempty"`
	PreviewURL  string             `json:"preview_url,omitempty"`
	Text        string             `json:"text,omitempty"`
	Truncated   bool               `json:"truncated,omitempty"`
	Entries     []filePreviewEntry `json:"entries,omitempty"`
}

var previewAssetMIMEs = map[string]string{
	".css":      "text/css; charset=utf-8",
	".js":       "text/javascript; charset=utf-8",
	".mjs":      "text/javascript; charset=utf-8",
	".cjs":      "text/plain; charset=utf-8",
	".json":     "application/json; charset=utf-8",
	".svg":      "image/svg+xml",
	".woff2":    "font/woff2",
	".woff":     "font/woff",
	".ttf":      "font/ttf",
	".otf":      "font/otf",
	".wasm":     "application/wasm",
	".ico":      "image/x-icon",
	".txt":      "text/plain; charset=utf-8",
	".md":       "text/plain; charset=utf-8",
	".markdown": "text/plain; charset=utf-8",
	".yml":      "text/plain; charset=utf-8",
	".yaml":     "text/plain; charset=utf-8",
	".toml":     "text/plain; charset=utf-8",
	".ini":      "text/plain; charset=utf-8",
	".conf":     "text/plain; charset=utf-8",
	".log":      "text/plain; charset=utf-8",
	".sh":       "text/plain; charset=utf-8",
	".go":       "text/plain; charset=utf-8",
	".py":       "text/plain; charset=utf-8",
	".ts":       "text/plain; charset=utf-8",
	".tsx":      "text/plain; charset=utf-8",
	".jsx":      "text/plain; charset=utf-8",
	".sql":      "text/plain; charset=utf-8",
	".diff":     "text/plain; charset=utf-8",
	".patch":    "text/plain; charset=utf-8",
	".csv":      "text/csv; charset=utf-8",
	".xml":      "application/xml; charset=utf-8",
}

func (s *server) allowedFileRoots() []string {
	var raw []string
	if s.sessions != nil {
		raw = append(raw, s.sessions.roots()...)
		raw = append(raw, s.sessions.shortcutPaths()...)
		if fb := s.sessions.worktreeFallbackRoot(); fb != "" {
			if st, err := os.Stat(fb); err == nil && st.IsDir() {
				raw = append(raw, fb)
			}
		}
	}
	raw = append(raw, s.fileRoots...)
	// Automatically allow Antigravity artifact/scratch output directory for agy sessions.
	if s.agyBase != "" {
		raw = append(raw, filepath.Join(s.agyBase, "brain"))
	} else if !s.disableDefaultAgentFileRoots {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			brainDir := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
			if st, err := os.Stat(brainDir); err == nil && st.IsDir() {
				raw = append(raw, brainDir)
			}
		}
	}
	return aiview.NormalizeRoots(raw)
}

func (s *server) blockedFilePaths() []string {
	var raw []string
	raw = append(raw, s.fileBlocked...)
	if s.sessions != nil && s.sessions.dataDir != "" {
		raw = append(raw, s.sessions.dataDir)
	}
	if s.uploads != nil && s.uploads.dir != "" {
		raw = append(raw, s.uploads.dir)
	}
	return aiview.NormalizeRoots(raw)
}

func (s *server) fileService() *aiview.Service {
	return aiview.New(aiview.Policy{
		Roots:   s.allowedFileRoots,
		Blocked: s.blockedFilePaths,
	})
}

func parseRawFilePath(rawPath, baseDir string) (string, error) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" || strings.ContainsRune(rawPath, 0) {
		return "", aiview.ErrInvalidPath
	}
	if strings.HasPrefix(strings.ToLower(rawPath), "file://") {
		rawPath = rawPath[len("file://"):]
		if decoded, err := url.PathUnescape(rawPath); err == nil {
			rawPath = decoded
		}
	}
	if idx := strings.IndexByte(rawPath, '#'); idx >= 0 {
		rawPath = rawPath[:idx]
	}
	if rawPath == "" {
		return "", aiview.ErrInvalidPath
	}
	candidate := rawPath
	if !filepath.IsAbs(candidate) {
		baseDir = strings.TrimSpace(baseDir)
		if baseDir == "" || !filepath.IsAbs(baseDir) || strings.ContainsRune(baseDir, 0) {
			return "", aiview.ErrInvalidPath
		}
		candidate = filepath.Join(baseDir, candidate)
	}
	return filepath.Clean(candidate), nil
}

// resolveUploadTarget allows authenticated read-only access via /api/files/raw
// and /api/files/preview to validated user-uploaded files inside s.uploads.dir
// (and listing only those validated files in s.uploads.dir) while keeping
// dataDir, non-upload files, .tmp files, and symlink escapes strictly blocked.
func (s *server) resolveUploadTarget(rawPath, baseDir string) (string, os.FileInfo, bool, bool) {
	if s.uploads == nil || s.uploads.dir == "" {
		return "", nil, false, false
	}
	cleaned, err := parseRawFilePath(rawPath, baseDir)
	if err != nil {
		return "", nil, false, false
	}
	uploadsRoot := filepath.Clean(s.uploads.dir)
	if resolved, err := filepath.EvalSymlinks(uploadsRoot); err == nil {
		uploadsRoot = filepath.Clean(resolved)
	}
	realPath, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", nil, false, false
	}
	realPath = filepath.Clean(realPath)
	if realPath == uploadsRoot {
		st, err := os.Stat(realPath)
		if err != nil || !st.IsDir() {
			return "", nil, false, false
		}
		return realPath, st, true, true
	}
	if filepath.Dir(realPath) != uploadsRoot {
		return "", nil, false, false
	}
	if !uploadIDRe.MatchString(filepath.Base(realPath)) {
		return "", nil, false, false
	}
	st, err := os.Stat(realPath)
	if err != nil || !st.Mode().IsRegular() {
		return "", nil, false, false
	}
	return realPath, st, false, true
}

func uploadRawURL(absPath string, download bool) string {
	u := "/api/files/raw?path=" + url.QueryEscape(absPath)
	if download {
		u += "&download=1"
	}
	return u
}

func (s *server) serveUploadPreview(w http.ResponseWriter, realPath string, info os.FileInfo, isDir bool) {
	if isDir {
		dirEntries, err := os.ReadDir(realPath)
		if err != nil {
			writeFileResolveErr(w, err)
			return
		}
		type uploadItem struct {
			entry   filePreviewEntry
			modTime time.Time
		}
		items := make([]uploadItem, 0, len(dirEntries))
		for _, de := range dirEntries {
			name := de.Name()
			if !uploadIDRe.MatchString(name) {
				continue
			}
			childReal, st, childIsDir, ok := s.resolveUploadTarget(filepath.Join(realPath, name), "")
			if !ok || childIsDir {
				continue
			}
			ext := strings.ToLower(filepath.Ext(childReal))
			items = append(items, uploadItem{
				modTime: st.ModTime(),
				entry: filePreviewEntry{
					PreviewEntry: aiview.PreviewEntry{
						Name:        name,
						Path:        childReal,
						Kind:        aiview.ClassifyKind(ext, false),
						Size:        st.Size(),
						ModTime:     st.ModTime().UTC().Format(time.RFC3339),
						RawURL:      uploadRawURL(childReal, false),
						DownloadURL: uploadRawURL(childReal, true),
					},
				},
			})
		}
		sort.Slice(items, func(i, j int) bool {
			if !items[i].modTime.Equal(items[j].modTime) {
				return items[i].modTime.After(items[j].modTime)
			}
			return items[i].entry.Name < items[j].entry.Name
		})
		truncated := false
		if len(items) > aiview.DefaultMaxDirEntries {
			items = items[:aiview.DefaultMaxDirEntries]
			truncated = true
		}
		entries := make([]filePreviewEntry, len(items))
		for i, it := range items {
			entries[i] = it.entry
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, filePreviewResponse{
			Path:      realPath,
			Dir:       realPath,
			Parent:    "",
			Name:      filepath.Base(realPath),
			Kind:      "dir",
			Size:      info.Size(),
			ModTime:   info.ModTime().UTC().Format(time.RFC3339),
			Entries:   entries,
			Truncated: truncated,
		})
		return
	}

	ext := strings.ToLower(filepath.Ext(realPath))
	kind := aiview.ClassifyKind(ext, false)
	out := filePreviewResponse{
		Path:        realPath,
		Dir:         filepath.Dir(realPath),
		Parent:      filepath.Dir(realPath),
		Name:        filepath.Base(realPath),
		Kind:        kind,
		Ext:         ext,
		Size:        info.Size(),
		ModTime:     info.ModTime().UTC().Format(time.RFC3339),
		RawURL:      uploadRawURL(realPath, false),
		DownloadURL: uploadRawURL(realPath, true),
	}
	if kind == "markdown" || kind == "text" {
		f, err := os.Open(realPath)
		if err != nil {
			writeFileResolveErr(w, err)
			return
		}
		defer f.Close()
		buf, err := io.ReadAll(io.LimitReader(f, aiview.DefaultMaxPreviewBytes+1))
		if err != nil {
			writeFileResolveErr(w, err)
			return
		}
		if int64(len(buf)) > aiview.DefaultMaxPreviewBytes {
			buf = buf[:aiview.DefaultMaxPreviewBytes]
			out.Truncated = true
		}
		if bytes.IndexByte(buf, 0) >= 0 || !utf8.Valid(buf) {
			out.Kind = "binary"
			out.Truncated = false
		} else {
			out.Text = string(buf)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

func (s *server) handleFileRaw(w http.ResponseWriter, r *http.Request) {
	if realPath, info, isDir, ok := s.resolveUploadTarget(r.URL.Query().Get("path"), r.URL.Query().Get("base")); ok {
		if isDir {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is a directory"})
			return
		}
		aiview.ServeRawFile(w, r, realPath, info, r.URL.Query().Get("download") == "1")
		return
	}
	s.fileService().HandleRaw(w, r)
}

func (s *server) handleFileSandbox(w http.ResponseWriter, r *http.Request) {
	s.fileService().HandleSandbox(w, r)
}

// previewScopeRoot narrows an authorized file's preview token to its enclosing
// project/repository directory (nearest .git ancestor or first folder inside
// the matched allowed root) so sibling repositories stay unreachable.
func (s *server) previewScopeRoot(realPath string) (string, bool) {
	roots := s.allowedFileRoots()
	bestRoot := ""
	for _, r := range roots {
		if aiview.PathWithin(realPath, r) && len(r) > len(bestRoot) {
			bestRoot = r
		}
	}
	if bestRoot == "" {
		return "", false
	}

	dir := filepath.Dir(realPath)
	if !aiview.PathWithin(dir, bestRoot) {
		dir = bestRoot
	}
	for cur := dir; aiview.PathWithin(cur, bestRoot); {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur, true
		}
		if cur == bestRoot {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}

	rel, err := filepath.Rel(bestRoot, realPath)
	if err != nil || rel == "." {
		return bestRoot, true
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) >= 2 && parts[0] != "" && parts[0] != "." && parts[0] != ".." {
		candidate := filepath.Join(bestRoot, parts[0])
		if st, err := os.Stat(candidate); err == nil && st.IsDir() {
			return candidate, true
		}
	}
	return bestRoot, true
}

func (s *server) mintHTMLPreviewToken(scopeRoot string, expiresAt time.Time) string {
	if s.auth == nil || scopeRoot == "" {
		return ""
	}
	payload := fmt.Sprintf("%d|%s", expiresAt.Unix(), scopeRoot)
	payloadB64 := base64.RawURLEncoding.EncodeToString([]byte(payload))
	mac := hmac.New(sha256.New, s.auth.deriveKey(htmlPreviewKeyTag))
	mac.Write([]byte(payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payloadB64 + "." + sigB64
}

func (s *server) verifyHTMLPreviewToken(token string, now time.Time) (string, error) {
	if s.auth == nil {
		return "", aiview.ErrForbidden
	}
	payloadB64, sigB64, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || payloadB64 == "" || sigB64 == "" || strings.ContainsRune(sigB64, '.') {
		return "", aiview.ErrForbidden
	}
	mac := hmac.New(sha256.New, s.auth.deriveKey(htmlPreviewKeyTag))
	mac.Write([]byte(payloadB64))
	wantSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if len(sigB64) != len(wantSig) || subtle.ConstantTimeCompare([]byte(sigB64), []byte(wantSig)) != 1 {
		return "", aiview.ErrForbidden
	}
	rawPayload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return "", aiview.ErrForbidden
	}
	expStr, scopeRoot, ok := strings.Cut(string(rawPayload), "|")
	if !ok || expStr == "" || scopeRoot == "" || !filepath.IsAbs(scopeRoot) {
		return "", aiview.ErrForbidden
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || now.Unix() >= exp {
		return "", aiview.ErrForbidden
	}
	scopeRoot = filepath.Clean(scopeRoot)
	if resolved, err := filepath.EvalSymlinks(scopeRoot); err == nil {
		scopeRoot = filepath.Clean(resolved)
	}
	if aiview.IsSecretPath(scopeRoot) {
		return "", aiview.ErrForbidden
	}
	for _, blocked := range s.blockedFilePaths() {
		if aiview.PathWithin(scopeRoot, blocked) {
			return "", aiview.ErrForbidden
		}
	}
	allowed := false
	for _, root := range s.allowedFileRoots() {
		if aiview.PathWithin(scopeRoot, root) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", aiview.ErrForbidden
	}
	return scopeRoot, nil
}

func (s *server) htmlPreviewURL(realPath string) string {
	scopeRoot, ok := s.previewScopeRoot(realPath)
	if !ok {
		return ""
	}
	rel, err := filepath.Rel(scopeRoot, realPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	token := s.mintHTMLPreviewToken(scopeRoot, time.Now().Add(htmlPreviewTTL))
	if token == "" {
		return ""
	}
	segs := strings.Split(filepath.ToSlash(rel), "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return "/p/" + token + "/" + strings.Join(segs, "/")
}

type previewCaptureWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func (c *previewCaptureWriter) Header() http.Header {
	if c.header == nil {
		c.header = make(http.Header)
	}
	return c.header
}

func (c *previewCaptureWriter) WriteHeader(code int) {
	c.status = code
}

func (c *previewCaptureWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.buf.Write(p)
}

func (s *server) handleFilePreview(w http.ResponseWriter, r *http.Request) {
	if realPath, info, isDir, ok := s.resolveUploadTarget(r.URL.Query().Get("path"), r.URL.Query().Get("base")); ok {
		s.serveUploadPreview(w, realPath, info, isDir)
		return
	}
	capW := &previewCaptureWriter{}
	s.fileService().HandlePreview(capW, r)
	if capW.status == 0 {
		capW.status = http.StatusOK
	}
	if capW.status != http.StatusOK {
		for k, vals := range capW.header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(capW.status)
		_, _ = w.Write(capW.buf.Bytes())
		return
	}

	var base aiview.PreviewResponse
	if err := json.Unmarshal(capW.buf.Bytes(), &base); err != nil {
		for k, vals := range capW.header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(capW.status)
		_, _ = w.Write(capW.buf.Bytes())
		return
	}

	out := filePreviewResponse{
		Path:        base.Path,
		Dir:         base.Dir,
		Parent:      base.Parent,
		Name:        base.Name,
		Kind:        base.Kind,
		Ext:         base.Ext,
		Size:        base.Size,
		ModTime:     base.ModTime,
		RawURL:      base.RawURL,
		DownloadURL: base.DownloadURL,
		SandboxURL:  base.SandboxURL,
		Text:        base.Text,
		Truncated:   base.Truncated,
	}
	if base.Kind == "html" && base.Path != "" {
		out.PreviewURL = s.htmlPreviewURL(base.Path)
	}
	if len(base.Entries) > 0 {
		out.Entries = make([]filePreviewEntry, len(base.Entries))
		for i, e := range base.Entries {
			item := filePreviewEntry{PreviewEntry: e}
			if e.Kind == "html" && e.Path != "" {
				item.PreviewURL = s.htmlPreviewURL(e.Path)
			}
			out.Entries[i] = item
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// handleFileOpen redirects an authenticated user straight to a scoped,
// sandboxed multi-asset preview URL so HTML files open cleanly in a new tab.
func (s *server) handleFileOpen(w http.ResponseWriter, r *http.Request) {
	realPath, info, err := s.fileService().Resolve(r.URL.Query().Get("path"), r.URL.Query().Get("base"))
	if err != nil {
		writeFileResolveErr(w, err)
		return
	}
	if info.IsDir() || !aiview.IsHTMLExt(filepath.Ext(realPath)) {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "browser preview supports HTML files only"})
		return
	}
	previewURL := s.htmlPreviewURL(realPath)
	if previewURL == "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "file is outside allowed roots or restricted"})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, previewURL, http.StatusSeeOther)
}

func previewSitePrefix(r *http.Request, token string) string {
	scheme := "http"
	if isSecureRequest(r) {
		scheme = "https"
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return ""
	}
	return scheme + "://" + host + "/p/" + token + "/"
}

func previewContentType(ext string) (string, bool) {
	low := strings.ToLower(ext)
	if ct, ok := aiview.InlineMIME(low); ok {
		return ct, true
	}
	ct, ok := previewAssetMIMEs[low]
	return ct, ok
}

func writeFileResolveErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, aiview.ErrInvalidPath):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid file path"})
	case errors.Is(err, aiview.ErrForbidden):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "file is outside allowed roots or restricted"})
	case errors.Is(err, os.ErrNotExist):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read file"})
	}
}

// handleFilePreviewSite serves HTML and relative local assets under a short-lived
// HMAC-scoped /p/{token}/{rel...} URL. HTML documents run in an opaque null-origin
// sandbox with CSP locked to that single /p/{token}/ prefix so pages cannot read
// session cookies, call /api/*, reach the public internet, or escape their project root.
func (s *server) handleFilePreviewSite(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	scopeRoot, err := s.verifyHTMLPreviewToken(token, time.Now())
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "preview link is invalid or expired"})
		return
	}
	if r.Method == http.MethodOptions {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Authorization, Range, Accept, Content-Type")
		h.Set("Access-Control-Max-Age", "300")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	rawRel := strings.TrimPrefix(r.PathValue("rel"), "/")
	if rawRel == "" {
		rawRel = "index.html"
	}
	if strings.ContainsRune(rawRel, 0) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid file path"})
		return
	}
	cleanRel := filepath.Clean(filepath.FromSlash(rawRel))
	if filepath.IsAbs(cleanRel) || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "file is outside preview root"})
		return
	}

	svc := s.fileService()
	realPath, info, err := svc.Resolve(cleanRel, scopeRoot)
	if err != nil {
		writeFileResolveErr(w, err)
		return
	}
	if !aiview.PathWithin(realPath, scopeRoot) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "file is outside preview root"})
		return
	}
	if info.IsDir() {
		idxPath, idxInfo, idxErr := svc.Resolve(filepath.Join(cleanRel, "index.html"), scopeRoot)
		if idxErr != nil || idxInfo.IsDir() || !aiview.PathWithin(idxPath, scopeRoot) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
			return
		}
		realPath, info = idxPath, idxInfo
	}

	ext := strings.ToLower(filepath.Ext(realPath))
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "SAMEORIGIN")

	if aiview.IsHTMLExt(ext) {
		if info.Size() > aiview.DefaultMaxSandboxHTMLBytes {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "HTML file exceeds preview size limit"})
			return
		}
		data, err := os.ReadFile(realPath)
		if err != nil {
			writeFileResolveErr(w, err)
			return
		}
		prefix := previewSitePrefix(r, token)
		srcList := ""
		if prefix != "" {
			srcList = " " + prefix
		}
		baseURI := "'none'"
		if prefix != "" {
			baseURI = prefix
		}
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "private, no-store")
		h.Set("Content-Security-Policy",
			"sandbox allow-scripts allow-forms allow-popups; "+
				"default-src 'none'; "+
				"base-uri "+baseURI+"; "+
				"style-src 'unsafe-inline' data:"+srcList+"; "+
				"script-src 'unsafe-inline' 'wasm-unsafe-eval'"+srcList+"; "+
				"img-src data: blob:"+srcList+"; "+
				"font-src data:"+srcList+"; "+
				"media-src data: blob:"+srcList+"; "+
				"connect-src data: blob:"+srcList+"; "+
				"frame-src"+srcList+"; "+
				"frame-ancestors 'self'")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
		return
	}

	f, err := os.Open(realPath)
	if err != nil {
		writeFileResolveErr(w, err)
		return
	}
	defer f.Close()

	base := aiview.CleanFilename(filepath.Base(realPath))
	h.Set("Cache-Control", "private, max-age=60")
	// Opaque null-origin sandboxed HTML sends Origin: null for @font-face and fetch().
	// Token-scoped paths never read cookies, so ACAO: * enables local asset loads safely.
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")

	if ct, ok := previewContentType(ext); ok {
		h.Set("Content-Type", ct)
		h.Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", base))
	} else {
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", base))
	}

	http.ServeContent(w, r, base, info.ModTime(), f)
}
