package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupHandlerFlow(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "app.json")
	h := &setupHandler{
		configPath:    cfgPath,
		localURL:      "http://127.0.0.1:7348/",
		csrfToken:     "test-token-123",
		healthChecker: func(context.Context, string) bool { return false },
	}

	// GET renders page with CSRF token and CSP header.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "test-token-123") {
		t.Fatalf("missing CSRF token in setup HTML")
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("missing CSP header")
	}

	// POST without valid CSRF is refused.
	form := url.Values{"url": {"https://host.example:8462/"}, "csrf": {"wrong"}}
	req := httptest.NewRequest(http.MethodPost, "/save", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bad CSRF status = %d, want 403", rec.Code)
	}

	// POST with refused URL scheme is rejected.
	form = url.Values{"url": {"javascript:alert(1)"}, "csrf": {"test-token-123"}}
	req = httptest.NewRequest(http.MethodPost, "/save", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid URL status = %d, want 400", rec.Code)
	}

	// POST with valid URL saves config and redirects.
	form = url.Values{"url": {"https://host.example:8462"}, "csrf": {"test-token-123"}}
	req = httptest.NewRequest(http.MethodPost, "/save", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "https://host.example:8462/" {
		t.Fatalf("save response = (%d, %q)", rec.Code, rec.Header().Get("Location"))
	}
	cfg, found, err := LoadConfig(cfgPath)
	if err != nil || !found || cfg.URL != "https://host.example:8462/" {
		t.Fatalf("saved config = (%+v, %v, %v)", cfg, found, err)
	}

	// Retry local when healthy redirects to local URL.
	h.healthChecker = func(context.Context, string) bool { return true }
	form = url.Values{"csrf": {"test-token-123"}}
	req = httptest.NewRequest(http.MethodPost, "/retry-local", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "http://127.0.0.1:7348/" {
		t.Fatalf("retry local response = (%d, %q)", rec.Code, rec.Header().Get("Location"))
	}
}
