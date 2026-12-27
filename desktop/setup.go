package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"strings"
	"time"
)

type setupHandler struct {
	configPath    string
	localURL      string
	initialURL    string
	csrfToken     string
	healthChecker func(ctx context.Context, baseURL string) bool
}

type setupViewData struct {
	CSRFToken  string
	ConfigPath string
	LocalURL   string
	URLValue   string
	ErrorMsg   string
}

var setupPageTmpl = template.Must(template.New("setup").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Connect Mobailmux</title>
<style>
  :root { color-scheme: dark; }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    min-height: 100vh;
    display: grid;
    place-items: center;
    padding: 24px;
    background: #0f1115;
    color: #e6ebf5;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
  }
  .card {
    width: 100%;
    max-width: 480px;
    background: #171a21;
    border: 1px solid #2a303c;
    border-radius: 14px;
    padding: 28px;
  }
  h1 { margin: 0 0 8px; font-size: 20px; font-weight: 600; }
  p { margin: 0 0 18px; color: #9aa4b5; font-size: 14px; line-height: 1.5; }
  label { display: block; font-size: 13px; font-weight: 500; margin-bottom: 6px; }
  input[type="url"] {
    width: 100%;
    padding: 11px 12px;
    border-radius: 9px;
    border: 1px solid #353d4d;
    background: #0f1115;
    color: #e6ebf5;
    font-size: 14px;
    outline: none;
  }
  input[type="url"]:focus { border-color: #5b8cff; }
  .error {
    margin: 12px 0 0;
    padding: 10px 12px;
    border-radius: 8px;
    background: rgba(239, 68, 68, 0.14);
    border: 1px solid rgba(239, 68, 68, 0.4);
    color: #fca5a5;
    font-size: 13px;
  }
  .actions {
    display: flex;
    gap: 10px;
    margin-top: 16px;
  }
  button {
    flex: 1;
    padding: 10px 14px;
    border-radius: 9px;
    border: 1px solid transparent;
    font-size: 14px;
    font-weight: 600;
    cursor: pointer;
  }
  .primary { background: #3b82f6; color: #ffffff; }
  .primary:hover { background: #2563eb; }
  .secondary { background: #222733; color: #d5dce8; border-color: #353d4d; }
  .secondary:hover { background: #2b3140; }
  .meta {
    margin-top: 18px;
    padding-top: 14px;
    border-top: 1px solid #262c38;
    color: #7d8799;
    font-size: 12px;
    line-height: 1.5;
    word-break: break-all;
  }
  code { color: #c7d2e5; }
</style>
</head>
<body>
  <main class="card">
    <h1>Connect to Mobailmux</h1>
    <p>No local <code>mbx-web</code> answered at <code>{{.LocalURL}}</code>. Enter the URL of your <code>mbx-web</code> server to save and open it.</p>
    <form method="post" action="/save">
      <input type="hidden" name="csrf" value="{{.CSRFToken}}">
      <label for="url">Server URL</label>
      <input id="url" name="url" type="url" required autofocus placeholder="https://host.example:8462/" value="{{.URLValue}}">
      {{if .ErrorMsg}}<div class="error">{{.ErrorMsg}}</div>{{end}}
      <div class="actions">
        <button class="primary" type="submit">Save &amp; Connect</button>
        <button class="secondary" type="submit" formaction="/retry-local" formnovalidate>Retry local</button>
      </div>
    </form>
    <div class="meta">
      Saved to <code>{{.ConfigPath}}</code>.<br>
      You can also pass <code>--url URL</code> or set <code>MBX_APP_URL</code>.
    </div>
  </main>
</body>
</html>
`))

func newCSRFToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (h *setupHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	switch r.URL.Path {
	case "/":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h.render(w, http.StatusOK, h.initialURL, "")
	case "/save":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseForm(); err != nil {
			h.render(w, http.StatusBadRequest, "", "Invalid form submission.")
			return
		}
		if !h.validCSRF(r.FormValue("csrf")) {
			http.Error(w, "invalid session token", http.StatusForbidden)
			return
		}
		rawURL := strings.TrimSpace(r.FormValue("url"))
		cleanURL, err := ValidateURL(rawURL)
		if err != nil {
			h.render(w, http.StatusBadRequest, rawURL, err.Error())
			return
		}
		if err := SaveConfig(h.configPath, Config{URL: cleanURL}); err != nil {
			h.render(w, http.StatusInternalServerError, cleanURL, fmt.Sprintf("Could not save config: %v", err))
			return
		}
		http.Redirect(w, r, cleanURL, http.StatusSeeOther)
	case "/retry-local":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseForm(); err != nil {
			h.render(w, http.StatusBadRequest, "", "Invalid form submission.")
			return
		}
		if !h.validCSRF(r.FormValue("csrf")) {
			http.Error(w, "invalid session token", http.StatusForbidden)
			return
		}
		checker := h.healthChecker
		if checker == nil {
			checker = func(ctx context.Context, u string) bool {
				return ProbeHealth(ctx, u, nil)
			}
		}
		if checker(r.Context(), h.localURL) {
			http.Redirect(w, r, h.localURL, http.StatusSeeOther)
			return
		}
		h.render(w, http.StatusServiceUnavailable, h.initialURL, fmt.Sprintf("Still no mbx-web answering at %s. Start mbx-web or enter a remote URL.", h.localURL))
	default:
		http.NotFound(w, r)
	}
}

func (h *setupHandler) validCSRF(got string) bool {
	return len(got) > 0 && subtle.ConstantTimeCompare([]byte(got), []byte(h.csrfToken)) == 1
}

func (h *setupHandler) render(w http.ResponseWriter, status int, urlVal, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = setupPageTmpl.Execute(w, setupViewData{
		CSRFToken:  h.csrfToken,
		ConfigPath: h.configPath,
		LocalURL:   h.localURL,
		URLValue:   urlVal,
		ErrorMsg:   errMsg,
	})
}

func startSetupServer(h *setupHandler) (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	stop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
	return "http://" + ln.Addr().String() + "/", stop, nil
}
