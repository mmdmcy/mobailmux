package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

const maxUploadBytes = 20 << 20 // 20 MiB

var (
	uploadIDRe        = regexp.MustCompile(`^[0-9a-f]{32}\.(png|jpg|webp|gif|pdf|csv|tsv|txt|md|json|xml|log)$`)
	allowedImageMimes = map[string]string{
		"image/png":  ".png",
		"image/jpeg": ".jpg",
		"image/webp": ".webp",
		"image/gif":  ".gif",
	}
	allowedTextExts = map[string]string{
		".csv":  "text/csv; charset=utf-8",
		".tsv":  "text/tab-separated-values; charset=utf-8",
		".txt":  "text/plain; charset=utf-8",
		".md":   "text/markdown; charset=utf-8",
		".json": "application/json; charset=utf-8",
		".xml":  "application/xml; charset=utf-8",
		".log":  "text/plain; charset=utf-8",
	}
)

// UploadStore handles validated image and document uploads inside dataDir/uploads.
type UploadStore struct {
	dir string
}

type uploadResult struct {
	ID   string `json:"id"`
	URL  string `json:"url"`
	Name string `json:"name"`
	Mime string `json:"mime"`
	Size int64  `json:"size"`
}

func newUploadStore(dataDir string) (*UploadStore, error) {
	dir := filepath.Join(dataDir, "uploads")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &UploadStore{dir: dir}, nil
}

func (u *UploadStore) resolve(id string) (string, error) {
	if !uploadIDRe.MatchString(id) {
		return "", errors.New("invalid upload id")
	}
	p := filepath.Join(u.dir, id)
	if !pathWithin(p, u.dir) {
		return "", errors.New("invalid upload path")
	}
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return "", os.ErrNotExist
	}
	return p, nil
}

func detectAllowedUpload(head []byte, origName string) (ext, mime string, ok bool) {
	detected := http.DetectContentType(head)
	if imgExt, exists := allowedImageMimes[detected]; exists {
		return imgExt, detected, true
	}
	// PDF magic bytes (%PDF-); allow leading whitespace/BOM if present.
	trimmed := bytes.TrimLeft(head, " \t\r\n")
	if detected == "application/pdf" || bytes.HasPrefix(trimmed, []byte("%PDF-")) {
		return ".pdf", "application/pdf", true
	}
	// Plain text / structured data (CSV, TSV, TXT, MD, JSON, XML, LOG).
	// Reject binary files (NUL bytes) and active web content (HTML/JS/SVG).
	origExt := strings.ToLower(filepath.Ext(origName))
	if textMime, allowed := allowedTextExts[origExt]; allowed {
		if bytes.IndexByte(head, 0) < 0 && utf8.Valid(head) {
			return origExt, textMime, true
		}
		return "", "", false
	}
	if strings.HasPrefix(detected, "text/plain") && origExt == "" && bytes.IndexByte(head, 0) < 0 && utf8.Valid(head) {
		return ".txt", "text/plain; charset=utf-8", true
	}
	return "", "", false
}

func (u *UploadStore) handleUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes+1024*64)

	var (
		src      io.Reader
		origName string
	)
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "upload exceeds 20 MiB limit or is malformed"})
			return
		}
		file, hdr, err := r.FormFile("file")
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing file field"})
			return
		}
		defer file.Close()
		src = file
		origName = filepath.Base(hdr.Filename)
	} else {
		src = r.Body
		origName = filepath.Base(r.Header.Get("X-Filename"))
	}

	head := make([]byte, 512)
	n, err := io.ReadFull(src, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "could not read upload"})
		return
	}
	head = head[:n]
	if len(head) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty upload"})
		return
	}
	ext, mime, ok := detectAllowedUpload(head, origName)
	if !ok {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "supported files: PNG, JPEG, WebP, GIF, PDF, CSV, TSV, TXT, MD, JSON, XML, and LOG"})
		return
	}

	randBytes := make([]byte, 16)
	if _, err := rand.Read(randBytes); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to generate upload id"})
		return
	}
	id := hex.EncodeToString(randBytes) + ext
	dstPath := filepath.Join(u.dir, id)
	tmpPath := dstPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to store upload"})
		return
	}
	written, err := f.Write(head)
	var rest int64
	if err == nil {
		rest, err = io.Copy(f, io.LimitReader(src, maxUploadBytes-int64(written)+1))
	}
	closeErr := f.Close()
	total := int64(written) + rest
	if err != nil || closeErr != nil || total > maxUploadBytes {
		_ = os.Remove(tmpPath)
		if total > maxUploadBytes {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "file exceeds 20 MiB limit"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save upload"})
		return
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to finalize upload"})
		return
	}
	if origName == "" || origName == "." || origName == "/" {
		if isImageUpload(id) {
			origName = "image" + ext
		} else {
			origName = "file" + ext
		}
	}
	writeJSON(w, http.StatusOK, uploadResult{
		ID:   id,
		URL:  "/api/uploads/" + id,
		Name: truncateText(origName, 64),
		Mime: mime,
		Size: total,
	})
}

func (u *UploadStore) handleGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, err := u.resolve(id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "upload not found"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid upload id"})
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	ext := strings.ToLower(filepath.Ext(id))
	switch ext {
	case ".png":
		w.Header().Set("Content-Type", "image/png")
	case ".jpg":
		w.Header().Set("Content-Type", "image/jpeg")
	case ".webp":
		w.Header().Set("Content-Type", "image/webp")
	case ".gif":
		w.Header().Set("Content-Type", "image/gif")
	case ".pdf":
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	case ".csv", ".tsv", ".txt", ".md", ".json", ".xml", ".log":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	}
	http.ServeFile(w, r, p)
}

func isImageUpload(pathOrID string) bool {
	switch strings.ToLower(filepath.Ext(pathOrID)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return true
	default:
		return false
	}
}

func splitUploadPaths(paths []string) (images, files []string) {
	for _, p := range paths {
		if isImageUpload(p) {
			images = append(images, p)
		} else {
			files = append(files, p)
		}
	}
	return images, files
}

func mimeForUploadID(id string) string {
	switch strings.ToLower(filepath.Ext(id)) {
	case ".png":
		return "image/png"
	case ".jpg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".pdf":
		return "application/pdf"
	case ".csv":
		return "text/csv"
	case ".tsv":
		return "text/tab-separated-values"
	case ".txt", ".log":
		return "text/plain"
	case ".md":
		return "text/markdown"
	case ".json":
		return "application/json"
	case ".xml":
		return "application/xml"
	default:
		return "application/octet-stream"
	}
}

func formatAgyImagePrompt(prompt string, paths []string) string {
	if len(paths) == 0 {
		return prompt
	}
	images, docs := splitUploadPaths(paths)
	var b strings.Builder
	b.WriteString(strings.TrimSpace(prompt))
	if len(images) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("Attached image file(s) — inspect using read_file:\n")
		for _, p := range images {
			fmt.Fprintf(&b, "- %s\n", p)
		}
	}
	if len(docs) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("Attached document/file(s) — inspect using read_file:\n")
		for _, p := range docs {
			fmt.Fprintf(&b, "- %s\n", p)
		}
	}
	return b.String()
}
