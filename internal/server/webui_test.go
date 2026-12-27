package server

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEmbeddedWebUI(t *testing.T) {
	t.Parallel()

	srv := NewServer(nil, "tcp", "127.0.0.1:4141")
	require.NoError(t, srv.RequireToken(testToken))

	// Root Web UI HTML must load without auth so the browser can render the
	// native API key prompt and then authenticate /v1 requests with Bearer token.
	t.Run("root index serves html without token", func(t *testing.T) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		req.Host = "127.0.0.1:4141"
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Header().Get("Content-Type"), "text/html")

		var body string
		if rec.Header().Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(rec.Body)
			require.NoError(t, err)
			defer gz.Close()
			raw, err := io.ReadAll(gz)
			require.NoError(t, err)
			body = string(raw)
		} else {
			body = rec.Body.String()
		}
		require.Contains(t, body, "composeApp.js")
	})

	// Non-gzip clients receive transparently decompressed HTML.
	t.Run("root index decompresses when client omits gzip", func(t *testing.T) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		req.Host = "127.0.0.1:4141"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Get("Content-Encoding"))
		require.Contains(t, rec.Body.String(), "composeApp.js")
	})

	// WASM assets must carry application/wasm MIME type.
	t.Run("composeApp.js serves javascript", func(t *testing.T) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/composeApp.js", nil)
		req.Host = "127.0.0.1:4141"
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.True(t, strings.Contains(rec.Header().Get("Content-Type"), "javascript"))
	})

	// POST to root or unknown /v1 routes must still be rejected with 401 when unauthenticated.
	t.Run("unknown v1 and non-GET root remain protected", func(t *testing.T) {
		for _, tc := range []struct {
			method, path string
		}{
			{http.MethodGet, "/v1/nope"},
			{http.MethodPost, "/v1/nope"},
			{http.MethodPost, "/"},
		} {
			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil)
			req.Host = "127.0.0.1:4141"
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s", tc.method, tc.path)
		}
	})
}
