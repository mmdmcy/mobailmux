package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"mobailmux/web/aiview"
)

const maxUploadBytes = 20 << 20 // 20 MiB

var uploadIDRe = regexp.MustCompile(`^[0-9a-f]{32}\.(png|jpg|webp|gif|pdf|csv|tsv|txt|md|json|xml|log)$`)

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
	ext, mime, _, ok = aiview.DetectAllowedUpload(head, origName)
	return ext, mime, ok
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

func isImageUpload(pathOrID string) bool { return aiview.IsImageUpload(pathOrID) }

func splitUploadPaths(paths []string) (images, files []string) {
	return aiview.SplitUploadPaths(paths)
}

func mimeForUploadID(id string) string { return aiview.UploadMIMEForExt(id) }

func formatAgyImagePrompt(prompt string, paths []string) string {
	return aiview.FormatAttachmentPrompt(prompt, paths)
}
