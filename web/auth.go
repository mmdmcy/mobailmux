package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"mobailmux/web/aiview"
)

const (
	sessionCookieName = "mbx_web_session"
	cookieMessageTag  = "mbx-web-session-v1"
	oidcSessionPrefix = "oidc."
	oidcSessionKeyTag = "mbx-web-oidc-session-v1"
	oidcFlowKeyTag    = "mbx-web-oidc-flow-v1"
)

// TokenAuth validates bearer tokens and derived HttpOnly session cookies.
type TokenAuth struct {
	token       []byte
	cookieValue string
}

func newTokenAuth(token string) (*TokenAuth, error) {
	trimmed := strings.TrimSpace(token)
	if len(trimmed) < 16 {
		return nil, errors.New("auth token must be at least 16 characters")
	}
	raw := []byte(trimmed)
	mac := hmac.New(sha256.New, raw)
	mac.Write([]byte(cookieMessageTag))
	return &TokenAuth{
		token:       raw,
		cookieValue: hex.EncodeToString(mac.Sum(nil)),
	}, nil
}

func loadOrCreateToken(path string, create bool) (string, bool, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		tok := strings.TrimSpace(string(data))
		if len(tok) < 16 {
			return "", false, fmt.Errorf("token file %s is too short", path)
		}
		return tok, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) || !create {
		return "", false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", false, err
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", false, err
	}
	tok := hex.EncodeToString(buf)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(tok+"\n"), 0o600); err != nil {
		return "", false, err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return "", false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", false, err
	}
	return tok, true, nil
}

func (a *TokenAuth) matchToken(candidate string) bool {
	c := []byte(strings.TrimSpace(candidate))
	if len(c) != len(a.token) {
		return false
	}
	return subtle.ConstantTimeCompare(c, a.token) == 1
}

func (a *TokenAuth) deriveKey(tag string) []byte {
	mac := hmac.New(sha256.New, a.token)
	mac.Write([]byte(tag))
	return mac.Sum(nil)
}

func (a *TokenAuth) mintOIDCSessionCookie(expiresAt time.Time) (string, error) {
	nonceBuf := make([]byte, 16)
	if _, err := rand.Read(nonceBuf); err != nil {
		return "", err
	}
	payload := fmt.Sprintf("%s%d.%s", oidcSessionPrefix, expiresAt.Unix(), hex.EncodeToString(nonceBuf))
	mac := hmac.New(sha256.New, a.deriveKey(oidcSessionKeyTag))
	mac.Write([]byte(payload))
	return payload + "." + hex.EncodeToString(mac.Sum(nil)), nil
}

func (a *TokenAuth) matchOIDCCookie(candidate string, now time.Time) bool {
	if !strings.HasPrefix(candidate, oidcSessionPrefix) {
		return false
	}
	rest := strings.TrimPrefix(candidate, oidcSessionPrefix)
	parts := strings.Split(rest, ".")
	if len(parts) != 3 {
		return false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || now.Unix() >= exp {
		return false
	}
	payload := oidcSessionPrefix + parts[0] + "." + parts[1]
	mac := hmac.New(sha256.New, a.deriveKey(oidcSessionKeyTag))
	mac.Write([]byte(payload))
	want := hex.EncodeToString(mac.Sum(nil))
	if len(parts[2]) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(parts[2]), []byte(want)) == 1
}

func (a *TokenAuth) matchCookie(candidate string) bool {
	if a.matchOIDCCookie(candidate, time.Now()) {
		return true
	}
	c := []byte(candidate)
	want := []byte(a.cookieValue)
	if len(c) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare(c, want) == 1
}

func (a *TokenAuth) authFailureReason(r *http.Request) string {
	if authz := r.Header.Get("Authorization"); authz != "" {
		if !strings.HasPrefix(authz, "Bearer ") {
			return "malformed authorization header"
		}
		if a.matchToken(strings.TrimPrefix(authz, "Bearer ")) {
			return ""
		}
		return "invalid bearer token"
	}
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		return "missing session cookie"
	}
	if !a.matchCookie(cookie.Value) {
		return "invalid or expired session cookie"
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
			return "cross-site Sec-Fetch-Site rejected"
		}
	}
	return ""
}

func (a *TokenAuth) isAuthorized(r *http.Request) bool {
	return a.authFailureReason(r) == ""
}

func (a *TokenAuth) require(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if reason := a.authFailureReason(r); reason != "" {
			log.Printf("auth rejected %s %s: %s (sec-fetch-site=%q)", r.Method, r.URL.Path, reason, r.Header.Get("Sec-Fetch-Site"))
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			return
		}
		next(w, r)
	}
}

func isSecureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	return strings.EqualFold(proto, "https")
}

func (a *TokenAuth) handleLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	if !a.matchToken(req.Token) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid access token"})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    a.cookieValue,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   isSecureRequest(r),
		MaxAge:   30 * 24 * 60 * 60,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *TokenAuth) handleLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   isSecureRequest(r),
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

const (
	// webAppVersion uses MAJOR.MINOR.PATCH (SemVer / Minecraft style):
	// bump PATCH on fixes/small tweaks, MINOR on feature milestones, MAJOR on breaking overhauls.
	// The 7-char git hash is appended automatically (e.g. 1.0.51.abc1234).
	webAppVersion         = "1.6.0"
	shellTokenPlaceholder = "__MBX_SHELL__"
	bootScriptPlaceholder = "__MBX_BOOT_SCRIPT__"
)

var (
	assetsHashOnce   sync.Once
	assetsHashVal    string
	shellVersionOnce sync.Once
	shellVersionVal  string
	buildVersionOnce sync.Once
	buildVersionVal  string
	bootScriptOnce   sync.Once
	bootScriptVal    string
	bootScriptCSPVal string
)

func embeddedAssetsHash() string {
	assetsHashOnce.Do(func() {
		h := sha256.New()
		for _, name := range []string{
			"static/index.html",
			"static/app.js",
			"static/boot.js",
			"static/style.css",
			"static/icon.svg",
			"static/sw.js",
			"static/manifest.webmanifest",
		} {
			raw, err := staticFS.ReadFile(name)
			if err != nil {
				continue
			}
			h.Write([]byte(name))
			h.Write([]byte{0})
			h.Write(raw)
			h.Write([]byte{0})
		}
		h.Write([]byte("aiview/viewer.js"))
		h.Write([]byte{0})
		h.Write(aiview.ViewerJS())
		h.Write([]byte{0})
		assetsHashVal = hex.EncodeToString(h.Sum(nil))[:7]
	})
	return assetsHashVal
}

func embeddedShellTag() string {
	return webAppVersion + "." + embeddedAssetsHash()
}

func embeddedShellVersion() string {
	shellVersionOnce.Do(func() {
		shellVersionVal = "mbx-web-shell-" + embeddedShellTag()
	})
	return shellVersionVal
}

func embeddedBuildVersion() string {
	buildVersionOnce.Do(func() {
		var rev string
		var modified bool
		if info, ok := debug.ReadBuildInfo(); ok && info != nil {
			for _, s := range info.Settings {
				switch s.Key {
				case "vcs.revision":
					rev = strings.TrimSpace(s.Value)
				case "vcs.modified":
					modified = s.Value == "true"
				}
			}
		}
		if len(rev) > 7 {
			rev = rev[:7]
		}
		if rev == "" {
			rev = embeddedAssetsHash()
		}
		if modified {
			rev += "*"
		}
		buildVersionVal = webAppVersion + "." + rev
	})
	return buildVersionVal
}

func embeddedBootScript() (string, string) {
	bootScriptOnce.Do(func() {
		raw, err := staticFS.ReadFile("static/boot.js")
		if err != nil {
			return
		}
		resolved := strings.ReplaceAll(string(raw), shellTokenPlaceholder, embeddedShellTag())
		if strings.Contains(strings.ToLower(resolved), "</script") {
			panic("static/boot.js must not contain </script")
		}
		sum := sha256.Sum256([]byte(resolved))
		bootScriptVal = resolved
		bootScriptCSPVal = "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	})
	return bootScriptVal, bootScriptCSPVal
}

func securityHeaders(next http.Handler) http.Handler {
	shellVer := embeddedShellVersion()
	_, bootCSP := embeddedBootScript()
	scriptSrc := "'self'"
	if bootCSP != "" {
		scriptSrc += " " + bootCSP
	}
	csp := "default-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; style-src 'self' 'unsafe-inline'; script-src " + scriptSrc + "; connect-src 'self'; frame-src 'self'; frame-ancestors 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", csp)
		if shellVer != "" && strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("X-MBX-Shell", shellVer)
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
