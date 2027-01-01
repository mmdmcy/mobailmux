package main

import (
	"net/url"
	"strings"
)

const openURLMessagePrefix = "mbx-app:open-url:"

// parseOpenURLMessage validates a raw webview message requesting that the OS
// default browser open an http(s) URL. Messages from child iframes (such as
// sandboxed HTML previews) and non-http(s) or credentialed URLs are rejected.
func parseOpenURLMessage(message string, isMainFrame bool) (string, bool) {
	if !isMainFrame || !strings.HasPrefix(message, openURLMessagePrefix) {
		return "", false
	}
	raw := strings.TrimSpace(strings.TrimPrefix(message, openURLMessagePrefix))
	if raw == "" {
		return "", false
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.User != nil {
		return "", false
	}
	return u.String(), true
}

// externalLinkBridgeJS forwards target="_blank" link clicks and window.open
// calls inside native web views (WKWebView, WebKitGTK, WebView2) to Go's
// RawMessageHandler so they open in the system browser instead of silently
// doing nothing. Authenticated /api/files/open links are resolved via
// /api/files/preview first so the external browser receives a cookie-free
// scoped /p/{token}/... preview URL.
const externalLinkBridgeJS = `(function(){
  if (window.__mbxAppLinkBridge) return;
  window.__mbxAppLinkBridge = true;
  function postExternal(msg) {
    try {
      if (window.webkit && window.webkit.messageHandlers && window.webkit.messageHandlers.external && typeof window.webkit.messageHandlers.external.postMessage === "function") {
        window.webkit.messageHandlers.external.postMessage(msg);
        return true;
      }
      if (window.chrome && window.chrome.webview && typeof window.chrome.webview.postMessage === "function") {
        window.chrome.webview.postMessage(msg);
        return true;
      }
    } catch (_) {}
    return false;
  }
  function openExternalURL(rawHref) {
    if (!rawHref) return false;
    var u;
    try {
      u = new URL(rawHref, window.location.href);
    } catch (_) {
      return false;
    }
    if (u.protocol !== "http:" && u.protocol !== "https:") return false;
    if (u.origin === window.location.origin && u.pathname === "/api/files/open") {
      fetch("/api/files/preview" + u.search, { credentials: "same-origin" })
        .then(function(r) { return r.ok ? r.json() : null; })
        .then(function(d) {
          var target = (d && d.preview_url) ? new URL(d.preview_url, window.location.href).toString() : u.toString();
          postExternal("mbx-app:open-url:" + target);
        })
        .catch(function() {
          postExternal("mbx-app:open-url:" + u.toString());
        });
      return true;
    }
    return postExternal("mbx-app:open-url:" + u.toString());
  }
  document.addEventListener("click", function(e) {
    if (e.defaultPrevented || e.button !== 0) return;
    var el = e.target;
    if (!el || typeof el.closest !== "function") return;
    var a = el.closest("a[href]");
    if (!a || a.hasAttribute("download")) return;
    if ((a.getAttribute("target") || "").toLowerCase() !== "_blank") return;
    var rawHref = a.getAttribute("href");
    if (!rawHref || rawHref === "#") return;
    if (openExternalURL(rawHref)) {
      e.preventDefault();
      e.stopPropagation();
    }
  }, true);
  var origOpen = window.open;
  window.open = function(url, target, features) {
    if (url && openExternalURL(String(url))) return null;
    return origOpen ? origOpen.call(window, url, target, features) : null;
  };
})();`
