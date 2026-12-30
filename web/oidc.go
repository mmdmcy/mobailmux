package main

import (
	"bytes"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// Optional OpenID Connect sign-in: Authorization Code with S256 PKCE,
// state, and nonce using Go's standard library only. Supports EdDSA
// (Ed25519), RS256, ES256, and HS256 ID tokens. Provider tokens are
// discarded after verification; only an app-owned session cookie is kept.

const (
	oidcFlowCookieName = "mbx_web_oidc_flow"
	oidcFlowTTL        = 10 * time.Minute
	oidcDiscoveryTTL   = 10 * time.Minute
	oidcBodyLimit      = 1 << 20
	oidcMaxPending     = 256
)

type OIDCConfig struct {
	Issuer          string
	ClientID        string
	ClientSecret    string
	RedirectURL     string
	AllowedSubjects []string
	AllowedEmails   []string // lower-cased
	AutoLogin       bool
}

func loadOIDCConfig(issuer, clientID, clientSecret, clientSecretFile, redirectURL, allowedSubjects, allowedEmails string, autoLogin bool) (*OIDCConfig, error) {
	issuer = strings.TrimSpace(issuer)
	clientID = strings.TrimSpace(clientID)
	clientSecret = strings.TrimSpace(clientSecret)
	clientSecretFile = strings.TrimSpace(clientSecretFile)
	redirectURL = strings.TrimSpace(redirectURL)

	if clientSecret == "" && clientSecretFile != "" {
		raw, err := os.ReadFile(clientSecretFile)
		if err != nil {
			return nil, fmt.Errorf("read oidc client secret file: %w", err)
		}
		clientSecret = strings.TrimSpace(string(raw))
	}

	set := 0
	for _, v := range []string{issuer, clientID, clientSecret, redirectURL} {
		if v != "" {
			set++
		}
	}
	if set == 0 {
		return nil, nil
	}
	if set != 4 {
		return nil, errors.New("OIDC requires issuer, client ID, client secret, and redirect URL to all be set")
	}
	if err := validateOIDCURL("OIDC issuer", issuer, false); err != nil {
		return nil, err
	}
	if err := validateOIDCURL("OIDC redirect URL", redirectURL, true); err != nil {
		return nil, err
	}
	cfg := &OIDCConfig{
		Issuer:       issuer,
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURL:  redirectURL,
		AutoLogin:    autoLogin,
	}
	for _, s := range strings.Split(allowedSubjects, ",") {
		if s = strings.TrimSpace(s); s != "" {
			cfg.AllowedSubjects = append(cfg.AllowedSubjects, s)
		}
	}
	for _, e := range strings.Split(allowedEmails, ",") {
		if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
			cfg.AllowedEmails = append(cfg.AllowedEmails, e)
		}
	}
	return cfg, nil
}

func (c *OIDCConfig) permits(subject string, email *string, emailVerified *bool) bool {
	if len(c.AllowedSubjects) == 0 && len(c.AllowedEmails) == 0 {
		return true
	}
	if slices.Contains(c.AllowedSubjects, subject) {
		return true
	}
	return email != nil &&
		emailVerified != nil &&
		*emailVerified &&
		slices.Contains(c.AllowedEmails, strings.ToLower(strings.TrimSpace(*email)))
}

func (c *OIDCConfig) usesSecureCookie() bool {
	u, err := url.Parse(c.RedirectURL)
	return err == nil && strings.EqualFold(u.Scheme, "https")
}

func parseAbsoluteHTTPURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, errors.New("not an absolute URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, errors.New("URL must use http or https")
	}
	return u, nil
}

func secureOrLoopbackURL(u *url.URL) bool {
	switch strings.ToLower(u.Scheme) {
	case "https":
		return true
	case "http":
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") {
			return true
		}
		addr, err := netip.ParseAddr(host)
		return err == nil && addr.IsLoopback()
	default:
		return false
	}
}

func validateOIDCURL(name, raw string, callback bool) error {
	u, err := parseAbsoluteHTTPURL(raw)
	if err != nil {
		return fmt.Errorf("%s must be an absolute HTTP(S) URL", name)
	}
	if u.User != nil || strings.Contains(raw, "#") || strings.Contains(raw, "?") {
		return fmt.Errorf("%s contains forbidden URL parts", name)
	}
	if !secureOrLoopbackURL(u) {
		return fmt.Errorf("%s must use HTTPS (HTTP allowed only for loopback)", name)
	}
	if callback && u.EscapedPath() != "/auth/oidc/callback" {
		return fmt.Errorf("%s must use the /auth/oidc/callback path", name)
	}
	return nil
}

func validateOIDCEndpoint(name, raw string) error {
	u, err := parseAbsoluteHTTPURL(raw)
	if err != nil {
		return fmt.Errorf("%s is not a valid URL", name)
	}
	if u.User != nil || strings.Contains(raw, "#") {
		return fmt.Errorf("%s contains forbidden URL parts", name)
	}
	if !secureOrLoopbackURL(u) {
		return fmt.Errorf("%s must use HTTPS (HTTP allowed only for loopback)", name)
	}
	return nil
}

type oidcProviderMetadata struct {
	Issuer                   string    `json:"issuer"`
	AuthorizationEndpoint    string    `json:"authorization_endpoint"`
	TokenEndpoint            *string   `json:"token_endpoint"`
	JWKSURI                  string    `json:"jwks_uri"`
	ResponseTypesSupported   *[]string `json:"response_types_supported"`
	SubjectTypesSupported    *[]string `json:"subject_types_supported"`
	IDTokenSigningAlgs       *[]string `json:"id_token_signing_alg_values_supported"`
	TokenEndpointAuthMethods *[]string `json:"token_endpoint_auth_methods_supported"`
}

type oidcJWK struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	N   string `json:"n"`
	E   string `json:"e"`
}

type oidcPendingFlow struct {
	StateHash    string
	FlowHash     string
	Nonce        string
	PKCEVerifier string
	ExpiresAt    time.Time
}

type OIDCManager struct {
	config     *OIDCConfig
	httpClient *http.Client
	hmacKey    []byte

	mu      sync.Mutex
	pending map[string]oidcPendingFlow // keyed by StateHash

	discMu       sync.Mutex
	discCache    *discoveredOIDC
	discCachedAt time.Time
}

func newOIDCManager(cfg *OIDCConfig, hmacKey []byte) *OIDCManager {
	if cfg == nil {
		return nil
	}
	return &OIDCManager{
		config: cfg,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
				TLSHandshakeTimeout: 5 * time.Second,
			},
		},
		hmacKey: append([]byte(nil), hmacKey...),
		pending: make(map[string]oidcPendingFlow),
	}
}

func (m *OIDCManager) keyedHash(purpose, value string) string {
	mac := hmac.New(sha256.New, m.hmacKey)
	mac.Write([]byte(purpose))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

func (m *OIDCManager) storeFlow(state, flowToken, nonce, verifier string, now time.Time) {
	sh := m.keyedHash("oidc-state", state)
	fh := m.keyedHash("oidc-flow", flowToken)
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, f := range m.pending {
		if !now.Before(f.ExpiresAt) {
			delete(m.pending, k)
		}
	}
	if len(m.pending) >= oidcMaxPending {
		// Evict oldest flow.
		var oldestKey string
		var oldestAt time.Time
		for k, f := range m.pending {
			if oldestKey == "" || f.ExpiresAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = f.ExpiresAt
			}
		}
		if oldestKey != "" {
			delete(m.pending, oldestKey)
		}
	}
	m.pending[sh] = oidcPendingFlow{
		StateHash:    sh,
		FlowHash:     fh,
		Nonce:        nonce,
		PKCEVerifier: verifier,
		ExpiresAt:    now.Add(oidcFlowTTL),
	}
}

func (m *OIDCManager) takeFlow(state, flowToken string, now time.Time) (*oidcPendingFlow, bool) {
	sh := m.keyedHash("oidc-state", state)
	fh := m.keyedHash("oidc-flow", flowToken)
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.pending[sh]
	delete(m.pending, sh)
	if !ok || !now.Before(f.ExpiresAt) {
		return nil, false
	}
	if subtle.ConstantTimeCompare([]byte(f.FlowHash), []byte(fh)) != 1 {
		return nil, false
	}
	return &f, true
}

type discoveredOIDC struct {
	config     *OIDCConfig
	metadata   oidcProviderMetadata
	keys       []oidcJWK
	secretPost bool
	http       *http.Client
}

func oidcGetJSON(client *http.Client, rawURL string, out any, extraTypes ...string) error {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "mbx-web")
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, oidcBodyLimit+1))
	if err != nil {
		return err
	}
	if len(body) > oidcBodyLimit {
		return fmt.Errorf("%s exceeded %d bytes", rawURL, oidcBodyLimit)
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d from %s", res.StatusCode, rawURL)
	}
	if vals := res.Header.Values("Content-Type"); len(vals) > 0 {
		essence, _, _ := strings.Cut(vals[0], ";")
		essence = strings.ToLower(strings.TrimSpace(essence))
		allowed := append([]string{"application/json"}, extraTypes...)
		if !slices.Contains(allowed, essence) {
			return fmt.Errorf("unexpected Content-Type %q", vals[0])
		}
	}
	return json.Unmarshal(body, out)
}

func (m *OIDCManager) discover() (*discoveredOIDC, error) {
	return m.discoverCached(false)
}

func (m *OIDCManager) discoverCached(forceRefresh bool) (*discoveredOIDC, error) {
	if !forceRefresh {
		m.discMu.Lock()
		if m.discCache != nil && time.Since(m.discCachedAt) < oidcDiscoveryTTL {
			cached := m.discCache
			m.discMu.Unlock()
			return cached, nil
		}
		m.discMu.Unlock()
	}
	disc, err := m.discoverUncached()
	if err != nil {
		return nil, err
	}
	m.discMu.Lock()
	m.discCache = disc
	m.discCachedAt = time.Now()
	m.discMu.Unlock()
	return disc, nil
}

func (m *OIDCManager) discoverUncached() (*discoveredOIDC, error) {
	discoveryURL := strings.TrimRight(m.config.Issuer, "/") + "/.well-known/openid-configuration"
	if err := validateOIDCEndpoint("OIDC discovery URL", discoveryURL); err != nil {
		return nil, err
	}
	var meta oidcProviderMetadata
	if err := oidcGetJSON(m.httpClient, discoveryURL, &meta); err != nil {
		return nil, err
	}
	if meta.AuthorizationEndpoint == "" || meta.JWKSURI == "" ||
		meta.ResponseTypesSupported == nil || meta.SubjectTypesSupported == nil ||
		meta.IDTokenSigningAlgs == nil || meta.TokenEndpoint == nil {
		return nil, errors.New("OIDC provider metadata lacks required fields")
	}
	if meta.Issuer != m.config.Issuer {
		return nil, fmt.Errorf("unexpected issuer %q (expected %q)", meta.Issuer, m.config.Issuer)
	}
	if err := validateOIDCEndpoint("authorization_endpoint", meta.AuthorizationEndpoint); err != nil {
		return nil, err
	}
	if err := validateOIDCEndpoint("token_endpoint", *meta.TokenEndpoint); err != nil {
		return nil, err
	}
	if err := validateOIDCEndpoint("jwks_uri", meta.JWKSURI); err != nil {
		return nil, err
	}
	var jwks struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := oidcGetJSON(m.httpClient, meta.JWKSURI, &jwks, "application/jwk-set+json"); err != nil {
		return nil, err
	}
	var keys []oidcJWK
	for _, raw := range jwks.Keys {
		var k oidcJWK
		if json.Unmarshal(raw, &k) == nil {
			keys = append(keys, k)
		}
	}
	secretPost := false
	if meta.TokenEndpointAuthMethods != nil {
		switch {
		case slices.Contains(*meta.TokenEndpointAuthMethods, "client_secret_post"):
			secretPost = true
		case slices.Contains(*meta.TokenEndpointAuthMethods, "client_secret_basic"):
			secretPost = false
		default:
			return nil, errors.New("OIDC provider supports neither client_secret_post nor client_secret_basic")
		}
	}
	return &discoveredOIDC{
		config:     m.config,
		metadata:   meta,
		keys:       keys,
		secretPost: secretPost,
		http:       m.httpClient,
	}, nil
}

func (d *discoveredOIDC) authorizeURL(state, challenge, nonce string) string {
	v := url.Values{}
	v.Set("response_type", "code")
	v.Set("client_id", d.config.ClientID)
	v.Set("state", state)
	v.Set("code_challenge", challenge)
	v.Set("code_challenge_method", "S256")
	v.Set("redirect_uri", d.config.RedirectURL)
	v.Set("scope", "openid profile email")
	v.Set("nonce", nonce)
	ep := d.metadata.AuthorizationEndpoint
	if strings.Contains(ep, "?") {
		return ep + "&" + v.Encode()
	}
	return ep + "?" + v.Encode()
}

type oidcAudiences []string

func (a *oidcAudiences) UnmarshalJSON(raw []byte) error {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		*a = oidcAudiences{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

type oidcIDToken struct {
	header struct {
		Alg  string           `json:"alg"`
		Kid  *string          `json:"kid"`
		Typ  *string          `json:"typ"`
		Cty  *string          `json:"cty"`
		Crit *json.RawMessage `json:"crit"`
	}
	claims struct {
		Iss   *string        `json:"iss"`
		Aud   *oidcAudiences `json:"aud"`
		Exp   *json.Number   `json:"exp"`
		Iat   *json.Number   `json:"iat"`
		Sub   *string        `json:"sub"`
		Nonce         *string        `json:"nonce"`
		Email         *string        `json:"email"`
		EmailVerified *bool          `json:"email_verified"`
	}
	signingInput []byte
	signature    []byte
}

func parseOIDCIDToken(raw string) (*oidcIDToken, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errors.New("ID token is not a signed JWT")
	}
	hJSON, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	cJSON, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, err3 := base64.RawURLEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, errors.New("ID token is not valid base64url")
	}
	tok := &oidcIDToken{
		signingInput: []byte(parts[0] + "." + parts[1]),
		signature:    sig,
	}
	if err := json.Unmarshal(hJSON, &tok.header); err != nil || tok.header.Alg == "" {
		return nil, errors.New("unreadable ID token header")
	}
	dec := json.NewDecoder(bytes.NewReader(cJSON))
	dec.UseNumber()
	if err := dec.Decode(&tok.claims); err != nil {
		return nil, errors.New("unreadable ID token claims")
	}
	c := tok.claims
	if c.Iss == nil || c.Aud == nil || c.Exp == nil || c.Iat == nil || c.Sub == nil {
		return nil, errors.New("ID token missing required claims")
	}
	if _, err := c.Exp.Float64(); err != nil {
		return nil, errors.New("ID token exp is not a number")
	}
	return tok, nil
}

func (d *discoveredOIDC) exchangeCode(code, verifier string) (*oidcIDToken, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("code_verifier", verifier)
	form.Set("redirect_uri", d.config.RedirectURL)
	if d.secretPost {
		form.Set("client_id", d.config.ClientID)
		form.Set("client_secret", d.config.ClientSecret)
	}
	req, err := http.NewRequest(http.MethodPost, *d.metadata.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "mbx-web")
	if !d.secretPost {
		cred := url.QueryEscape(d.config.ClientID) + ":" + url.QueryEscape(d.config.ClientSecret)
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(cred)))
	}
	res, err := d.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, oidcBodyLimit+1))
	if err != nil {
		return nil, err
	}
	if len(body) > oidcBodyLimit || res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token endpoint returned HTTP %d", res.StatusCode)
	}
	var payload struct {
		AccessToken *string `json:"access_token"`
		TokenType   *string `json:"token_type"`
		IDToken     *string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if payload.AccessToken == nil || payload.TokenType == nil || payload.IDToken == nil {
		return nil, errors.New("token response missing required token fields")
	}
	return parseOIDCIDToken(*payload.IDToken)
}

func (d *discoveredOIDC) verifyIDToken(tok *oidcIDToken, nonce string, now time.Time) error {
	h := tok.header
	if h.Typ != nil {
		typ := strings.ToLower(*h.Typ)
		if !strings.Contains(typ, "/") {
			typ = "application/" + typ
		}
		if typ != "application/jwt" && typ != "application/jose" {
			return errors.New("unexpected JWT type")
		}
	}
	if h.Cty != nil || h.Crit != nil {
		return errors.New("unsupported JWT header field")
	}
	c := tok.claims
	if *c.Iss != d.config.Issuer {
		return errors.New("issuer mismatch")
	}
	aud := *c.Aud
	if !slices.Contains(aud, d.config.ClientID) {
		return errors.New("audience mismatch")
	}
	for _, a := range aud {
		if a != d.config.ClientID {
			return fmt.Errorf("untrusted audience %q", a)
		}
	}
	if !slices.Contains(*d.metadata.IDTokenSigningAlgs, h.Alg) {
		return fmt.Errorf("signing algorithm %q not allowed", h.Alg)
	}
	if err := d.verifySignature(tok); err != nil {
		return err
	}
	exp, _ := c.Exp.Float64()
	if float64(now.UnixNano())/1e9 >= exp {
		return errors.New("ID token expired")
	}
	if c.Nonce == nil {
		return errors.New("missing nonce")
	}
	got := sha256.Sum256([]byte(*c.Nonce))
	want := sha256.Sum256([]byte(nonce))
	if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		return errors.New("nonce mismatch")
	}
	return nil
}

func (d *discoveredOIDC) verifySignature(tok *oidcIDToken) error {
	alg := tok.header.Alg
	if alg == "HS256" {
		mac := hmac.New(sha256.New, []byte(d.config.ClientSecret))
		mac.Write(tok.signingInput)
		if !hmac.Equal(mac.Sum(nil), tok.signature) {
			return errors.New("invalid HS256 signature")
		}
		return nil
	}
	ktyMap := map[string]string{"EdDSA": "OKP", "RS256": "RSA", "ES256": "EC"}
	kty, ok := ktyMap[alg]
	if !ok {
		return fmt.Errorf("unsupported algorithm %q", alg)
	}
	var matches []oidcJWK
	for _, k := range d.keys {
		if tok.header.Kid != nil && *tok.header.Kid != k.Kid {
			continue
		}
		if (k.Use != "" && k.Use != "sig") || k.Kty != kty || (k.Alg != "" && k.Alg != alg) {
			continue
		}
		matches = append(matches, k)
	}
	if len(matches) != 1 {
		return fmt.Errorf("expected 1 matching JWK, found %d", len(matches))
	}
	k := matches[0]
	switch alg {
	case "EdDSA":
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || k.Crv != "Ed25519" || len(x) != ed25519.PublicKeySize {
			return errors.New("unusable Ed25519 JWK")
		}
		if !ed25519.Verify(ed25519.PublicKey(x), tok.signingInput, tok.signature) {
			return errors.New("invalid EdDSA signature")
		}
	case "RS256":
		nBytes, err1 := base64.RawURLEncoding.DecodeString(k.N)
		eBytes, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(eBytes) == 0 || len(eBytes) > 4 {
			return errors.New("unusable RSA JWK")
		}
		e := 0
		for _, b := range eBytes {
			e = e<<8 | int(b)
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: e}
		sum := sha256.Sum256(tok.signingInput)
		if rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], tok.signature) != nil {
			return errors.New("invalid RS256 signature")
		}
	case "ES256":
		x, err1 := base64.RawURLEncoding.DecodeString(k.X)
		y, err2 := base64.RawURLEncoding.DecodeString(k.Y)
		if err1 != nil || err2 != nil || k.Crv != "P-256" || len(x) != 32 || len(y) != 32 || len(tok.signature) != 64 {
			return errors.New("unusable ES256 JWK or signature")
		}
		uncompressed := make([]byte, 1+len(x)+len(y))
		uncompressed[0] = 0x04
		copy(uncompressed[1:], x)
		copy(uncompressed[1+len(x):], y)
		if _, err := ecdh.P256().NewPublicKey(uncompressed); err != nil {
			return errors.New("unusable ES256 JWK")
		}
		pub := &ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(x),
			Y:     new(big.Int).SetBytes(y),
		}
		sum := sha256.Sum256(tok.signingInput)
		r := new(big.Int).SetBytes(tok.signature[:32])
		s := new(big.Int).SetBytes(tok.signature[32:])
		if !ecdsa.Verify(pub, sum[:], r, s) {
			return errors.New("invalid ES256 signature")
		}
	}
	return nil
}

func randomBase64URL(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func (s *server) clearOIDCFlowCookie(w http.ResponseWriter, r *http.Request) {
	secure := isSecureRequest(r) || (s.oidc != nil && s.oidc.config.usesSecureCookie())
	http.SetCookie(w, &http.Cookie{
		Name:     oidcFlowCookieName,
		Value:    "",
		Path:     "/auth/oidc/callback",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
		MaxAge:   -1,
	})
}

func (s *server) handleOIDCStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.oidc == nil {
		http.Redirect(w, r, "/?local=1", http.StatusSeeOther)
		return
	}
	disc, err := s.oidc.discover()
	if err != nil {
		log.Printf("oidc discovery failed: %v", err)
		http.Redirect(w, r, "/?local=1&auth_error=provider_unavailable", http.StatusSeeOther)
		return
	}
	verifier, err1 := randomBase64URL(32)
	state, err2 := randomBase64URL(16)
	nonce, err3 := randomBase64URL(16)
	flowToken, err4 := randomBase64URL(24)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		http.Redirect(w, r, "/?local=1&auth_error=start_failed", http.StatusSeeOther)
		return
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	s.oidc.storeFlow(state, flowToken, nonce, verifier, time.Now())

	secure := isSecureRequest(r) || s.oidc.config.usesSecureCookie()
	http.SetCookie(w, &http.Cookie{
		Name:     oidcFlowCookieName,
		Value:    flowToken,
		Path:     "/auth/oidc/callback",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
		MaxAge:   int(oidcFlowTTL.Seconds()),
	})
	http.Redirect(w, r, disc.authorizeURL(state, challenge, nonce), http.StatusSeeOther)
}

func (s *server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	defer s.clearOIDCFlowCookie(w, r)

	if s.oidc == nil {
		http.Redirect(w, r, "/?local=1&auth_error=oidc_disabled", http.StatusSeeOther)
		return
	}
	q := r.URL.Query()
	if len(q["code"]) > 1 || len(q["state"]) > 1 || len(q["error"]) > 1 {
		http.Redirect(w, r, "/?local=1&auth_error=invalid_response", http.StatusSeeOther)
		return
	}
	if q.Get("error") != "" {
		http.Redirect(w, r, "/?local=1&auth_error=login_cancelled", http.StatusSeeOther)
		return
	}
	code := q.Get("code")
	state := q.Get("state")
	if code == "" || state == "" {
		http.Redirect(w, r, "/?local=1&auth_error=invalid_response", http.StatusSeeOther)
		return
	}
	flowCookie, err := r.Cookie(oidcFlowCookieName)
	if err != nil || flowCookie.Value == "" {
		http.Redirect(w, r, "/?local=1&auth_error=flow_expired", http.StatusSeeOther)
		return
	}
	pending, ok := s.oidc.takeFlow(state, flowCookie.Value, time.Now())
	if !ok {
		http.Redirect(w, r, "/?local=1&auth_error=flow_expired", http.StatusSeeOther)
		return
	}
	disc, err := s.oidc.discover()
	if err != nil {
		log.Printf("oidc callback discovery failed: %v", err)
		http.Redirect(w, r, "/?local=1&auth_error=provider_unavailable", http.StatusSeeOther)
		return
	}
	idTok, err := disc.exchangeCode(code, pending.PKCEVerifier)
	if err != nil {
		log.Printf("oidc token exchange failed: %v", err)
		http.Redirect(w, r, "/?local=1&auth_error=exchange_failed", http.StatusSeeOther)
		return
	}
	if err := disc.verifyIDToken(idTok, pending.Nonce, time.Now()); err != nil {
		// Retry once with a fresh JWKS/discovery fetch in case the provider rotated signing keys.
		if refreshed, rerr := s.oidc.discoverCached(true); rerr == nil {
			err = refreshed.verifyIDToken(idTok, pending.Nonce, time.Now())
		}
		if err != nil {
			log.Printf("oidc ID token verify failed: %v", err)
			http.Redirect(w, r, "/?local=1&auth_error=verify_failed", http.StatusSeeOther)
			return
		}
	}
	sub := *idTok.claims.Sub
	if !s.oidc.config.permits(sub, idTok.claims.Email, idTok.claims.EmailVerified) {
		log.Printf("oidc login refused for subject %q", sub)
		http.Redirect(w, r, "/?local=1&auth_error=not_allowed", http.StatusSeeOther)
		return
	}
	cookieVal, err := s.auth.mintOIDCSessionCookie(time.Now().Add(30 * 24 * time.Hour))
	if err != nil {
		http.Redirect(w, r, "/?local=1&auth_error=session_failed", http.StatusSeeOther)
		return
	}
	secure := isSecureRequest(r) || s.oidc.config.usesSecureCookie()
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    cookieVal,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
		MaxAge:   30 * 24 * 60 * 60,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
