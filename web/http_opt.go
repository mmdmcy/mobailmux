package main

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"sync"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

func acceptsGzip(r *http.Request) bool {
	ae := r.Header.Get("Accept-Encoding")
	if ae == "" {
		return false
	}
	for _, part := range strings.Split(ae, ",") {
		part = strings.TrimSpace(part)
		name, params, hasParams := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		if hasParams {
			for _, p := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
				if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
					v = strings.TrimSpace(v)
					if v == "0" || v == "0.0" || v == "0.00" || v == "0.000" {
						return false
					}
				}
			}
		}
		return true
	}
	return false
}

func shouldBypassGzip(r *http.Request) bool {
	if r.Method == http.MethodHead {
		return true
	}
	p := r.URL.Path
	if p == "/api/health" || strings.HasPrefix(p, "/api/uploads/") || p == "/api/files/raw" || r.Header.Get("Range") != "" || strings.HasSuffix(p, ".png") {
		return true
	}
	if strings.HasPrefix(p, "/api/sessions/") && strings.HasSuffix(p, "/send") {
		return true
	}
	return false
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	decided     bool
	compressing bool
}

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return g.ResponseWriter
}

func (g *gzipResponseWriter) decide(statusCode int) {
	if g.decided {
		return
	}
	g.decided = true
	if statusCode < 200 || statusCode == http.StatusNoContent || statusCode == http.StatusNotModified {
		return
	}
	h := g.Header()
	if h.Get("Content-Encoding") != "" {
		return
	}
	ct := strings.ToLower(h.Get("Content-Type"))
	if strings.HasPrefix(ct, "text/event-stream") ||
		strings.HasPrefix(ct, "image/") ||
		strings.HasPrefix(ct, "video/") ||
		strings.HasPrefix(ct, "audio/") ||
		strings.HasPrefix(ct, "font/") ||
		ct == "application/wasm" {
		return
	}
	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(g.ResponseWriter)
	g.gz = gz
	g.compressing = true
}

func (g *gzipResponseWriter) WriteHeader(statusCode int) {
	g.decide(statusCode)
	g.ResponseWriter.WriteHeader(statusCode)
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.decided {
		if g.Header().Get("Content-Type") == "" {
			g.Header().Set("Content-Type", http.DetectContentType(p))
		}
		g.decide(http.StatusOK)
	}
	if g.compressing && g.gz != nil {
		return g.gz.Write(p)
	}
	return g.ResponseWriter.Write(p)
}

func (g *gzipResponseWriter) Flush() {
	if g.compressing && g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *gzipResponseWriter) close() {
	if g.gz != nil {
		_ = g.gz.Close()
		g.gz.Reset(io.Discard)
		gzipWriterPool.Put(g.gz)
		g.gz = nil
	}
}

func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if shouldBypassGzip(r) || !acceptsGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipResponseWriter{ResponseWriter: w}
		defer gw.close()
		next.ServeHTTP(gw, r)
	})
}

type staticAssetMeta struct {
	etag        string
	gzipETag    string
	contentType string
	rawBody     []byte
	gzipBody    []byte
}

func isPrecompressibleStatic(path string) bool {
	return strings.HasSuffix(path, ".js") ||
		strings.HasSuffix(path, ".css") ||
		strings.HasSuffix(path, ".html") ||
		strings.HasSuffix(path, ".svg") ||
		strings.HasSuffix(path, ".webmanifest")
}

var (
	embeddedStaticOnce   sync.Once
	embeddedStaticAssets map[string]staticAssetMeta
)

func getStaticAssets(sub fs.FS) map[string]staticAssetMeta {
	embeddedStaticOnce.Do(func() {
		embeddedStaticAssets = buildStaticAssets(sub)
	})
	return embeddedStaticAssets
}

func buildStaticAssets(sub fs.FS) map[string]staticAssetMeta {
	assets := make(map[string]staticAssetMeta)
	shellTag := embeddedShellTag()
	_ = fs.WalkDir(sub, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		raw, err := fs.ReadFile(sub, path)
		if err != nil {
			return nil
		}
		if strings.HasSuffix(path, ".html") || strings.HasSuffix(path, ".js") || strings.HasSuffix(path, ".css") {
			text := strings.ReplaceAll(string(raw), shellTokenPlaceholder, shellTag)
			if path == "index.html" {
				bootInline, _ := embeddedBootScript()
				text = strings.Replace(text, bootScriptPlaceholder, bootInline, 1)
			}
			raw = []byte(text)
		}
		sum := sha256.Sum256(raw)
		hashHex := hex.EncodeToString(sum[:8])
		meta := staticAssetMeta{
			etag:    `"` + hashHex + `"`,
			rawBody: raw,
		}
		switch {
		case strings.HasSuffix(path, ".js"):
			meta.contentType = "text/javascript; charset=utf-8"
		case strings.HasSuffix(path, ".css"):
			meta.contentType = "text/css; charset=utf-8"
		case strings.HasSuffix(path, ".html"):
			meta.contentType = "text/html; charset=utf-8"
		case strings.HasSuffix(path, ".svg"):
			meta.contentType = "image/svg+xml"
		case strings.HasSuffix(path, ".png"):
			meta.contentType = "image/png"
		case strings.HasSuffix(path, ".webmanifest"):
			meta.contentType = "application/manifest+json"
		default:
			if len(raw) > 0 {
				meta.contentType = http.DetectContentType(raw)
			}
		}
		if isPrecompressibleStatic(path) && len(raw) >= 256 {
			var buf strings.Builder
			if gz, gerr := gzip.NewWriterLevel(&buf, gzip.BestCompression); gerr == nil {
				_, werr := gz.Write(raw)
				cerr := gz.Close()
				if werr == nil && cerr == nil && buf.Len() < len(raw) {
					meta.gzipBody = []byte(buf.String())
					meta.gzipETag = `"` + hashHex + `-gz"`
				}
			}
		}
		assets[path] = meta
		return nil
	})
	return assets
}

func etagMatches(headerVal, etag string) bool {
	if headerVal == "" || etag == "" {
		return false
	}
	cleanTarget := strings.TrimPrefix(etag, "W/")
	for _, candidate := range strings.Split(headerVal, ",") {
		c := strings.TrimSpace(candidate)
		if c == "*" || c == etag || strings.TrimPrefix(c, "W/") == cleanTarget {
			return true
		}
	}
	return false
}
