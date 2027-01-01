package aiview

import (
	"strings"
	"testing"
)

func TestDetectAllowedUpload(t *testing.T) {
	pngHead := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'}
	jpgHead := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F'}
	pdfHead := []byte("%PDF-1.4\n1 0 obj<<>>endobj\n")

	cases := []struct {
		name    string
		head    []byte
		orig    string
		wantExt string
		wantImg bool
		wantOK  bool
	}{
		{"valid png", pngHead, "meal.png", ".png", true, true},
		{"valid jpeg", jpgHead, "photo.JPEG", ".jpg", true, true},
		{"extensionless camera png", pngHead, "", ".png", true, true},
		{"dot basename png", pngHead, ".", ".png", true, true},
		{"valid pdf", pdfHead, "receipt.pdf", ".pdf", false, true},
		{"valid csv", []byte("date,amount\n2027-01-01,10\n"), "bank.csv", ".csv", false, true},
		{"extensionless text", []byte("hello world\n"), "", ".txt", false, true},
		{"reject svg", []byte("<svg xmlns='http://www.w3.org/2000/svg'/>"), "bad.svg", "", false, false},
		{"reject svg as png", []byte("<svg/>"), "bad.png", "", false, false},
		{"reject exe with png bytes", pngHead, "trick.exe", "", false, false},
		{"reject fake pdf", []byte("not a pdf"), "fake.pdf", "", false, false},
		{"reject nul in txt", []byte("a\x00b"), "bin.txt", "", false, false},
		{"reject html", []byte("<html><body>hi</body></html>"), "page.html", "", false, false},
		{"reject empty", nil, "empty.txt", "", false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ext, _, isImg, ok := DetectAllowedUpload(tc.head, tc.orig)
			if ok != tc.wantOK || ext != tc.wantExt || isImg != tc.wantImg {
				t.Fatalf("got ext=%q isImg=%v ok=%v; want ext=%q isImg=%v ok=%v", ext, isImg, ok, tc.wantExt, tc.wantImg, tc.wantOK)
			}
		})
	}
}

func TestSanitizeUploadNameAndFormatPrompt(t *testing.T) {
	if got := SanitizeUploadName("../../etc/passwd.png", ".png"); got != "passwd.png" {
		t.Fatalf("traversal sanitize: got %q", got)
	}
	if got := SanitizeUploadName("   ", ".jpg"); got != "file.jpg" {
		t.Fatalf("blank sanitize: got %q", got)
	}
	out := FormatAttachmentPrompt("Check these", []string{"/tmp/a.jpg", "/tmp/b.pdf"})
	if !strings.Contains(out, "Attached image file(s)") || !strings.Contains(out, "- /tmp/a.jpg") {
		t.Fatalf("missing image section: %q", out)
	}
	if !strings.Contains(out, "Attached document/file(s)") || !strings.Contains(out, "- /tmp/b.pdf") {
		t.Fatalf("missing doc section: %q", out)
	}
}
