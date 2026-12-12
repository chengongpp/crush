package server

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

// TestCrossOriginHandler guards the TCP API against DNS rebinding and
// cross-site browser requests while leaving local clients and sockets alone.
func TestCrossOriginHandler(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, network, host string
		header              http.Header
		want                int
	}{
		{"dns rebinding", "tcp", "rebind.attacker.example:4141", http.Header{"Sec-Fetch-Site": {"same-origin"}}, http.StatusForbidden},
		{"cross-site origin", "tcp", "127.0.0.1:4141", http.Header{"Origin": {"https://evil.example"}}, http.StatusForbidden},
		{"cross-site metadata", "tcp", "127.0.0.1:4141", http.Header{"Sec-Fetch-Site": {"cross-site"}}, http.StatusForbidden},
		{"listen host", "tcp", "devbox.example:4141", nil, http.StatusOK},
		{"ip literal", "tcp", "[::1]:4141", nil, http.StatusOK},
		{"unix socket", "unix", "%2Ftmp%2Fcrush-test.sock", nil, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := NewServer(nil, tc.network, "devbox.example:4141")
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/health", nil)
			req.Host = tc.host
			maps.Copy(req.Header, tc.header)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			require.Equal(t, tc.want, rec.Code)
		})
	}
}

// TestCrossOriginHandlerAllowedHosts guards that a name configured with
// --allow-host or options.allowed_hosts passes the Host check, port or not,
// while other names still do not.
func TestCrossOriginHandlerAllowedHosts(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, host string
		want       int
	}{
		{"configured name", "crush.example.com", http.StatusOK},
		{"configured name with port", "crush.example.com:8443", http.StatusOK},
		{"configured name different case", "Crush.Example.COM", http.StatusOK},
		{"configured name with trailing port mismatch", "crush.example.com:9000", http.StatusOK},
		{"sibling name", "evil.example.com", http.StatusForbidden},
		{"suffix of configured name", "xcrush.example.com", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := NewServer(nil, "tcp", "0.0.0.0:4141")
			srv.AllowHosts("crush.example.com", "  crush.lan:8080  ", "")
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/health", nil)
			req.Host = tc.host
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			require.Equal(t, tc.want, rec.Code)
		})
	}
}

// TestCrossOriginHandlerConfiguredAllowedHosts guards that the config
// option reaches the Host check.
func TestCrossOriginHandlerConfiguredAllowedHosts(t *testing.T) {
	t.Parallel()

	cfg := config.NewTestStore(&config.Config{
		Options: &config.Options{AllowedHosts: []string{"crush.internal"}},
	})
	srv := NewServer(cfg, "tcp", "0.0.0.0:4141")
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/health", nil)
	req.Host = "crush.internal"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
}
