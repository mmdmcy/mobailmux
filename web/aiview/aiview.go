package aiview

import (
	"bytes"
	"encoding/json"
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
	DefaultMaxPreviewBytes     = 512 << 10 // 512 KiB for text/Markdown previews
	DefaultMaxSandboxHTMLBytes = 4 << 20   // 4 MiB cap for sandboxed HTML preview
	DefaultMaxDirEntries       = 500
)

var (
	ErrInvalidPath = errors.New("invalid file path")
	ErrForbidden   = errors.New("file path is outside allowed roots or restricted")

	secretBaseRe = regexp.MustCompile(`(?i)^(?:\.env(?:\..+)?|web\.token|oidc\.env(?:\..+)?|bridge-token|id_(?:rsa|dsa|ecdsa|ed25519)(?:_sk)?|credentials(?:\.[^.]+)?|secrets?\.(?:env|json|toml|ya?ml|txt)|wg\d*\.conf|master\.key|shadow|gshadow|\.netrc|\.npmrc|\.pypirc|private-paths\.txt)$`)
	secretExtRe  = regexp.MustCompile(`(?i)\.(?:key|p12|pfx|jks|keystore|ppk|kdbx|age)$`)
	secretPemRe  = regexp.MustCompile(`(?i)(?:key|priv)[\w.-]*\.pem$`)
	secretSegRe  = regexp.MustCompile(`(?i)(?:^|/)(?:supersecret|\.ssh|\.gnupg|\.password-store|\.aws|\.kube|\.docker|\.git|bridge-state)(?:/|$)`)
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

// Policy configures root containment and preview caps for a Service.
type Policy struct {
	Roots               func() []string
	Blocked             func() []string
	RawURLPrefix        string // defaults to "/api/files/raw"
	SandboxURLPrefix    string // defaults to "/api/files/sandbox"
	MaxPreviewBytes     int64
	MaxSandboxHTMLBytes int64
	MaxDirEntries       int
}

// Service resolves and serves local files safely under Policy.
type Service struct {
	policy Policy
}

// New constructs a Service with safe defaults filled in.
func New(policy Policy) *Service {
	if policy.RawURLPrefix == "" {
		policy.RawURLPrefix = "/api/files/raw"
	}
	if policy.SandboxURLPrefix == "" {
		policy.SandboxURLPrefix = "/api/files/sandbox"
	}
	if policy.MaxPreviewBytes <= 0 {
		policy.MaxPreviewBytes = DefaultMaxPreviewBytes
	}
	if policy.MaxSandboxHTMLBytes <= 0 {
		policy.MaxSandboxHTMLBytes = DefaultMaxSandboxHTMLBytes
	}
	if policy.MaxDirEntries <= 0 {
		policy.MaxDirEntries = DefaultMaxDirEntries
	}
	return &Service{policy: policy}
}

// IsSecretPath reports whether p looks like a credential, key, or secret folder.
func IsSecretPath(p string) bool {
	if p == "" {
		return false
	}
	slashed := filepath.ToSlash(filepath.Clean(p))
	if secretSegRe.MatchString(slashed) {
		return true
	}
	base := filepath.Base(p)
	return secretBaseRe.MatchString(base) || secretExtRe.MatchString(base) || secretPemRe.MatchString(base)
}

// PathWithin reports whether target equals root or resides strictly beneath it.
func PathWithin(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// NormalizeRoots converts paths to deduplicated absolute symlink-resolved paths.
func NormalizeRoots(raw []string) []string {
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

func IsImageExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".avif", ".svg":
		return true
	}
	return false
}

func IsVideoExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".mp4", ".m4v", ".webm", ".mov":
		return true
	}
	return false
}

func IsAudioExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".mp3", ".wav", ".m4a", ".ogg":
		return true
	}
	return false
}

func IsHTMLExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".html", ".htm":
		return true
	}
	return false
}

func IsTextExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".md", ".markdown", ".txt", ".log", ".json", ".jsonl", ".yaml", ".yml", ".toml", ".csv", ".tsv", ".xml", ".ini", ".conf",
		".go", ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx", ".css", ".scss", ".py", ".rb", ".rs", ".c", ".h", ".cpp",
		".hpp", ".java", ".kt", ".swift", ".sh", ".bash", ".zsh", ".fish", ".sql", ".diff", ".patch", ".dockerfile":
		return true
	}
	return false
}

func IsKnownTextBase(name string) bool {
	switch strings.ToLower(name) {
	case "makefile", "dockerfile", "license", "readme", "changelog", "caddyfile", "procfile", "justfile":
		return true
	}
	return false
}

func InlineMIME(ext string) (string, bool) {
	ct, ok := inlineSafeMIMEs[strings.ToLower(ext)]
	return ct, ok
}

func ClassifyKind(ext string, isDir bool) string {
	if isDir {
		return "dir"
	}
	low := strings.ToLower(ext)
	switch {
	case IsImageExt(low):
		return "image"
	case IsVideoExt(low):
		return "video"
	case IsAudioExt(low):
		return "audio"
	case low == ".pdf":
		return "pdf"
	case IsHTMLExt(low):
		return "html"
	case low == ".md" || low == ".markdown":
		return "markdown"
	case IsTextExt(low):
		return "text"
	default:
		return "binary"
	}
}

func CleanFilename(name string) string {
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

func FormatBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	case n < 1024*1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	default:
		return fmt.Sprintf("%.2f GB", float64(n)/(1024*1024*1024))
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeResolveErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidPath):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid file path"})
	case errors.Is(err, ErrForbidden):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "file is outside allowed roots or restricted"})
	case errors.Is(err, os.ErrNotExist):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "file not found"})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read file"})
	}
}

func (s *Service) rawURL(absPath string, download bool) string {
	u := s.policy.RawURLPrefix + "?path=" + url.QueryEscape(absPath)
	if download {
		u += "&download=1"
	}
	return u
}

func (s *Service) sandboxURL(absPath string) string {
	return s.policy.SandboxURLPrefix + "?path=" + url.QueryEscape(absPath)
}

// Resolve maps rawPath (with optional baseDir for relative paths) to a verified
// real path inside policy.Roots, rejecting secrets and policy.Blocked paths.
func (s *Service) Resolve(rawPath, baseDir string) (string, os.FileInfo, error) {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" || strings.ContainsRune(rawPath, 0) {
		return "", nil, ErrInvalidPath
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
		return "", nil, ErrInvalidPath
	}

	candidate := rawPath
	if !filepath.IsAbs(candidate) {
		baseDir = strings.TrimSpace(baseDir)
		if baseDir == "" || !filepath.IsAbs(baseDir) || strings.ContainsRune(baseDir, 0) {
			return "", nil, ErrInvalidPath
		}
		candidate = filepath.Join(baseDir, candidate)
	}
	cleaned := filepath.Clean(candidate)
	if IsSecretPath(cleaned) {
		return "", nil, ErrForbidden
	}

	realPath, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil, os.ErrNotExist
		}
		return "", nil, err
	}
	realPath = filepath.Clean(realPath)
	if IsSecretPath(realPath) {
		return "", nil, ErrForbidden
	}

	if s.policy.Blocked != nil {
		for _, blocked := range NormalizeRoots(s.policy.Blocked()) {
			if PathWithin(realPath, blocked) {
				return "", nil, ErrForbidden
			}
		}
	}

	allowed := false
	if s.policy.Roots != nil {
		for _, root := range NormalizeRoots(s.policy.Roots()) {
			if PathWithin(realPath, root) {
				allowed = true
				break
			}
		}
	}
	if !allowed {
		return "", nil, ErrForbidden
	}

	info, err := os.Stat(realPath)
	if err != nil {
		return "", nil, err
	}
	return realPath, info, nil
}

// ServeRawFile serves an already-authorized file with Range support, nosniff,
// sandbox CSP, and inline-safe MIME allowlisting.
func ServeRawFile(w http.ResponseWriter, r *http.Request, realPath string, info os.FileInfo, forceDownload bool) {
	f, err := os.Open(realPath)
	if err != nil {
		writeResolveErr(w, err)
		return
	}
	defer f.Close()

	ext := strings.ToLower(filepath.Ext(realPath))
	base := CleanFilename(filepath.Base(realPath))

	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, max-age=60")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("X-Frame-Options", "DENY")

	if ct, ok := InlineMIME(ext); ok && !forceDownload {
		h.Set("Content-Type", ct)
		h.Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", base))
	} else {
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", base))
	}

	http.ServeContent(w, r, base, info.ModTime(), f)
}

// ServeSandboxHTML serves an already-authorized HTML file inside an opaque
// null-origin sandbox so inline styles/scripts work without accessing cookies or APIs.
func ServeSandboxHTML(w http.ResponseWriter, realPath string, info os.FileInfo, maxBytes int64) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxSandboxHTMLBytes
	}
	if !IsHTMLExt(filepath.Ext(realPath)) {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "sandbox preview supports HTML files only"})
		return
	}
	if info.Size() > maxBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "HTML file exceeds sandbox preview limit"})
		return
	}
	data, err := os.ReadFile(realPath)
	if err != nil {
		writeResolveErr(w, err)
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Frame-Options", "SAMEORIGIN")
	h.Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; style-src 'unsafe-inline' data:; script-src 'unsafe-inline'; img-src data: blob:; font-src data:; media-src data: blob:; frame-ancestors 'self'")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// HandleRaw resolves ?path= (and optional ?base=) and serves raw bytes with Range support.
func (s *Service) HandleRaw(w http.ResponseWriter, r *http.Request) {
	realPath, info, err := s.Resolve(r.URL.Query().Get("path"), r.URL.Query().Get("base"))
	if err != nil {
		writeResolveErr(w, err)
		return
	}
	if info.IsDir() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is a directory"})
		return
	}
	ServeRawFile(w, r, realPath, info, r.URL.Query().Get("download") == "1")
}

// HandleSandbox resolves ?path= (and optional ?base=) and serves sandboxed HTML.
func (s *Service) HandleSandbox(w http.ResponseWriter, r *http.Request) {
	realPath, info, err := s.Resolve(r.URL.Query().Get("path"), r.URL.Query().Get("base"))
	if err != nil {
		writeResolveErr(w, err)
		return
	}
	if info.IsDir() {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is a directory"})
		return
	}
	ServeSandboxHTML(w, realPath, info, s.policy.MaxSandboxHTMLBytes)
}

type PreviewEntry struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Kind        string `json:"kind"`
	Size        int64  `json:"size"`
	ModTime     string `json:"mod_time"`
	RawURL      string `json:"raw_url,omitempty"`
	DownloadURL string `json:"download_url,omitempty"`
	SandboxURL  string `json:"sandbox_url,omitempty"`
}

type PreviewResponse struct {
	Path        string         `json:"path"`
	Dir         string         `json:"dir"`
	Parent      string         `json:"parent,omitempty"`
	Name        string         `json:"name"`
	Kind        string         `json:"kind"`
	Ext         string         `json:"ext,omitempty"`
	Size        int64          `json:"size"`
	ModTime     string         `json:"mod_time"`
	RawURL      string         `json:"raw_url,omitempty"`
	DownloadURL string         `json:"download_url,omitempty"`
	SandboxURL  string         `json:"sandbox_url,omitempty"`
	Text        string         `json:"text,omitempty"`
	Truncated   bool           `json:"truncated,omitempty"`
	Entries     []PreviewEntry `json:"entries,omitempty"`
}

func (s *Service) canAccessDir(dir string) bool {
	if dir == "" {
		return false
	}
	_, info, err := s.Resolve(dir, "")
	return err == nil && info.IsDir()
}

// HandlePreview resolves ?path= (and optional ?base=) and returns JSON metadata,
// directory listings, or capped UTF-8 text/Markdown content.
func (s *Service) HandlePreview(w http.ResponseWriter, r *http.Request) {
	realPath, info, err := s.Resolve(r.URL.Query().Get("path"), r.URL.Query().Get("base"))
	if err != nil {
		writeResolveErr(w, err)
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
			writeResolveErr(w, err)
			return
		}
		entries := make([]PreviewEntry, 0, len(dirEntries))
		truncated := false
		for _, de := range dirEntries {
			name := de.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			childPath := filepath.Join(realPath, name)
			resolvedChild, st, err := s.Resolve(childPath, "")
			if err != nil {
				continue
			}
			ext := strings.ToLower(filepath.Ext(resolvedChild))
			kind := ClassifyKind(ext, st.IsDir())
			if kind == "binary" && !st.IsDir() && IsKnownTextBase(name) {
				kind = "text"
			}
			item := PreviewEntry{
				Name:    name,
				Path:    resolvedChild,
				Kind:    kind,
				Size:    st.Size(),
				ModTime: st.ModTime().UTC().Format(time.RFC3339),
			}
			if !st.IsDir() {
				item.RawURL = s.rawURL(resolvedChild, false)
				item.DownloadURL = s.rawURL(resolvedChild, true)
				if kind == "html" {
					item.SandboxURL = s.sandboxURL(resolvedChild)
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
		if len(entries) > s.policy.MaxDirEntries {
			entries = entries[:s.policy.MaxDirEntries]
			truncated = true
		}

		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, PreviewResponse{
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
	kind := ClassifyKind(ext, false)
	if kind == "binary" && IsKnownTextBase(filepath.Base(realPath)) {
		kind = "text"
	}

	resp := PreviewResponse{
		Path:        realPath,
		Dir:         filepath.Dir(realPath),
		Parent:      parentAllowed,
		Name:        filepath.Base(realPath),
		Kind:        kind,
		Ext:         ext,
		Size:        info.Size(),
		ModTime:     info.ModTime().UTC().Format(time.RFC3339),
		RawURL:      s.rawURL(realPath, false),
		DownloadURL: s.rawURL(realPath, true),
	}
	if kind == "html" {
		resp.SandboxURL = s.sandboxURL(realPath)
	}

	if kind == "markdown" || kind == "text" {
		f, err := os.Open(realPath)
		if err != nil {
			writeResolveErr(w, err)
			return
		}
		defer f.Close()
		buf, err := io.ReadAll(io.LimitReader(f, s.policy.MaxPreviewBytes+1))
		if err != nil {
			writeResolveErr(w, err)
			return
		}
		if int64(len(buf)) > s.policy.MaxPreviewBytes {
			buf = buf[:s.policy.MaxPreviewBytes]
			resp.Truncated = true
		}
		if bytes.IndexByte(buf, 0) >= 0 || !utf8.Valid(buf) {
			resp.Kind = "binary"
			resp.Truncated = false
		} else {
			resp.Text = string(buf)
		}
	}

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}
