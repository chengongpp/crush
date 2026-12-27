package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/agent"
	"github.com/charmbracelet/crush/internal/bot"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

func TestBotServerEndpoints(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cfg, err := config.Load(ctx, t.TempDir(), t.TempDir(), false)
	require.NoError(t, err)

	srv := NewServer(cfg, "tcp", "127.0.0.1:0")
	srv.SetLogger(slog.Default())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer func() { _ = srv.Shutdown(ctx) }()

	// Without SetBot, /v1/bot/status returns 503.
	resp, err := http.Get(ts.URL + "/v1/bot/status")
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	resp.Body.Close()

	// Attach Bot service with a mock model provider.
	botSvc, err := bot.NewService(ctx, srv.Backend(), bot.Options{
		HomeDir:      t.TempDir(),
		HelperAgents: true,
		ReviewChecks: true,
		ModelProvider: func(context.Context) (agent.Model, error) {
			return agent.Model{
				CatwalkCfg: catwalk.Model{ID: "mock", ContextWindow: 200_000, DefaultMaxTokens: 16_000},
				ModelCfg:   config.SelectedModel{Provider: "mock", Model: "mock"},
			}, nil
		},
	})
	require.NoError(t, err)
	srv.SetBot(botSvc)

	// GET /v1/bot/status returns 200 with main session & budget layers.
	resp, err = http.Get(ts.URL + "/v1/bot/status")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var status bot.StatusSnapshot
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&status))
	resp.Body.Close()
	require.NotEmpty(t, status.MainSessionID)
	require.NotEmpty(t, status.SegmentID)
	require.Greater(t, status.Budget.SoftLine, 0)

	// POST /v1/bot/spaces creates a space; PUT /v1/bot/spaces/{id}/context enforces revision locking.
	spaceBody, _ := json.Marshal(map[string]any{"name": "API 测试事项", "goal": "验证 HTTP 端点"})
	resp, err = http.Post(ts.URL+"/v1/bot/spaces", "application/json", bytes.NewReader(spaceBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var createdSpace struct {
		ID              string `json:"id"`
		ContextRevision string `json:"context_revision"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&createdSpace))
	resp.Body.Close()
	require.NotEmpty(t, createdSpace.ID)

	// Stale revision returns 409 Conflict.
	badCtx, _ := json.Marshal(map[string]any{"revision": "stale-rev", "summary": "## 最新进展\nhello"})
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/bot/spaces/"+createdSpace.ID+"/context", bytes.NewReader(badCtx))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	resp.Body.Close()

	// Valid revision succeeds.
	goodCtx, _ := json.Marshal(map[string]any{"revision": createdSpace.ContextRevision, "summary": "## 最新进展\n通过"})
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/v1/bot/spaces/"+createdSpace.ID+"/context", bytes.NewReader(goodCtx))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()

	// POST /v1/bot/ledger adds a user constraint.
	ledgerBody, _ := json.Marshal(map[string]any{"kind": "constraint", "scope": "global", "text": "保持响应简洁"})
	resp, err = http.Post(ts.URL+"/v1/bot/ledger", "application/json", bytes.NewReader(ledgerBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()

	// GET /v1/bot/events streams SSE cleanly even when loggingHandler wraps ResponseWriter.
	sseCtx, cancelSSE := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSSE()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/bot/events", nil)
	require.NoError(t, err)
	sseResp, err := http.DefaultClient.Do(sseReq)
	require.NoError(t, err)
	defer sseResp.Body.Close()
	require.Equal(t, http.StatusOK, sseResp.StatusCode)
	require.Equal(t, "text/event-stream", sseResp.Header.Get("Content-Type"))

	// POST /v1/bot/reset performs zero-LLM manual context reset and emits context_reset on SSE.
	resp, err = http.Post(ts.URL+"/v1/bot/reset", "application/json", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var resetBody struct {
		SegmentID string `json:"segment_id"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&resetBody))
	resp.Body.Close()

	scanner := bufio.NewScanner(sseResp.Body)
	var gotReset bot.Event
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev bot.Event
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil && ev.Type == bot.EventContextReset {
			gotReset = ev
			break
		}
	}
	require.Equal(t, bot.EventContextReset, gotReset.Type)
	require.Equal(t, resetBody.SegmentID, gotReset.SegmentID)
	cancelSSE()

	// POST /v1/bot/backup creates online backup snapshot.
	resp, err = http.Post(ts.URL+"/v1/bot/backup", "application/json", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()
}
