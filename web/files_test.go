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

	// 7. Validated user-uploaded files inside uploads/ are previewable via /api/files/raw
	// and /api/files/preview (so assistant replies referencing uploaded images/files render
	// inline and in the lightbox), while non-upload files, symlinks, dataDir, and HTML
	// sandboxes stay strictly forbidden.
	upImg := filepath.Join(srv.uploads.dir, "0123456789abcdef0123456789abcdef.png")
	upMD := filepath.Join(srv.uploads.dir, "fedcba9876543210fedcba9876543210.md")
	upTmp := filepath.Join(srv.uploads.dir, "0123456789abcdef0123456789abcdef.png.tmp")
	upNonID := filepath.Join(srv.uploads.dir, "notes.txt")
	upSymOutside := filepath.Join(srv.uploads.dir, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.png")
	upSymDataDir := filepath.Join(srv.uploads.dir, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.json")
	if err := os.WriteFile(upImg, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upMD, []byte("# Uploaded note\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upTmp, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upNonID, []byte("not an upload id"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, upSymOutside); err != nil {
		t.Fatal(err)
	}
	dataFile := filepath.Join(srv.sessions.dataDir, "sessions.json")
	if err := os.WriteFile(dataFile, []byte(`{"secret":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dataFile, upSymDataDir); err != nil {
		t.Fatal(err)
	}

	// Unauthenticated upload raw request must still return 401.
	resp, err = http.Get(ts.URL + "/api/files/raw?path=" + url.QueryEscape(upImg))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated upload /api/files/raw status = %d, want 401", resp.StatusCode)
	}

	// Valid uploaded image renders inline and supports file:// + download=1.
	resp = doAuthGet("/api/files/raw?path="+url.QueryEscape(upImg), nil)
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, pngBytes) {
		t.Fatalf("upload image raw status=%d len=%d", resp.StatusCode, len(body))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("upload image Content-Type = %q, want image/png", ct)
	}
	resp = doAuthGet("/api/files/raw?path="+url.QueryEscape("file://"+upImg)+"&download=1", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment;") {
		t.Fatalf("upload download status=%d cd=%q", resp.StatusCode, resp.Header.Get("Content-Disposition"))
	}

	// Valid uploaded Markdown previews cleanly; uploads directory lists ONLY validated upload IDs and hides parent (dataDir).
	resp = doAuthGet("/api/files/preview?path="+url.QueryEscape(upMD), nil)
	var upMDPrev filePreviewResponse
	if err := json.NewDecoder(resp.Body).Decode(&upMDPrev); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || upMDPrev.Kind != "markdown" || !strings.Contains(upMDPrev.Text, "# Uploaded note") {
		t.Fatalf("unexpected upload md preview: status=%d %+v", resp.StatusCode, upMDPrev)
	}

	resp = doAuthGet("/api/files/preview?path="+url.QueryEscape(srv.uploads.dir), nil)
	var upDirPrev filePreviewResponse
	if err := json.NewDecoder(resp.Body).Decode(&upDirPrev); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || upDirPrev.Kind != "dir" || upDirPrev.Parent != "" || len(upDirPrev.Entries) != 2 {
		t.Fatalf("unexpected uploads dir preview: status=%d parent=%q entries=%d (%+v)", resp.StatusCode, upDirPrev.Parent, len(upDirPrev.Entries), upDirPrev.Entries)
	}

	// Non-upload files, .tmp, symlink escapes, and dataDir remain 403; sandbox/open on uploads stay 403.
	for _, bad := range []string{upTmp, upNonID, upSymOutside, upSymDataDir, dataFile} {
		resp = doAuthGet("/api/files/raw?path="+url.QueryEscape(bad), nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("blocked upload path %s raw status = %d, want 403", bad, resp.StatusCode)
		}
		resp = doAuthGet("/api/files/preview?path="+url.QueryEscape(bad), nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("blocked upload path %s preview status = %d, want 403", bad, resp.StatusCode)
		}
	}
	for _, ep := range []string{"/api/files/sandbox?path=", "/api/files/open?path="} {
		resp = doAuthGet(ep+url.QueryEscape(upImg), nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s on upload status = %d, want 403", ep, resp.StatusCode)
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
	if err := os.WriteFile(filepath.Join(rootDir, "data.json"), []byte(`{"status":"live-ok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(htmlPath, []byte(`<!doctype html><html><body><h1>Demo</h1><img id="pic" src="renders/shot.png" alt="shot"><div id="fetched"></div><script>window.__demoRan=true;fetch("data.json").then(r=>r.json()).then(d=>{window.__fetched=d.status;document.getElementById("fetched").textContent=d.status;});</script></body></html>`), 0o600); err != nil {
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

func TestScopedHTMLPreviewSiteAndOpen(t *testing.T) {
	srv, ts, tok, rootDir, _ := newTestServer(t, "nonexistent-agy", "nonexistent-codex")
	srv.disableDefaultAgentFileRoots = true

	repoA := filepath.Join(rootDir, "repo-a")
	repoB := filepath.Join(rootDir, "repo-b")
	for _, d := range []string{
		filepath.Join(repoA, ".git"),
		filepath.Join(repoA, "assets"),
		filepath.Join(repoA, "pages"),
		filepath.Join(repoB, ".git"),
	} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")
	htmlPath := filepath.Join(repoA, "pages", "index.html")
	htmlBody := `<!doctype html><html><body><img src="../assets/logo.png"></body></html>`
	if err := os.WriteFile(htmlPath, []byte(htmlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "assets", "logo.png"), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "assets", "metrics.json"), []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, "README.md"), []byte("# Notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, ".env"), []byte("TOKEN=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoA, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherFile := filepath.Join(repoB, "private.txt")
	if err := os.WriteFile(otherFile, []byte("other-repo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherFile, filepath.Join(repoA, "assets", "escape.txt")); err != nil {
		t.Fatal(err)
	}

	noRedirectClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	doAuthGet := func(rawURL string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, ts.URL+rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := noRedirectClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. /api/files/preview returns a scoped /p/{token}/pages/index.html preview_url.
	resp := doAuthGet("/api/files/preview?path=" + url.QueryEscape(htmlPath))
	var prev filePreviewResponse
	if err := json.NewDecoder(resp.Body).Decode(&prev); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !strings.HasPrefix(prev.PreviewURL, "/p/") || !strings.HasSuffix(prev.PreviewURL, "/pages/index.html") {
		t.Fatalf("unexpected preview_url: %q", prev.PreviewURL)
	}

	// 2. /api/files/open requires auth, rejects non-HTML and secrets, and 303-redirects HTML.
	unauthResp, err := noRedirectClient.Get(ts.URL + "/api/files/open?path=" + url.QueryEscape(htmlPath))
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/files/open status = %d, want 401", unauthResp.StatusCode)
	}

	resp = doAuthGet("/api/files/open?path=" + url.QueryEscape(filepath.Join(repoA, "assets", "logo.png")))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("non-HTML /api/files/open status = %d, want 415", resp.StatusCode)
	}

	resp = doAuthGet("/api/files/open?path=" + url.QueryEscape(filepath.Join(repoA, ".env")))
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("secret /api/files/open status = %d, want 403", resp.StatusCode)
	}

	resp = doAuthGet("/api/files/open?path=" + url.QueryEscape(htmlPath))
	loc := resp.Header.Get("Location")
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(loc, "/p/") || !strings.HasSuffix(loc, "/pages/index.html") {
		t.Fatalf("/api/files/open status=%d location=%q", resp.StatusCode, loc)
	}

	// 3. /p/{token}/pages/index.html serves without cookies/auth under opaque null-origin CSP locked to its prefix.
	pageResp, err := http.Get(ts.URL + loc)
	if err != nil {
		t.Fatal(err)
	}
	pageBody, _ := io.ReadAll(pageResp.Body)
	pageResp.Body.Close()
	if pageResp.StatusCode != http.StatusOK || string(pageBody) != htmlBody {
		t.Fatalf("preview HTML status=%d body=%q", pageResp.StatusCode, string(pageBody))
	}
	csp := pageResp.Header.Get("Content-Security-Policy")
	token := strings.Split(strings.TrimPrefix(loc, "/p/"), "/")[0]
	wantPrefix := ts.URL + "/p/" + token + "/"
	if !strings.Contains(csp, "sandbox allow-scripts allow-forms allow-popups") || strings.Contains(csp, "allow-same-origin") {
		t.Fatalf("preview HTML CSP must isolate origin without allow-same-origin, got %q", csp)
	}
	if !strings.Contains(csp, wantPrefix) {
		t.Fatalf("preview HTML CSP must scope subresources to %q, got %q", wantPrefix, csp)
	}

	// 4. Relative image & JSON inside repoA load with ACAO: * and safe MIME types.
	imgResp, err := http.Get(ts.URL + "/p/" + token + "/assets/logo.png")
	if err != nil {
		t.Fatal(err)
	}
	imgBody, _ := io.ReadAll(imgResp.Body)
	imgResp.Body.Close()
	if imgResp.StatusCode != http.StatusOK || !bytes.Equal(imgBody, pngBytes) {
		t.Fatalf("preview asset status=%d len=%d", imgResp.StatusCode, len(imgBody))
	}
	if acao := imgResp.Header.Get("Access-Control-Allow-Origin"); acao != "*" {
		t.Fatalf("preview asset ACAO = %q, want *", acao)
	}

	jsonResp, err := http.Get(ts.URL + "/p/" + token + "/assets/metrics.json")
	if err != nil {
		t.Fatal(err)
	}
	jsonResp.Body.Close()
	if jsonResp.StatusCode != http.StatusOK || !strings.HasPrefix(jsonResp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("preview json status=%d ct=%q", jsonResp.StatusCode, jsonResp.Header.Get("Content-Type"))
	}

	// Markdown docs linked from previewed HTML must render inline (never trigger iOS download prompts).
	mdResp, err := http.Get(ts.URL + "/p/" + token + "/README.md")
	if err != nil {
		t.Fatal(err)
	}
	mdResp.Body.Close()
	if mdResp.StatusCode != http.StatusOK || !strings.HasPrefix(mdResp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("preview markdown status=%d ct=%q", mdResp.StatusCode, mdResp.Header.Get("Content-Type"))
	}
	if cd := mdResp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "inline;") {
		t.Fatalf("preview markdown Content-Disposition = %q, want inline", cd)
	}

	// 5. Cross-repo traversal, secrets, .git, symlink escape, tampered token, and expired token must all be rejected (403).
	expiredTok := srv.mintHTMLPreviewToken(repoA, time.Now().Add(-time.Minute))
	blockedURLs := []string{
		"/p/" + token + "/.env",
		"/p/" + token + "/.git/HEAD",
		"/p/" + token + "/assets/escape.txt",
		"/p/" + token + "/%2e%2e/repo-b/private.txt",
		"/p/" + token + "tampered/pages/index.html",
		"/p/" + expiredTok + "/pages/index.html",
	}
	for _, bad := range blockedURLs {
		r, err := http.Get(ts.URL + bad)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("blocked preview URL %s status = %d, want 403", bad, r.StatusCode)
		}
	}
}
