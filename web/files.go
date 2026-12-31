package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxFilePreviewBytes = 512 << 10 // 512 KiB for text/Markdown previews
	maxHTMLSandboxBytes = 4 << 20   // 4 MiB cap for sandboxed HTML preview
	maxDirPreviewItems  = 500
)

var (
	errFileInvalid   = errors.New("invalid file path")
	errFileForbidden = errors.New("file path is outside allowed roots or restricted")

	fileSecretBaseRe = regexp.MustCompile(`(?i)^(?:\.env(?:\..+)?|web\.token|oidc\.env(?:\..+)?|bridge-token|id_(?:rsa|dsa|ecdsa|ed25519)(?:_sk)?|credentials(?:\.[^.]+)?|secrets?\.(?:env|json|toml|ya?ml|txt)|wg\d*\.conf|master\.key|shadow|gshadow|\.netrc|\.npmrc|\.pypirc|private-paths\.txt)$`)
	fileSecretExtRe  = regexp.MustCompile(`(?i)\.(?:key|p12|pfx|jks|keystore|ppk|kdbx|age)$`)
	fileSecretPemRe  = regexp.MustCompile(`(?i)(?:key|priv)[\w.-]*\.pem$`)
	fileSecretSegRe  = regexp.MustCompile(`(?i)(?:^|/)(?:supersecret|\.ssh|\.gnupg|\.password-store|\.aws|\.kube|\.docker|\.git|bridge-state)(?:/|$)`)
)

var inlineSafeMIMEs = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
	".avif": "image/avif",
	".svg":  "image/svg+xml",
	".mp4":  "video/mp4",
	".m4v":  "video/mp4",
	".webm": "video/webm",
	".mov":  "video/quicktime",
	".mp3":  "audio/mpeg",
	".wav":  "audio/wav",
	".m4a":  "audio/mp4",
	".ogg":  "audio/ogg",
	".pdf":  "application/pdf",
}

func isSecretFilePath(p string) bool {
	if p == "" {
		return false
	}
	slashed := filepath.ToSlash(filepath.Clean(p))
	if fileSecretSegRe.MatchString(slashed) {
		return true
	}
	base := filepath.Base(p)
	return fileSecretBaseRe.MatchString(base) || fileSecretExtRe.MatchString(base) || fileSecretPemRe.MatchString(base)
}

func classifyFileKind(ext string, isDir bool) string {
	if isDir {
		return "dir"
	}
	switch strings.ToLower(ext) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".avif", ".svg":
		return "image"
	case ".mp4", ".m4v", ".webm", ".mov":
		return "video"
	case ".mp3", ".wav", ".m4a", ".ogg":
		return "audio"
	case ".pdf":
		return "pdf"
	case ".html", ".htm":
		return "html"
	case ".md", ".markdown":
		return "markdown"
	case ".txt", ".log", ".json", ".jsonl", ".yaml", ".yml", ".toml", ".csv", ".tsv", ".xml", ".ini", ".conf",
		".go", ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx", ".css", ".scss", ".py", ".rb", ".rs", ".c", ".h", ".cpp",
		".hpp", ".java", ".kt", ".swift", ".sh", ".bash", ".zsh", ".fish", ".sql", ".diff", ".patch", ".Makefile", ".dockerfile":
		return "text"
	default:
		return "binary"
	}
}

func isKnownTextBase(name string) bool {
	switch strings.ToLower(name) {
	case "makefile", "dockerfile", "license", "readme", "changelog", "caddyfile", "procfile", "justfile":
		return true
	}
	return false
}

func fileRawURL(absPath string, download bool) string {
	u := "/api/files/raw?path=" + url.QueryEscape(absPath)
	if download {
		u += "&download=1"
	}
	return u
}

func fileSandboxURL(absPath string) string {
	return "/api/files/sandbox?path=" + url.QueryEscape(absPath)
}

func cleanContentFilename(name string) string {
	name = filepath.Base(name)
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' {
			return '_'
		}
		return r
	}, name)
	if name == "" || name == "." || name == "/" {
		return "download"
	}
	return name
}

func normalizeDirRoots(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, r := range raw {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		abs, err := filepath.Abs(r)
		if err != nil {
			continue
		}
		abs = filepath.Clean(abs)
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			abs = filepath.Clean(resolved)
		}
		if _, ok := seen[abs]; ok {
			continue
		}
		seen[abs] = struct{}{}
		out = append(out, abs)
	}
	return out
}

func (s *server) allowedFileRoots() []string {
	var raw []string
	if s.sessions != nil {
		raw = append(raw, s.sessions.roots()...)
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
	return normalizeDirRoots(raw)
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
	return normalizeDirRoots(raw)
}

func (s *server) resolveLocalFile(rawPath, baseDir string) (string, os.FileInfo, error) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" || strings.ContainsRune(rawPath, 0) {
		return "", nil, errFileInvalid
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
		return "", nil, errFileInvalid
	}

	candidate := rawPath
	if !filepath.IsAbs(candidate) {
		baseDir = strings.TrimSpace(baseDir)
		if baseDir == "" || !filepath.IsAbs(baseDir) || strings.ContainsRune(baseDir, 0) {
			return "", nil, errFileInvalid
		}
		candidate = filepath.Join(baseDir, candidate)
	}
	cleaned := filepath.Clean(candidate)
	if isSecretFilePath(cleaned) {
		return "", nil, errFileForbidden
	}

	realPath, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil, os.ErrNotExist
		}
		return "", nil, err
	}
	realPath = filepath.Clean(realPath)
	if isSecretFilePath(realPath) {
		return "", nil, errFileForbidden
	}

	for _, blocked := range s.blockedFilePaths() {
		if pathWithin(realPath, blocked) {
			return "", nil, errFileForbidden
		}
	}

	allowed := false
	for _, root := range s.allowedFileRoots() {
		if pathWithin(realPath, root) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", nil, errFileForbidden
	}

	info, err := os.Stat(realPath)
	if err != nil {
		return "", nil, err
	}
	return realPath, info, nil
}

func writeFileResolveErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errFileInvalid):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid file path"})
	case errors.Is(err, errFileForbidden):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "file is outside allowed roots or restricted"})
	case errors.Is(err, os.ErrNotExist):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read file"})
	}
}

func (s *server) handleFileRaw(w http.ResponseWriter, r *http.Request) {
	realPath, info, err := s.resolveLocalFile(r.URL.Query().Get("path"), r.URL.Query().Get("base"))
	if err != nil {
		writeFileResolveErr(w, err)
		return
	}
	if info.IsDir() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is a directory"})
		return
	}

	f, err := os.Open(realPath)
	if err != nil {
		writeFileResolveErr(w, err)
		return
	}
	defer f.Close()

	ext := strings.ToLower(filepath.Ext(realPath))
	base := cleanContentFilename(filepath.Base(realPath))
	forceDownload := r.URL.Query().Get("download") == "1"

	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, max-age=60")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("X-Frame-Options", "DENY")

	if ct, ok := inlineSafeMIMEs[ext]; ok && !forceDownload {
		h.Set("Content-Type", ct)
		h.Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", base))
	} else {
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", base))
	}

	http.ServeContent(w, r, base, info.ModTime(), f)
}

func (s *server) handleFileSandbox(w http.ResponseWriter, r *http.Request) {
	realPath, info, err := s.resolveLocalFile(r.URL.Query().Get("path"), r.URL.Query().Get("base"))
	if err != nil {
		writeFileResolveErr(w, err)
		return
	}
	if info.IsDir() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is a directory"})
		return
	}
	ext := strings.ToLower(filepath.Ext(realPath))
	if ext != ".html" && ext != ".htm" {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "sandbox preview supports HTML files only"})
		return
	}
	if info.Size() > maxHTMLSandboxBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "HTML file exceeds 4 MiB sandbox preview limit"})
		return
	}
	data, err := os.ReadFile(realPath)
	if err != nil {
		writeFileResolveErr(w, err)
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Frame-Options", "SAMEORIGIN")
	// Opaque null-origin sandbox: allows standalone inline styles/scripts while
	// preventing any access to mbx-web cookies, storage, DOM, or network endpoints.
	h.Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; style-src 'unsafe-inline' data:; script-src 'unsafe-inline'; img-src data: blob:; font-src data:; media-src data: blob:; frame-ancestors 'self'")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

type filePreviewEntry struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Kind        string `json:"kind"`
	Size        int64  `json:"size"`
	ModTime     string `json:"mod_time"`
	RawURL      string `json:"raw_url,omitempty"`
	DownloadURL string `json:"download_url,omitempty"`
	SandboxURL  string `json:"sandbox_url,omitempty"`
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
	Text        string             `json:"text,omitempty"`
	Truncated   bool               `json:"truncated,omitempty"`
	Entries     []filePreviewEntry `json:"entries,omitempty"`
}

func (s *server) canAccessDir(dir string) bool {
	if dir == "" {
		return false
	}
	_, info, err := s.resolveLocalFile(dir, "")
	return err == nil && info.IsDir()
}

func (s *server) handleFilePreview(w http.ResponseWriter, r *http.Request) {
	realPath, info, err := s.resolveLocalFile(r.URL.Query().Get("path"), r.URL.Query().Get("base"))
	if err != nil {
		writeFileResolveErr(w, err)
		return
	}

	parent := filepath.Dir(realPath)
	parentAllowed := ""
	if parent != realPath && s.canAccessDir(parent) {
		parentAllowed = parent
	}

	if info.IsDir() {
		dirEntries, err := os.ReadDir(realPath)
		if err != nil {
			writeFileResolveErr(w, err)
			return
		}
		entries := make([]filePreviewEntry, 0, len(dirEntries))
		truncated := false
		for _, de := range dirEntries {
			name := de.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			childPath := filepath.Join(realPath, name)
			resolvedChild, st, err := s.resolveLocalFile(childPath, "")
			if err != nil {
				continue
			}
			ext := strings.ToLower(filepath.Ext(resolvedChild))
			kind := classifyFileKind(ext, st.IsDir())
			if kind == "binary" && !st.IsDir() && isKnownTextBase(name) {
				kind = "text"
			}
			item := filePreviewEntry{
				Name:    name,
				Path:    resolvedChild,
				Kind:    kind,
				Size:    st.Size(),
				ModTime: st.ModTime().UTC().Format(time.RFC3339),
			}
			if !st.IsDir() {
				item.RawURL = fileRawURL(resolvedChild, false)
				item.DownloadURL = fileRawURL(resolvedChild, true)
				if kind == "html" {
					item.SandboxURL = fileSandboxURL(resolvedChild)
				}
			}
			entries = append(entries, item)
		}
		sort.Slice(entries, func(i, j int) bool {
			rank := func(k string) int {
				switch k {
				case "dir":
					return 0
				case "image", "video":
					return 1
				default:
					return 2
				}
			}
			ri, rj := rank(entries[i].Kind), rank(entries[j].Kind)
			if ri != rj {
				return ri < rj
			}
			return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
		})
		if len(entries) > maxDirPreviewItems {
			entries = entries[:maxDirPreviewItems]
			truncated = true
		}

		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, filePreviewResponse{
			Path:      realPath,
			Dir:       realPath,
			Parent:    parentAllowed,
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
	kind := classifyFileKind(ext, false)
	if kind == "binary" && isKnownTextBase(filepath.Base(realPath)) {
		kind = "text"
	}

	resp := filePreviewResponse{
		Path:        realPath,
		Dir:         filepath.Dir(realPath),
		Parent:      parentAllowed,
		Name:        filepath.Base(realPath),
		Kind:        kind,
		Ext:         ext,
		Size:        info.Size(),
		ModTime:     info.ModTime().UTC().Format(time.RFC3339),
		RawURL:      fileRawURL(realPath, false),
		DownloadURL: fileRawURL(realPath, true),
	}
	if kind == "html" {
		resp.SandboxURL = fileSandboxURL(realPath)
	}

	if kind == "markdown" || kind == "text" {
		f, err := os.Open(realPath)
		if err != nil {
			writeFileResolveErr(w, err)
			return
		}
		defer f.Close()
		buf, err := io.ReadAll(io.LimitReader(f, maxFilePreviewBytes+1))
		if err != nil {
			writeFileResolveErr(w, err)
			return
		}
		if len(buf) > maxFilePreviewBytes {
			buf = buf[:maxFilePreviewBytes]
			resp.Truncated = true
		}
		if bytes.IndexByte(buf, 0) >= 0 || !utf8.Valid(buf) {
			// Guard against misnamed binary files.
			resp.Kind = "binary"
			resp.Truncated = false
		} else {
			resp.Text = string(buf)
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}
