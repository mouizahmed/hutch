package webui

import (
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
)

//go:embed all:dist
var distFS embed.FS

func init() {
	_ = mime.AddExtensionType(".wasm", "application/wasm")
	_ = mime.AddExtensionType(".webmanifest", "application/manifest+json")
}

// Icon is Hutch's, as a PNG.
func Icon() []byte {
	b, _ := distFS.ReadFile("dist/icon-512.png")
	return b
}

// Handler serves the embedded Hutch Web Console SPA with strict CSP headers
// and immutable caching on content-hashed /assets/* files. Unknown /v1/ and
// /mcp routes return 404 rather than falling back to index.html.
func Handler() http.Handler {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		return http.NotFoundHandler()
	}
	fileServer := http.FileServer(http.FS(sub))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/v1/") || p == "/v1" || p == "/mcp" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")

		clean := strings.TrimPrefix(path.Clean("/"+p), "/")
		if clean == "" {
			clean = "index.html"
		}
		if info, statErr := fs.Stat(sub, clean); statErr == nil && !info.IsDir() {
			switch {
			case strings.HasPrefix(clean, "assets/"):
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			case clean == "sw.js":
				// The browser checks the service worker for updates with
				// every navigation; it must come back here to do so.
				w.Header().Set("Cache-Control", "no-cache")
			default:
				w.Header().Set("Cache-Control", "no-store")
			}
			fileServer.ServeHTTP(w, r)
			return
		}

		data, readErr := fs.ReadFile(sub, "index.html")
		if readErr != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	})
}
