package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func signTestEd25519JWT(t *testing.T, priv ed25519.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	header := map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": kid}
	hBytes, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	cBytes, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	signingInput := base64.RawURLEncoding.EncodeToString(hBytes) + "." + base64.RawURLEncoding.EncodeToString(cBytes)
	sig := ed25519.Sign(priv, []byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func startMockOIDCProvider(t *testing.T, clientID, clientSecret, subject, email string) (*httptest.Server, *string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "test-ed25519-1"
	var lastNonce, lastChallenge string
	var currentSub = subject

	var idp *httptest.Server
	idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                                idp.URL,
				"authorization_endpoint":                idp.URL + "/authorize",
				"token_endpoint":                        idp.URL + "/token",
				"jwks_uri":                              idp.URL + "/jwks",
				"response_types_supported":              []string{"code"},
				"subject_types_supported":               []string{"public"},
				"id_token_signing_alg_values_supported": []string{"EdDSA"},
				"token_endpoint_auth_methods_supported": []string{"client_secret_post"},
			})
		case "/jwks":
			w.Header().Set("Content-Type", "application/jwk-set+json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{
					{
						"kty": "OKP",
						"crv": "Ed25519",
						"use": "sig",
						"alg": "EdDSA",
						"kid": kid,
						"x":   base64.RawURLEncoding.EncodeToString(pub),
					},
				},
			})
		case "/authorize":
			q := r.URL.Query()
			lastNonce = q.Get("nonce")
			lastChallenge = q.Get("code_challenge")
			redir, err := url.Parse(q.Get("redirect_uri"))
			if err != nil {
				http.Error(w, "bad redirect_uri", http.StatusBadRequest)
				return
			}
			rq := redir.Query()
			rq.Set("code", "valid-auth-code")
			rq.Set("state", q.Get("state"))
			redir.RawQuery = rq.Encode()
			http.Redirect(w, r, redir.String(), http.StatusSeeOther)
		case "/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			if r.Form.Get("client_id") != clientID || r.Form.Get("client_secret") != clientSecret {
				http.Error(w, "unauthorized client", http.StatusUnauthorized)
				return
			}
			if r.Form.Get("code") != "valid-auth-code" {
				http.Error(w, "invalid code", http.StatusBadRequest)
				return
			}
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != lastChallenge {
				http.Error(w, "pkce mismatch", http.StatusBadRequest)
				return
			}
			now := time.Now().Unix()
			idTok := signTestEd25519JWT(t, priv, kid, map[string]any{
				"iss":            idp.URL,
				"aud":            clientID,
				"sub":            currentSub,
				"email":          email,
				"email_verified": true,
				"nonce":          lastNonce,
				"iat":            now,
				"exp":            now + 300,
			})
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "mock-access-token",
				"token_type":   "Bearer",
				"id_token":     idTok,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(idp.Close)
	return idp, &currentSub
}

func TestOIDCFlowAndCrossSiteGuard(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	tok := "0123456789abcdef0123456789abcdef"
	auth, err := newTokenAuth(tok)
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := newSessionStore(filepath.Join(tmp, "data"), []string{ws})
	if err != nil {
		t.Fatal(err)
	}
	uploads, err := newUploadStore(filepath.Join(tmp, "data"))
	if err != nil {
		t.Fatal(err)
	}

	const clientID = "mbx-web-test"
	const clientSecret = "super-secret-oidc-value"
	idp, currentSub := startMockOIDCProvider(t, clientID, clientSecret, "user-1", "alice@example.com")

	var appSrv *httptest.Server
	srv := &server{
		auth:     auth,
		hostName: "workstation",
		sessions: sessions,
		uploads:  uploads,
		runs:     newRunManager(),
		agyBin:   "definitely-missing-agy",
		codexBin: "definitely-missing-codex",
		agyBase:  filepath.Join(tmp, "empty-agy"),
	}
	appSrv = httptest.NewServer(srv.handler())
	t.Cleanup(appSrv.Close)

	oidcCfg, err := loadOIDCConfig(
		idp.URL,
		clientID,
		clientSecret,
		"",
		appSrv.URL+"/auth/oidc/callback",
		"user-1",
		"",
		true,
	)
	if err != nil {
		t.Fatalf("loadOIDCConfig: %v", err)
	}
	srv.oidc = newOIDCManager(oidcCfg, auth.deriveKey(oidcFlowKeyTag))

	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// Unauthenticated GET / auto-redirects to /auth/oidc/start.
	res, err := noRedirect.Get(appSrv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/auth/oidc/start" {
		t.Fatalf("GET / got %d loc=%q, want 303 /auth/oidc/start", res.StatusCode, res.Header.Get("Location"))
	}

	// GET /?local=1 and /?logged_out=1 do not auto-redirect.
	for _, q := range []string{"/?local=1", "/?logged_out=1"} {
		r, err := noRedirect.Get(appSrv.URL + q)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s got %d want 200", q, r.StatusCode)
		}
	}

	// GET /api/auth/info reports host and OIDC enabled.
	infoRes, err := noRedirect.Get(appSrv.URL + "/api/auth/info")
	if err != nil {
		t.Fatal(err)
	}
	var info map[string]any
	if err := json.NewDecoder(infoRes.Body).Decode(&info); err != nil {
		t.Fatal(err)
	}
	infoRes.Body.Close()
	if info["host"] != "workstation" || info["oidc"] != true || info["authenticated"] != false {
		t.Fatalf("unexpected auth info: %#v", info)
	}

	// Start OIDC flow.
	startRes, err := noRedirect.Get(appSrv.URL + "/auth/oidc/start")
	if err != nil {
		t.Fatal(err)
	}
	startRes.Body.Close()
	if startRes.StatusCode != http.StatusSeeOther {
		t.Fatalf("start got %d want 303", startRes.StatusCode)
	}
	var flowCookie *http.Cookie
	for _, c := range startRes.Cookies() {
		if c.Name == oidcFlowCookieName {
			flowCookie = c
		}
	}
	if flowCookie == nil || !flowCookie.HttpOnly || flowCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected flow cookie: %#v", flowCookie)
	}

	// Follow authorize redirect at mock IdP.
	authzRes, err := noRedirect.Get(startRes.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	authzRes.Body.Close()
	if authzRes.StatusCode != http.StatusSeeOther {
		t.Fatalf("authorize got %d want 303", authzRes.StatusCode)
	}
	callbackURL := authzRes.Header.Get("Location")

	// Missing flow cookie is rejected without consuming valid session.
	badCbRes, err := noRedirect.Get(callbackURL)
	if err != nil {
		t.Fatal(err)
	}
	badCbRes.Body.Close()
	if !strings.Contains(badCbRes.Header.Get("Location"), "auth_error=flow_expired") {
		t.Fatalf("missing flow cookie got loc=%q", badCbRes.Header.Get("Location"))
	}

	// Complete callback with valid flow cookie.
	cbReq, _ := http.NewRequest(http.MethodGet, callbackURL, nil)
	cbReq.AddCookie(flowCookie)
	cbRes, err := noRedirect.Do(cbReq)
	if err != nil {
		t.Fatal(err)
	}
	cbRes.Body.Close()
	if cbRes.StatusCode != http.StatusSeeOther || cbRes.Header.Get("Location") != "/" {
		t.Fatalf("callback got %d loc=%q want 303 /", cbRes.StatusCode, cbRes.Header.Get("Location"))
	}
	var sessCookie *http.Cookie
	for _, c := range cbRes.Cookies() {
		if c.Name == sessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || !sessCookie.HttpOnly || sessCookie.SameSite != http.SameSiteLaxMode || !strings.HasPrefix(sessCookie.Value, oidcSessionPrefix) {
		t.Fatalf("unexpected OIDC session cookie: %#v", sessCookie)
	}

	// Replaying the same callback state fails (one-time flow).
	replayReq, _ := http.NewRequest(http.MethodGet, callbackURL, nil)
	replayReq.AddCookie(flowCookie)
	replayRes, err := noRedirect.Do(replayReq)
	if err != nil {
		t.Fatal(err)
	}
	replayRes.Body.Close()
	if !strings.Contains(replayRes.Header.Get("Location"), "auth_error=flow_expired") {
		t.Fatalf("replayed callback got loc=%q", replayRes.Header.Get("Location"))
	}

	// OIDC session cookie grants access to /api/meta and GET /.
	metaReq, _ := http.NewRequest(http.MethodGet, appSrv.URL+"/api/meta", nil)
	metaReq.AddCookie(sessCookie)
	metaRes, err := noRedirect.Do(metaReq)
	if err != nil {
		t.Fatal(err)
	}
	metaRes.Body.Close()
	if metaRes.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/meta with OIDC cookie got %d want 200", metaRes.StatusCode)
	}

	// Cross-site POST with cookie is rejected by Sec-Fetch-Site guard.
	csrfReq, _ := http.NewRequest(http.MethodPost, appSrv.URL+"/api/sessions", strings.NewReader(`{"harness":"codex","cwd":"`+ws+`"}`))
	csrfReq.Header.Set("Content-Type", "application/json")
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfReq.AddCookie(sessCookie)
	csrfRes, err := noRedirect.Do(csrfReq)
	if err != nil {
		t.Fatal(err)
	}
	csrfRes.Body.Close()
	if csrfRes.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cross-site POST got %d want 401", csrfRes.StatusCode)
	}

	// Disallowed subject is rejected by allowlist.
	*currentSub = "other-user"
	start2, _ := noRedirect.Get(appSrv.URL + "/auth/oidc/start")
	start2.Body.Close()
	var flow2 *http.Cookie
	for _, c := range start2.Cookies() {
		if c.Name == oidcFlowCookieName {
			flow2 = c
		}
	}
	authz2, _ := noRedirect.Get(start2.Header.Get("Location"))
	authz2.Body.Close()
	cbReq2, _ := http.NewRequest(http.MethodGet, authz2.Header.Get("Location"), nil)
	cbReq2.AddCookie(flow2)
	cbRes2, _ := noRedirect.Do(cbReq2)
	cbRes2.Body.Close()
	if !strings.Contains(cbRes2.Header.Get("Location"), "auth_error=not_allowed") {
		t.Fatalf("disallowed subject got loc=%q want not_allowed", cbRes2.Header.Get("Location"))
	}
}

func TestDevicesConfigAndLiveFileReload(t *testing.T) {
	if _, err := parseDevicesFlag("bad-entry-without-equals"); err == nil {
		t.Fatal("expected error for malformed device entry")
	}
	if _, err := parseDevicesFlag("evil=javascript:alert(1)"); err == nil {
		t.Fatal("expected error for javascript URL")
	}
	if _, err := parseDevicesFlag("cred=https://user:pass@example.com:8462"); err == nil {
		t.Fatal("expected error for URL with userinfo")
	}

	parsed, err := parseDevicesFlag("workstation=https://workstation.example:8462/, laptop=https://laptop.example:8462/")
	if err != nil {
		t.Fatalf("parseDevicesFlag: %v", err)
	}
	if len(parsed) != 2 || parsed[0].Name != "workstation" || parsed[1].Name != "laptop" {
		t.Fatalf("unexpected parsed devices: %#v", parsed)
	}

	tmp := t.TempDir()
	devFile := filepath.Join(tmp, "devices.json")
	if got, err := loadDevicesFile(devFile); err != nil || len(got) != 0 {
		t.Fatalf("missing devices file should be empty without error, got %#v err=%v", got, err)
	}

	srv := &server{
		hostName:    "laptop",
		devicesFile: devFile,
	}
	if got := srv.resolveDevices(); len(got) != 0 {
		t.Fatalf("expected no devices initially, got %#v", got)
	}

	data := `[{"name":"workstation","url":"https://workstation.example:8462/"},{"name":"laptop","url":"https://laptop.example:8462/"}]`
	if err := os.WriteFile(devFile, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	got := srv.resolveDevices()
	if len(got) != 2 {
		t.Fatalf("expected 2 devices, got %#v", got)
	}
	if got[0].Current || !got[1].Current {
		t.Fatalf("expected laptop to be marked current, got %#v", got)
	}
}

func TestFilteredEnvStripsOIDCSecret(t *testing.T) {
	t.Setenv("MBX_WEB_TOKEN", "secret-token-value")
	t.Setenv("MBX_WEB_OIDC_CLIENT_SECRET", "secret-oidc-value")
	t.Setenv("MBX_WEB_TEST_KEEP", "keep-me")
	env := filteredEnv()
	var kept bool
	for _, kv := range env {
		if strings.HasPrefix(kv, "MBX_WEB_TOKEN=") || strings.HasPrefix(kv, "MBX_WEB_OIDC_CLIENT_SECRET=") {
			t.Fatalf("secret env leaked into child env: %s", kv)
		}
		if kv == "MBX_WEB_TEST_KEEP=keep-me" {
			kept = true
		}
	}
	if !kept {
		t.Fatal("expected non-secret env var to remain")
	}
}
