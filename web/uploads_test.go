package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func uploadMultipart(t *testing.T, store *UploadStore, filename string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatalf("write part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/upload", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	store.handleUpload(rec, req)
	return rec
}

func TestUploadStoreAcceptsPDFAndCSVAndRejectsHTML(t *testing.T) {
	store, err := newUploadStore(t.TempDir())
	if err != nil {
		t.Fatalf("newUploadStore: %v", err)
	}

	pdfBytes := []byte("%PDF-1.4\n1 0 obj<<>>endobj\ntrailer<<>>\n%%EOF\n")
	rec := uploadMultipart(t, store, "receipt.pdf", pdfBytes)
	if rec.Code != http.StatusOK {
		t.Fatalf("PDF upload status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var pdfRes uploadResult
	if err := json.Unmarshal(rec.Body.Bytes(), &pdfRes); err != nil {
		t.Fatalf("decode pdf result: %v", err)
	}
	if !strings.HasSuffix(pdfRes.ID, ".pdf") || pdfRes.Mime != "application/pdf" {
		t.Fatalf("unexpected pdf result: %+v", pdfRes)
	}

	// Serve PDF back with nosniff + sandbox CSP.
	getReq := httptest.NewRequest(http.MethodGet, "/api/uploads/"+pdfRes.ID, nil)
	getReq.SetPathValue("id", pdfRes.ID)
	getRec := httptest.NewRecorder()
	store.handleGet(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET pdf status = %d", getRec.Code)
	}
	if ct := getRec.Header().Get("Content-Type"); ct != "application/pdf" {
		t.Fatalf("GET pdf Content-Type = %q", ct)
	}
	if csp := getRec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("GET pdf missing sandbox CSP: %q", csp)
	}

	// CSV upload works and serves as plain text with sandbox CSP.
	csvRec := uploadMultipart(t, store, "statement.csv", []byte("date,amount\n2026-12-31,-12.50\n"))
	if csvRec.Code != http.StatusOK {
		t.Fatalf("CSV upload status = %d, body = %s", csvRec.Code, csvRec.Body.String())
	}
	var csvRes uploadResult
	if err := json.Unmarshal(csvRec.Body.Bytes(), &csvRes); err != nil {
		t.Fatalf("decode csv result: %v", err)
	}
	if !strings.HasSuffix(csvRes.ID, ".csv") {
		t.Fatalf("unexpected csv result: %+v", csvRes)
	}
	getCSV := httptest.NewRequest(http.MethodGet, "/api/uploads/"+csvRes.ID, nil)
	getCSV.SetPathValue("id", csvRes.ID)
	getCSVRec := httptest.NewRecorder()
	store.handleGet(getCSVRec, getCSV)
	if ct := getCSVRec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("GET csv Content-Type = %q", ct)
	}

	// Active HTML/JS and binary files must be refused.
	htmlRec := uploadMultipart(t, store, "evil.html", []byte("<html><script>alert(1)</script></html>"))
	if htmlRec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("HTML upload status = %d, want 415", htmlRec.Code)
	}
	binRec := uploadMultipart(t, store, "fake.csv", []byte{0x7f, 'E', 'L', 'F', 0x00, 0x01})
	if binRec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("binary fake.csv status = %d, want 415", binRec.Code)
	}
}

func TestSplitUploadPathsAndPromptFormatting(t *testing.T) {
	paths := []string{"/tmp/a.jpg", "/tmp/b.pdf", "/tmp/c.csv"}
	imgs, docs := splitUploadPaths(paths)
	if len(imgs) != 1 || imgs[0] != "/tmp/a.jpg" {
		t.Fatalf("unexpected images: %v", imgs)
	}
	if len(docs) != 2 || docs[0] != "/tmp/b.pdf" || docs[1] != "/tmp/c.csv" {
		t.Fatalf("unexpected docs: %v", docs)
	}
	out := formatAgyImagePrompt("check these", paths)
	if !strings.Contains(out, "Attached image file(s)") || !strings.Contains(out, "Attached document/file(s)") {
		t.Fatalf("unexpected formatted prompt:\n%s", out)
	}
	args := buildCodexArgs(RunRequest{
		Cwd:        "/tmp",
		Model:      "gpt-5",
		ImagePaths: paths,
	})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "/tmp/a.jpg") || strings.Contains(joined, "/tmp/b.pdf") {
		t.Fatalf("codex args should pass only image paths via --image, got: %v", args)
	}
}

func TestExtractAttachedUploadsFromTranscript(t *testing.T) {
	imgA := "0123456789abcdef0123456789abcdef.png"
	imgB := "fedcba9876543210fedcba9876543210.jpg"
	docA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.pdf"

	// 1. Caption + images + docs round-trip with FormatAttachmentPrompt.
	formatted := formatAgyImagePrompt("fix mobailmux web", []string{
		"/home/example/.local/share/mbx-web/uploads/" + imgA,
		"/home/example/.local/share/mbx-web/uploads/" + docA,
		"/home/example/.local/share/mbx-web/uploads/" + imgB,
	})
	text, refs := extractAttachedUploads(formatted)
	if text != "fix mobailmux web" {
		t.Fatalf("text = %q, want %q", text, "fix mobailmux web")
	}
	if len(refs) != 3 {
		t.Fatalf("len(refs) = %d, want 3 (%+v)", len(refs), refs)
	}
	if refs[0].ID != imgA || refs[0].URL != "/api/uploads/"+imgA || refs[0].Mime != "image/png" {
		t.Fatalf("unexpected ref[0]: %+v", refs[0])
	}
	if refs[1].ID != imgB || refs[1].URL != "/api/uploads/"+imgB || refs[1].Mime != "image/jpeg" {
		t.Fatalf("unexpected ref[1]: %+v", refs[1])
	}
	if refs[2].ID != docA || refs[2].URL != "/api/uploads/"+docA || refs[2].Mime != "application/pdf" {
		t.Fatalf("unexpected ref[2]: %+v", refs[2])
	}

	// 2. Image-only message (no caption text) leaves Text empty and populates Images.
	imgOnly := formatAgyImagePrompt("", []string{"/home/example/.local/share/mbx-web/uploads/" + imgB})
	text, refs = extractAttachedUploads(imgOnly)
	if text != "" || len(refs) != 1 || refs[0].ID != imgB {
		t.Fatalf("image-only parse got text=%q refs=%+v", text, refs)
	}

	// 3. Quoted commentary referencing an upload path stays in Text while only the real trailing block is extracted.
	quoted := "Look at what I saw:\n\nAttached image file(s) — inspect using read_file:\n- /home/example/.local/share/mbx-web/uploads/" + imgA + " <- example\n\nAttached image file(s) — inspect using read_file:\n- /home/example/.local/share/mbx-web/uploads/" + imgB + "\n"
	text, refs = extractAttachedUploads(quoted)
	if !strings.Contains(text, "<- example") || strings.Contains(text, imgB) {
		t.Fatalf("quoted text mishandled: %q", text)
	}
	if len(refs) != 1 || refs[0].ID != imgB {
		t.Fatalf("expected only trailing attachment ref, got %+v", refs)
	}
}
