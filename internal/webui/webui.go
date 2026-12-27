package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
)

//go:embed all:dist
var embeddedFS embed.FS

var (
	distOnce sync.Once
	distRoot fs.FS
	etagMap  map[string]string
)

func initDist() {
	distOnce.Do(func() {
		sub, err := fs.Sub(embeddedFS, "dist")
		if err != nil {
			panic("webui: missing embedded dist directory: " + err.Error())
		}
		distRoot = sub
		etagMap = make(map[string]string)
		_ = fs.WalkDir(distRoot, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			data, readErr := fs.ReadFile(distRoot, p)
			if readErr != nil {
				return nil
			}
			sum := sha256.Sum256(data)
			etagMap[p] = `"` + hex.EncodeToString(sum[:12]) + `"`
			return nil
		})
	})
}

// Handler returns an [http.Handler] serving the embedded CrushDroid Compose
// Multiplatform Web UI. Pre-compressed `.gz` assets are served directly when
// the client accepts gzip and decompressed transparently otherwise.
func Handler() http.Handler {
	initDist()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		cleanPath := path.Clean("/" + r.URL.Path)
		if strings.HasPrefix(cleanPath, "/v1/") || cleanPath == "/v1" {
			http.NotFound(w, r)
			return
		}

		rel := strings.TrimPrefix(cleanPath, "/")
		if rel == "" {
			rel = "index.html"
		}

		assetPath, isGzipped, found := resolveAsset(rel)
		if !found {
			// Fall back to SPA index.html for extensionless browser navigation.
			if !strings.Contains(path.Base(rel), ".") {
				assetPath, isGzipped, found = resolveAsset("index.html")
				rel = "index.html"
			}
		}
		if !found {
			http.NotFound(w, r)
			return
		}

		data, err := fs.ReadFile(distRoot, assetPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}

		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Type", contentTypeFor(rel))

		if rel == "index.html" {
			w.Header().Set("Cache-Control", "no-cache")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=86400")
		}

		if etag := etagMap[assetPath]; etag != "" {
			w.Header().Set("ETag", etag)
			if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, etag) {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}

		if isGzipped {
			w.Header().Add("Vary", "Accept-Encoding")
			if acceptsGzip(r) {
				w.Header().Set("Content-Encoding", "gzip")
				w.WriteHeader(http.StatusOK)
				if r.Method != http.MethodHead {
					_, _ = w.Write(data)
				}
				return
			}
			// Client does not accept gzip: decompress on the fly.
			gz, gzErr := gzip.NewReader(bytes.NewReader(data))
			if gzErr != nil {
				http.Error(w, "failed to decompress asset", http.StatusInternalServerError)
				return
			}
			defer gz.Close()
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = io.Copy(w, gz)
			}
			return
		}

		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	})
}

func resolveAsset(rel string) (assetPath string, isGzipped bool, ok bool) {
	if _, err := fs.Stat(distRoot, rel+".gz"); err == nil {
		return rel + ".gz", true, true
	}
	if info, err := fs.Stat(distRoot, rel); err == nil && !info.IsDir() {
		return rel, false, true
	}
	return "", false, false
}

func acceptsGzip(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip")
}

func contentTypeFor(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	case ".css":
		return "text/css; charset=utf-8"
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".woff2":
		return "font/woff2"
	case ".png":
		return "image/png"
	case ".svg":
		return "image/svg+xml"
	case ".ico":
		return "image/x-icon"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}
