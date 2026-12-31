package aiview

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"net/http"
)

//go:embed viewer.js
var viewerJSBytes []byte

var viewerJSETag = func() string {
	sum := sha256.Sum256(viewerJSBytes)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}()

// ViewerJS returns the embedded vanilla ES module bytes.
func ViewerJS() []byte {
	return viewerJSBytes
}

// ViewerJSETag returns a weak-free quoted SHA-256 prefix ETag for ViewerJS.
func ViewerJSETag() string {
	return viewerJSETag
}

// ServeViewerJS serves the embedded viewer.js with ETag validation and nosniff.
func ServeViewerJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", viewerJSETag)
	if r.Header.Get("If-None-Match") == viewerJSETag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(viewerJSBytes)
}
