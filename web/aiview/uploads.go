package aiview

import (
	"bytes"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	safeUploadNameRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

	allowedUploadImageMimes = map[string]string{
		"image/png":  ".png",
		"image/jpeg": ".jpg",
		"image/webp": ".webp",
		"image/gif":  ".gif",
	}

	allowedUploadTextExts = map[string]string{
		".csv":  "text/csv; charset=utf-8",
		".tsv":  "text/tab-separated-values; charset=utf-8",
		".txt":  "text/plain; charset=utf-8",
		".md":   "text/markdown; charset=utf-8",
		".json": "application/json; charset=utf-8",
		".xml":  "application/xml; charset=utf-8",
		".log":  "text/plain; charset=utf-8",
	}
)

// IsImageUpload reports whether nameOrPath has a safe raster image upload extension.
func IsImageUpload(nameOrPath string) bool {
	switch strings.ToLower(filepath.Ext(nameOrPath)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return true
	default:
		return false
	}
}

// UploadMIMEForExt returns the canonical safe Content-Type for an uploaded file extension.
func UploadMIMEForExt(nameOrPath string) string {
	switch strings.ToLower(filepath.Ext(nameOrPath)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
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

// SanitizeUploadName reduces a client filename to a safe basename with fallbackExt.
func SanitizeUploadName(raw, fallbackExt string) string {
	base := strings.TrimSpace(filepath.Base(raw))
	ext := strings.ToLower(filepath.Ext(base))
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	stem = strings.Trim(safeUploadNameRe.ReplaceAllString(stem, "-"), "-._")
	if stem == "" {
		stem = "file"
	}
	if len(stem) > 48 {
		stem = stem[:48]
	}
	if ext == "" {
		ext = strings.ToLower(strings.TrimSpace(fallbackExt))
	}
	return stem + ext
}

// validUTF8Head checks UTF-8 validity on a possibly truncated prefix (ignoring
// up to 3 trailing incomplete continuation bytes when head was capped at 512 B).
func validUTF8Head(head []byte) bool {
	if bytes.IndexByte(head, 0) >= 0 {
		return false
	}
	if utf8.Valid(head) {
		return true
	}
	// If head looks like a fixed-size read prefix (e.g. 512 B), trim up to 3
	// trailing incomplete UTF-8 start/continuation bytes before rejecting.
	if len(head) >= 512 {
		for trim := 1; trim <= 3 && trim < len(head); trim++ {
			if utf8.Valid(head[:len(head)-trim]) {
				return true
			}
		}
	}
	return false
}

// DetectAllowedUpload validates an uploaded file's leading bytes and original
// filename against the safe allowlist: raster images (JPEG/PNG/WebP/GIF), PDF,
// and UTF-8 structured/plain text (CSV/TSV/TXT/MD/JSON/XML/LOG). Rejects SVG,
// HTML, NUL-byte binaries, and arbitrary unknown extensions.
func DetectAllowedUpload(head []byte, origName string) (ext, mime string, isImage bool, ok bool) {
	if len(head) == 0 {
		return "", "", false, false
	}
	cleanName := strings.TrimSpace(origName)
	if cleanName == "." || cleanName == "/" || cleanName == ".." {
		cleanName = ""
	}
	origExt := strings.ToLower(filepath.Ext(cleanName))
	if origExt == "." {
		origExt = ""
	}
	detected := http.DetectContentType(head)

	switch origExt {
	case ".jpg", ".jpeg":
		if detected != "image/jpeg" {
			return "", "", false, false
		}
		return ".jpg", "image/jpeg", true, true
	case ".png":
		if detected != "image/png" {
			return "", "", false, false
		}
		return ".png", "image/png", true, true
	case ".webp":
		if detected != "image/webp" {
			return "", "", false, false
		}
		return ".webp", "image/webp", true, true
	case ".gif":
		if detected != "image/gif" {
			return "", "", false, false
		}
		return ".gif", "image/gif", true, true
	case ".pdf":
		trimmed := bytes.TrimLeft(head, " \t\r\n")
		if detected != "application/pdf" && !bytes.HasPrefix(trimmed, []byte("%PDF-")) {
			return "", "", false, false
		}
		return ".pdf", "application/pdf", false, true
	case ".csv", ".tsv", ".txt", ".md", ".json", ".xml", ".log":
		if !validUTF8Head(head) {
			return "", "", false, false
		}
		return origExt, allowedUploadTextExts[origExt], false, true
	case "":
		// Allow extensionless camera/clipboard uploads only when magic bytes
		// match a safe raster image, PDF, or plain UTF-8 text.
		if imgExt, exists := allowedUploadImageMimes[detected]; exists {
			return imgExt, detected, true, true
		}
		trimmed := bytes.TrimLeft(head, " \t\r\n")
		if detected == "application/pdf" || bytes.HasPrefix(trimmed, []byte("%PDF-")) {
			return ".pdf", "application/pdf", false, true
		}
		if strings.HasPrefix(detected, "text/plain") && validUTF8Head(head) {
			return ".txt", "text/plain; charset=utf-8", false, true
		}
		return "", "", false, false
	default:
		return "", "", false, false
	}
}

// SplitUploadPaths partitions uploaded file paths into raster images and documents.
func SplitUploadPaths(paths []string) (images, docs []string) {
	for _, p := range paths {
		if IsImageUpload(p) {
			images = append(images, p)
		} else {
			docs = append(docs, p)
		}
	}
	return images, docs
}

// FormatAttachmentPrompt appends canonical attachment inspection sections for
// local CLI harnesses (agy/codex/grok) to a user prompt.
func FormatAttachmentPrompt(prompt string, paths []string) string {
	if len(paths) == 0 {
		return prompt
	}
	images, docs := SplitUploadPaths(paths)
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
