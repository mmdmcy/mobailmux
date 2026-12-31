package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFileEndpointsSecurityAndPreview(t *testing.T) {
	srv, ts, tok, rootDir, outsideDir := newTestServer(t, "nonexistent-agy", "nonexistent-codex")
	srv.disableDefaultAgentFileRoots = true

	extraRoot := filepath.Join(t.TempDir(), "reports")
	if err := os.MkdirAll(extraRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	srv.fileRoots = []string{extraRoot}

	// Create sample files inside rootDir and extraRoot.
	mediaDir := filepath.Join(rootDir, "renders")
	if err := os.MkdirAll(mediaDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")
	imgPath := filepath.Join(mediaDir, "shot.png")
	if err := os.WriteFile(imgPath, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	mp4Bytes := []byte("0000ftypisom00001234567890abcdef")
	vidPath := filepath.Join(mediaDir, "reel.mp4")
	if err := os.WriteFile(vidPath, mp4Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	htmlPath := filepath.Join(extraRoot, "proto.html")
	htmlContent := "<!doctype html><html><body><h1>Demo</h1><script>window.x=1</script></body></html>"
	if err := os.WriteFile(htmlPath, []byte(htmlContent), 0o600); err != nil {
		t.Fatal(err)
	}
	mdPath := filepath.Join(extraRoot, "REPORT.md")
	if err := os.WriteFile(mdPath, []byte("# Audit\n\nSee [proto](proto.html)"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create restricted/secret files inside allowed root & outside root.
	envPath := filepath.Join(rootDir, ".env")
	if err := os.WriteFile(envPath, []byte("SECRET=123"), 0o600); err != nil {
		t.Fatal(err)
	}
	sshDir := filepath.Join(rootDir, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(sshDir, "id_ed25519")
	if err := os.WriteFile(keyPath, []byte("PRIVATE KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "escape.png")
	if err := os.WriteFile(outsideFile, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkEscape := filepath.Join(mediaDir, "escape-link.png")
	if err := os.Symlink(outsideFile, symlinkEscape); err != nil {
		t.Fatal(err)
	}

	doAuthGet := func(rawURL string, extraHeaders map[string]string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. Unauthenticated request must be rejected.
	resp, err := http.Get(ts.URL + "/api/files/raw?path=" + url.QueryEscape(imgPath))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/files/raw status = %d, want 401", resp.StatusCode)
	}

	// 2. Allowed image served inline with sandbox CSP & nosniff.
	resp = doAuthGet("/api/files/raw?path="+url.QueryEscape(imgPath), nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("image raw status = %d, want 200", resp.StatusCode)
	}
	if !bytes.Equal(body, pngBytes) {
		t.Fatalf("image bytes mismatch")
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("image Content-Type = %q, want image/png", ct)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); csp != "default-src 'none'; sandbox" {
		t.Fatalf("image CSP = %q, want sandbox", csp)
	}

	// 3. Video Range request (required by iOS Safari) must bypass gzip and return 206.
	resp = doAuthGet("/api/files/raw?path="+url.QueryEscape(vidPath), map[string]string{
		"Range":           "bytes=0-11",
		"Accept-Encoding": "gzip",
	})
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("video range status = %d, want 206", resp.StatusCode)
	}
	if string(body) != string(mp4Bytes[:12]) {
		t.Fatalf("video range body = %q, want %q", string(body), string(mp4Bytes[:12]))
	}
	if ce := resp.Header.Get("Content-Encoding"); ce != "" {
		t.Fatalf("video range must not be gzip-encoded, got %q", ce)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "video/mp4" {
		t.Fatalf("video Content-Type = %q, want video/mp4", ct)
	}

	// 4. HTML raw forces download; HTML sandbox sets opaque null-origin sandbox CSP.
	resp = doAuthGet("/api/files/raw?path="+url.QueryEscape(htmlPath), nil)
	resp.Body.Close()
	if cd := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") {
		t.Fatalf("html raw Content-Disposition = %q, want attachment", cd)
	}
	resp = doAuthGet("/api/files/sandbox?path="+url.QueryEscape(htmlPath), nil)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("html sandbox status = %d, want 200", resp.StatusCode)
	}
	if string(body) != htmlContent {
		t.Fatalf("html sandbox body mismatch")
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "sandbox allow-scripts") || strings.Contains(csp, "allow-same-origin") {
		t.Fatalf("html sandbox CSP must isolate origin without allow-same-origin, got %q", csp)
	}
	if xfo := resp.Header.Get("X-Frame-Options"); xfo != "SAMEORIGIN" {
		t.Fatalf("html sandbox X-Frame-Options = %q, want SAMEORIGIN", xfo)
	}

	// 5. Markdown preview + relative base resolution + directory listing.
	resp = doAuthGet("/api/files/preview?path="+url.QueryEscape(mdPath), nil)
	var mdPrev filePreviewResponse
	if err := json.NewDecoder(resp.Body).Decode(&mdPrev); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if mdPrev.Kind != "markdown" || !strings.Contains(mdPrev.Text, "# Audit") {
		t.Fatalf("unexpected md preview: %+v", mdPrev)
	}
	resp = doAuthGet("/api/files/preview?path=proto.html&base="+url.QueryEscape(extraRoot), nil)
	var relPrev filePreviewResponse
	if err := json.NewDecoder(resp.Body).Decode(&relPrev); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if relPrev.Kind != "html" || relPrev.SandboxURL == "" {
		t.Fatalf("unexpected relative preview: %+v", relPrev)
	}

	resp = doAuthGet("/api/files/preview?path="+url.QueryEscape(mediaDir), nil)
	var dirPrev filePreviewResponse
	if err := json.NewDecoder(resp.Body).Decode(&dirPrev); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if dirPrev.Kind != "dir" || len(dirPrev.Entries) != 2 {
		t.Fatalf("dir preview entries = %d (want 2, excluding symlink escape), got %+v", len(dirPrev.Entries), dirPrev.Entries)
	}

	// 6. Secrets, outside root, symlink escapes, and dataDir must all be forbidden (403).
	for _, blocked := range []string{envPath, keyPath, outsideFile, symlinkEscape, srv.sessions.dataDir} {
		resp = doAuthGet("/api/files/raw?path="+url.QueryEscape(blocked), nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("blocked path %s status = %d, want 403", blocked, resp.StatusCode)
		}
	}
}

func TestFileViewerBrowser(t *testing.T) {
	if os.Getenv("MBX_BROWSER_TEST") != "1" {
		t.Skip("opt-in Chromium test")
	}
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	agy := writeScript(t, tmp, "mock-agy", `[ "$1" = models ] && exit 0`)
	codex := writeScript(t, tmp, "mock-codex", mockCatalog)
	srv, ts, tok, rootDir, _ := newTestServer(t, agy, codex)
	srv.disableDefaultAgentFileRoots = true
	defer func() {
		srv.runs.cancelAll()
		srv.turnWG.Wait()
	}()

	rendersDir := filepath.Join(rootDir, "renders")
	if err := os.MkdirAll(rendersDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Valid 1x1 PNG so Chromium reports naturalWidth > 0.
	validPNG, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	img1 := filepath.Join(rendersDir, "shot.png")
	img2 := filepath.Join(rendersDir, "second.png")
	if err := os.WriteFile(img1, validPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(img2, validPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	// Minimal valid 16x16 WebM video (decodes in Chromium without proprietary codecs)
	// and valid faststart MP4; also verifies <video playsinline preload="metadata">.
	validMP4, err := base64.StdEncoding.DecodeString("AAAAIGZ0eXBpc29tAAACAGlzb21pc28yYXZjMW1wNDEAAANdbW9vdgAAAGxtdmhkAAAAAAAAAAAAAAAAAAAD6AAAAHgAAQAAAQAAAAAAAAAAAAAAAAEAAAAAAAAAAAAAAAAAAAABAAAAAAAAAAAAAAAAAABAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAgAAAod0cmFrAAAAXHRraGQAAAADAAAAAAAAAAAAAAABAAAAAAAAAHgAAAAAAAAAAAAAAAAAAAAAAAEAAAAAAAAAAAAAAAAAAAABAAAAAAAAAAAAAAAAAABAAAAAABAAAAAQAAAAAAAkZWR0cwAAABxlbHN0AAAAAAAAAAEAAAB4AAAEAAABAAAAAAH/bWRpYQAAACBtZGhkAAAAAAAAAAAAAAAAAAAyAAAABgBVxAAAAAAALWhkbHIAAAAAAAAAAHZpZGUAAAAAAAAAAAAAAABWaWRlb0hhbmRsZXIAAAABqm1pbmYAAAAUdm1oZAAAAAEAAAAAAAAAAAAAACRkaW5mAAAAHGRyZWYAAAAAAAAAAQAAAAx1cmwgAAAAAQAAAWpzdGJsAAAAvnN0c2QAAAAAAAAAAQAAAK5hdmMxAAAAAAAAAAEAAAAAAAAAAAAAAAAAAAAAABAAEABIAAAASAAAAAAAAAABFUxhdmM2MC4zMS4xMDIgbGlieDI2NAAAAAAAAAAAAAAAGP//AAAANGF2Y0MBZAAK/+EAF2dkAAqs2V7ARAAAAwAEAAADAMg8SJZYAQAGaOvjyyLA/fj4AAAAABBwYXNwAAAAAQAAAAEAAAAUYnRydAAAAAAAAL7iAAC+4gAAABhzdHRzAAAAAAAAAAEAAAADAAACAAAAABRzdHNzAAAAAAAAAAEAAAABAAAAKGN0dHMAAAAAAAAAAwAAAAEAAAQAAAAAAQAABgAAAAABAAACAAAAABxzdHNjAAAAAAAAAAEAAAABAAAAAwAAAAEAAAAgc3RzegAAAAAAAAAAAAAAAwAAAsUAAAAMAAAADAAAABRzdGNvAAAAAAAAAAEAAAONAAAAYnVkdGEAAABabWV0YQAAAAAAAAAhaGRscgAAAAAAAAAAbWRpcmFwcGwAAAAAAAAAAAAAAAAtaWxzdAAAACWpdG9vAAAAHWRhdGEAAAABAAAAAExhdmY2MC4xNi4xMDAAAAAIZnJlZQAAAuVtZGF0AAACrgYF//+q3EXpvebZSLeWLNgg2SPu73gyNjQgLSBjb3JlIDE2NCByMzEwOCAzMWUxOWY5IC0gSC4yNjQvTVBFRy00IEFWQyBjb2RlYyAtIENvcHlsZWZ0IDIwMDMtMjAyMyAtIGh0dHA6Ly93d3cudmlkZW9sYW4ub3JnL3gyNjQuaHRtbCAtIG9wdGlvbnM6IGNhYmFjPTEgcmVmPTMgZGVibG9jaz0xOjA6MCBhbmFseXNlPTB4MzoweDExMyBtZT1oZXggc3VibWU9NyBwc3k9MSBwc3lfcmQ9MS4wMDowLjAwIG1peGVkX3JlZj0xIG1lX3JhbmdlPTE2IGNocm9tYV9tZT0xIHRyZWxsaXM9MSA4eDhkY3Q9MSBjcW09MCBkZWFkem9uZT0yMSwxMSBmYXN0X3Bza2lwPTEgY2hyb21hX3FwX29mZnNldD0tMiB0aHJlYWRzPTEgbG9va2FoZWFkX3RocmVhZHM9MSBzbGljZWRfdGhyZWFkcz0wIG5yPTAgZGVjaW1hdGU9MSBpbnRlcmxhY2VkPTAgYmx1cmF5X2NvbXBhdD0wIGNvbnN0cmFpbmVkX2ludHJhPTAgYmZyYW1lcz0zIGJfcHlyYW1pZD0yIGJfYWRhcHQ9MSBiX2JpYXM9MCBkaXJlY3Q9MSB3ZWlnaHRiPTEgb3Blbl9nb3A9MCB3ZWlnaHRwPTIga2V5aW50PTI1MCBrZXlpbnRfbWluPTI1IHNjZW5lY3V0PTQwIGludHJhX3JlZnJlc2g9MCByY19sb29rYWhlYWQ9NDAgcmM9Y3JmIG1idHJlZT0xIGNyZj0yMy4wIHFjb21wPTAuNjAgcXBtaW49MCBxcG1heD02OSBxcHN0ZXA9NCBpcF9yYXRpbz0xLjQwIGFxPTE6MS4wMACAAAAAD2WIhAAz//727L4FNhTIwQAAAAhBmiJsQr/+wAAAAAgBnkF5Cv/EgQ==")
	if err != nil {
		t.Fatal(err)
	}
	vidPath := filepath.Join(rendersDir, "reel.mp4")
	if err := os.WriteFile(vidPath, validMP4, 0o600); err != nil {
		t.Fatal(err)
	}
	htmlPath := filepath.Join(rootDir, "proto.html")
	if err := os.WriteFile(htmlPath, []byte("<!doctype html><html><body><h1>Demo</h1><script>window.__demoRan=true;</script></body></html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	mdPath := filepath.Join(rootDir, "REPORT.md")
	if err := os.WriteFile(mdPath, []byte("# Audit\n\nOpen [proto](proto.html) or ![Shot](renders/shot.png)"), 0o600); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(rootDir, ".env")
	if err := os.WriteFile(envPath, []byte("SECRET=123\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sess, err := srv.sessions.create("codex", rootDir, "", "", "Visual test", "")
	if err != nil {
		t.Fatal(err)
	}
	msgText := fmt.Sprintf(
		"Visual outputs:\n- [Shot](file://%s)\n- [Second](file://%s)\n- [Reel](file://%s)\n- [Prototype](file://%s)\n- [REPORT.md](file://%s)\n- [Env](file://%s)\n",
		img1, img2, vidPath, htmlPath, mdPath, envPath,
	)
	if err := srv.sessions.appendMessage(sess.ID, Message{Role: "assistant", Text: msgText}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "testdata/file_viewer.cjs", ts.URL, sess.ID)
	cmd.Stdin = strings.NewReader(tok)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("browser: %v\n%s", err, out)
	}
}
