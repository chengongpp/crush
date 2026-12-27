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

	// --- Inbox & Peer-Bot Messaging Tests ---

	// Deliver inbound mail from an external system with wake_bot=false (no mock LLM required).
	wakeFalse := false
	inmailPayload, _ := json.Marshal(map[string]any{
		"dedup_key":   "inmail-001",
		"source":      "inmail",
		"sender":      "Alice",
		"sender_kind": "human",
		"subject":     "Release checklist",
		"body":        "Please verify v0.2 artifacts.",
		"priority":    "high",
		"wake_bot":    wakeFalse,
	})
	resp, err = http.Post(ts.URL+"/v1/bot/inbox", "application/json", bytes.NewReader(inmailPayload))
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	var inboxResp struct {
		Message struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"message"`
		Created      bool `json:"created"`
		Deduplicated bool `json:"deduplicated"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&inboxResp))
	resp.Body.Close()
	require.True(t, inboxResp.Created)
	require.False(t, inboxResp.Deduplicated)
	require.Equal(t, "unread", inboxResp.Message.Status)

	// Duplicate (source, dedup_key) returns 200 OK with deduplicated=true and same ID.
	resp, err = http.Post(ts.URL+"/v1/bot/inbox", "application/json", bytes.NewReader(inmailPayload))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var dupResp struct {
		Message struct {
			ID string `json:"id"`
		} `json:"message"`
		Created      bool `json:"created"`
		Deduplicated bool `json:"deduplicated"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&dupResp))
	resp.Body.Close()
	require.False(t, dupResp.Created)
	require.True(t, dupResp.Deduplicated)
	require.Equal(t, inboxResp.Message.ID, dupResp.Message.ID)

	// PUT /v1/bot/inbox/{mid} marks actioned with handled_note.
	updateBody, _ := json.Marshal(map[string]any{"status": "actioned", "handled_note": "Checked by human"})
	req, _ = http.NewRequest(http.MethodPut, ts.URL+"/v1/bot/inbox/"+inboxResp.Message.ID, bytes.NewReader(updateBody))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp.Body.Close()

	// Spin up a second Bot server (Peer Bot B) and test real Bot-to-Bot inbox delivery!
	srvB := NewServer(cfg, "tcp", "127.0.0.1:0")
	tsB := httptest.NewServer(srvB.Handler())
	defer tsB.Close()
	defer func() { _ = srvB.Shutdown(ctx) }()

	botB, err := bot.NewService(ctx, srvB.Backend(), bot.Options{
		Name:    "review-bot",
		SelfURL: tsB.URL,
		HomeDir: t.TempDir(),
	})
	require.NoError(t, err)
	srvB.SetBot(botB)

	// Bot A sends mail directly to Bot B's URL via POST /v1/bot/inbox/send.
	sendPeerBody, _ := json.Marshal(map[string]any{
		"peer":     tsB.URL,
		"subject":  "Cross-bot sync",
		"body":     "Can you review PR #42?",
		"priority": "normal",
		"wake_bot": false,
	})
	resp, err = http.Post(ts.URL+"/v1/bot/inbox/send", "application/json", bytes.NewReader(sendPeerBody))
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	resp.Body.Close()

	// Verify Bot B received the inbound mail from Bot A!
	resp, err = http.Get(tsB.URL + "/v1/bot/inbox?direction=inbound")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var peerInbox []struct {
		Source     string `json:"source"`
		SenderKind string `json:"sender_kind"`
		Subject    string `json:"subject"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&peerInbox))
	resp.Body.Close()
	require.Len(t, peerInbox, 1)
	require.Equal(t, "peer_bot", peerInbox[0].Source)
	require.Equal(t, "bot", peerInbox[0].SenderKind)
	require.Equal(t, "Cross-bot sync", peerInbox[0].Subject)
}
