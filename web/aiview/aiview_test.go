package aiview

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServiceSecurityRangeSandboxAndPreview(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "workspace")
	outside := filepath.Join(tmp, "outside")
	blockedDir := filepath.Join(root, "private-state")
	for _, d := range []string{filepath.Join(root, "renders"), outside, blockedDir, filepath.Join(root, ".ssh")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	imgPath := filepath.Join(root, "renders", "shot.png")
	mp4Bytes := []byte("0000ftypisom00001234567890abcdef")
	vidPath := filepath.Join(root, "renders", "reel.mp4")
	htmlPath := filepath.Join(root, "proto.html")
	svgPath := filepath.Join(root, "bad.svg")
	mdPath := filepath.Join(root, "REPORT.md")
	envPath := filepath.Join(root, ".env")
	keyPath := filepath.Join(root, ".ssh", "id_ed25519")
	blockedFile := filepath.Join(blockedDir, "state.json")
	outsideFile := filepath.Join(outside, "escape.png")
	symlinkEscape := filepath.Join(root, "renders", "escape.png")

	for path, data := range map[string][]byte{
		imgPath:     pngBytes,
		vidPath:     mp4Bytes,
		htmlPath:    []byte("<!doctype html><h1>Demo</h1>"),
		svgPath:     []byte("<svg onload=alert(1)></svg>"),
		mdPath:      []byte("# Audit\n\nSee [proto](proto.html)"),
		envPath:     []byte("SECRET=1"),
		keyPath:     []byte("KEY"),
		blockedFile: []byte(`{"token":"x"}`),
		outsideFile: pngBytes,
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideFile, symlinkEscape); err != nil {
		t.Fatal(err)
	}

	svc := New(Policy{
		Roots:   func() []string { return []string{root} },
		Blocked: func() []string { return []string{blockedDir} },
	})

	// 1. Raw image: 200, image/png, sandbox CSP.
	rec := httptest.NewRecorder()
	svc.HandleRaw(rec, httptest.NewRequest(http.MethodGet, "/api/files/raw?path="+url.QueryEscape(imgPath), nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), pngBytes) {
		t.Fatalf("raw image = %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Fatalf("raw CSP = %q", rec.Header().Get("Content-Security-Policy"))
	}

	// 2. Video Range request: 206 Partial Content.
	req := httptest.NewRequest(http.MethodGet, "/api/files/raw?path="+url.QueryEscape(vidPath), nil)
	req.Header.Set("Range", "bytes=0-11")
	rec = httptest.NewRecorder()
	svc.HandleRaw(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != string(mp4Bytes[:12]) || rec.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("video range = %d body=%q ct=%q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}

	// 3. SVG raw forces attachment download (never inline XSS vector);
	// HTML sandbox sets opaque null-origin CSP without allow-same-origin.
	rec = httptest.NewRecorder()
	svc.HandleRaw(rec, httptest.NewRequest(http.MethodGet, "/api/files/raw?path="+url.QueryEscape(svgPath), nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("svg raw must force attachment download: code=%d ct=%q cd=%q", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Content-Disposition"))
	}

	rec = httptest.NewRecorder()
	svc.HandleSandbox(rec, httptest.NewRequest(http.MethodGet, "/api/files/sandbox?path="+url.QueryEscape(htmlPath), nil))
	csp := rec.Header().Get("Content-Security-Policy")
	if rec.Code != http.StatusOK || !strings.Contains(csp, "sandbox allow-scripts") || strings.Contains(csp, "allow-same-origin") {
		t.Fatalf("sandbox = %d csp=%q", rec.Code, csp)
	}

	// 4. Relative Markdown preview and directory listing (excluding symlink escape).
	rec = httptest.NewRecorder()
	svc.HandlePreview(rec, httptest.NewRequest(http.MethodGet, "/api/files/preview?path=proto.html&base="+url.QueryEscape(root), nil))
	var prev PreviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &prev); err != nil || prev.Kind != "html" || prev.SandboxURL == "" {
		t.Fatalf("relative preview = %d %+v err=%v", rec.Code, prev, err)
	}
	rec = httptest.NewRecorder()
	svc.HandlePreview(rec, httptest.NewRequest(http.MethodGet, "/api/files/preview?path="+url.QueryEscape(filepath.Join(root, "renders")), nil))
	var dirPrev PreviewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &dirPrev); err != nil || dirPrev.Kind != "dir" || len(dirPrev.Entries) != 2 {
		t.Fatalf("dir preview = %d %+v err=%v", rec.Code, dirPrev, err)
	}

	// 5. Refusals: secrets, outside root, symlink escape, and blocked dir.
	for _, bad := range []string{envPath, keyPath, outsideFile, symlinkEscape, blockedFile} {
		rec = httptest.NewRecorder()
		svc.HandleRaw(rec, httptest.NewRequest(http.MethodGet, "/api/files/raw?path="+url.QueryEscape(bad), nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("blocked %s status = %d, want 403", bad, rec.Code)
		}
	}

	// 6. Embedded viewer.js ETag + 304.
	rec = httptest.NewRecorder()
	ServeViewerJS(rec, httptest.NewRequest(http.MethodGet, "/viewer.js", nil))
	if rec.Code != http.StatusOK || len(rec.Body.Bytes()) == 0 || rec.Header().Get("ETag") == "" {
		t.Fatalf("viewer.js = %d len=%d etag=%q", rec.Code, rec.Body.Len(), rec.Header().Get("ETag"))
	}
	req304 := httptest.NewRequest(http.MethodGet, "/viewer.js", nil)
	req304.Header.Set("If-None-Match", ViewerJSETag())
	rec = httptest.NewRecorder()
	ServeViewerJS(rec, req304)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("viewer.js 304 = %d, want 304", rec.Code)
	}
}
