package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/charmbracelet/crush/internal/bot"
	"github.com/charmbracelet/crush/internal/bot/store"
)

func (c *controllerV1) requireBot(w http.ResponseWriter) *bot.Service {
	b := c.server.Bot()
	if b == nil {
		jsonError(w, http.StatusServiceUnavailable, "bot mode is not enabled on this server (start with `crush bot`)")
		return nil
	}
	return b
}

func (c *controllerV1) handleGetBotStatus(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	jsonEncode(w, b.Status(r.Context()))
}

func (c *controllerV1) handleGetBotMessages(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	limit := 200
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	includeTrace := r.URL.Query().Get("include_trace") == "1" ||
		strings.EqualFold(r.URL.Query().Get("include_trace"), "true")
	var (
		msgs []store.Message
		err  error
	)
	if includeTrace {
		msgs, err = b.Store().ListConversationMessages(r.Context(), b.MainSessionID(), limit)
	} else {
		msgs, err = b.Store().ListDisplayMessages(r.Context(), b.MainSessionID(), limit)
	}
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, msgs)
}

func (c *controllerV1) handlePostBotMessages(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	var req struct {
		Prompt      string                    `json:"prompt"`
		Attachments []store.MessageAttachment `json:"attachments,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		jsonError(w, http.StatusBadRequest, "prompt is required")
		return
	}
	sid, steered := b.SendUserMessage(req.Prompt, req.Attachments)
	w.WriteHeader(http.StatusAccepted)
	jsonEncode(w, map[string]any{
		"session_id": sid,
		"steered":    steered,
		"accepted":   true,
	})
}

func (c *controllerV1) handleGetBotEvents(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	flusher := http.NewResponseController(w)
	sub := b.SubscribeEvents(r.Context())

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	if err := flusher.Flush(); err != nil {
		return
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-sub:
			if !open {
				return
			}
			raw, err := json.Marshal(ev.Payload)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
				return
			}
			if err := flusher.Flush(); err != nil {
				return
			}
		}
	}
}

func (c *controllerV1) handlePostBotCancel(w http.ResponseWriter, _ *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	cancelled := b.CancelTurn()
	jsonEncode(w, map[string]any{"cancelled": cancelled})
}

func (c *controllerV1) handlePostBotCompact(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	if err := b.CompactNow(r.Context()); err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, b.Status(r.Context()))
}

func (c *controllerV1) handlePostBotReset(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	segID, err := b.ResetContext(r.Context())
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, map[string]any{"segment_id": segID, "reset": true})
}

func (c *controllerV1) handlePostBotBackup(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	manifest, err := bot.CreateBackup(r.Context(), b.Store(), b.Store().HomeDir(), b.MainSessionID(), "manual")
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, manifest)
}

func (c *controllerV1) handlePostBotInitialize(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	manifest, newMainID, err := b.Initialize(r.Context())
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, map[string]any{
		"main_session_id": newMainID,
		"backup":          manifest,
	})
}

func (c *controllerV1) handlePostBotQuestionAnswer(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	qid := r.PathValue("qid")
	var req struct {
		Answer string `json:"answer"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	if err := b.AnswerQuestion(qid, req.Answer); err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	jsonEncode(w, map[string]any{"answered": true})
}

func (c *controllerV1) handleGetBotSpaces(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	spaces, err := b.Store().ListSpaces(r.Context())
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, spaces)
}

func (c *controllerV1) handlePostBotSpaces(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	var req struct {
		Name     string   `json:"name"`
		Goal     string   `json:"goal"`
		Color    string   `json:"color,omitempty"`
		Projects []string `json:"projects,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	// Pass empty coordinatorSessionID because this is a user UI/API creation.
	sp, err := b.Spaces().Create(r.Context(), req.Name, req.Goal, req.Color, req.Projects, "")
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	jsonEncode(w, sp)
}

func (c *controllerV1) handleGetBotSpace(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	sid := r.PathValue("sid")
	sp, err := b.Store().GetSpace(r.Context(), sid)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sp == nil {
		jsonError(w, http.StatusNotFound, "space not found")
		return
	}
	tasks, _ := b.Store().ListTasks(r.Context(), sid)
	jsonEncode(w, map[string]any{"space": sp, "tasks": tasks})
}

func (c *controllerV1) handlePatchBotSpace(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	sid := r.PathValue("sid")
	var req struct {
		Name     *string  `json:"name,omitempty"`
		Goal     *string  `json:"goal,omitempty"`
		Color    *string  `json:"color,omitempty"`
		Projects []string `json:"projects,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	// byCoordinator=false so the user's goal edit triggers a delta notice next turn!
	sp, err := b.Spaces().Update(r.Context(), sid, req.Name, req.Goal, req.Color, req.Projects, req.Projects != nil, "", false)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	jsonEncode(w, sp)
}

func (c *controllerV1) handleGetBotSpaceContext(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	doc, err := b.Spaces().ReadContext(r.Context(), r.PathValue("sid"))
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	jsonEncode(w, doc)
}

func (c *controllerV1) handlePutBotSpaceContext(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	var req struct {
		Revision string                  `json:"revision,omitempty"`
		Summary  *string                 `json:"summary,omitempty"`
		Sections []bot.SpaceSectionPatch `json:"sections,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	// byCoordinator=false so the user's context.md edit triggers a delta notice next turn!
	doc, err := b.Spaces().WriteContext(r.Context(), r.PathValue("sid"), req.Revision, req.Summary, req.Sections, "", false)
	if err != nil {
		if errors.Is(err, bot.ErrSpaceContextConflict) {
			jsonError(w, http.StatusConflict, err.Error())
			return
		}
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	jsonEncode(w, doc)
}

func (c *controllerV1) handleGetBotTasks(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	tasks, err := b.Store().ListTasks(r.Context(), r.URL.Query().Get("space_id"))
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, tasks)
}

func (c *controllerV1) handleGetBotTask(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	task, err := b.Store().GetTask(r.Context(), r.PathValue("sid"))
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if task == nil {
		jsonError(w, http.StatusNotFound, "task not found")
		return
	}
	jsonEncode(w, task)
}

func (c *controllerV1) handlePostBotTaskComplete(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	task, err := b.Assignments().MarkCompleteByUser(r.Context(), r.PathValue("sid"))
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	jsonEncode(w, task)
}

func (c *controllerV1) handleGetBotLedger(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	entries, err := b.Store().ListWorkingStateEntries(r.Context())
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, entries)
}

func (c *controllerV1) handlePostBotLedger(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	var req struct {
		Kind        string `json:"kind"`
		Scope       string `json:"scope,omitempty"`
		Text        string `json:"text"`
		Replaces    string `json:"replaces,omitempty"`
		ExpiresAtMs int64  `json:"expires_at_ms,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	if req.Scope == "" {
		req.Scope = "global"
	}
	// UpdatedBy = user so the next turn's <mcode-state> reports the user's addition!
	entry, err := b.Store().AddWorkingStateEntry(r.Context(), store.WorkingStateEntry{
		Kind:        store.WorkingStateKind(req.Kind),
		Scope:       req.Scope,
		Text:        req.Text,
		Replaces:    req.Replaces,
		ExpiresAtMs: req.ExpiresAtMs,
		UpdatedBy:   store.LedgerActorUser,
	})
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	jsonEncode(w, entry)
}

func (c *controllerV1) handlePatchBotLedger(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	entry, err := b.Store().UpdateWorkingStateEntry(r.Context(), r.PathValue("eid"), req.Text, store.LedgerActorUser, "", 0)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	jsonEncode(w, entry)
}

func (c *controllerV1) handleDeleteBotLedger(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	entry, err := b.Store().CloseWorkingStateEntry(r.Context(), r.PathValue("eid"), store.LedgerCloseDone, r.URL.Query().Get("note"), store.LedgerActorUser)
	if err != nil {
		jsonError(w, http.StatusNotFound, err.Error())
		return
	}
	jsonEncode(w, entry)
}

func (c *controllerV1) handleGetBotMemory(w http.ResponseWriter, _ *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	raw, err := os.ReadFile(b.Memory().MemoryFilePath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, map[string]any{
		"enabled": b.Memory().Enabled(),
		"content": string(raw),
	})
}

func (c *controllerV1) handlePutBotMemory(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	var req struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	if err := b.Memory().WriteRaw(req.Content); err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// User edit in settings triggers a prompt-only prefix refresh next turn (matching Bunny spec 8.3).
	b.Prefixes().MemoryEdited()
	jsonEncode(w, map[string]any{"updated": true})
}

func (c *controllerV1) handleGetBotSearch(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	hits, err := b.Store().SearchMessages(r.Context(), store.SearchOptions{
		SessionID: b.MainSessionID(),
		Query:     r.URL.Query().Get("q"),
		Limit:     limit,
	})
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, hits)
}

func (c *controllerV1) handleGetBotInbox(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	items, err := b.Store().ListInboxMessages(r.Context(), store.InboxListOptions{
		Direction: r.URL.Query().Get("direction"),
		Source:    r.URL.Query().Get("source"),
		Status:    r.URL.Query().Get("status"),
		ThreadID:  r.URL.Query().Get("thread_id"),
		Limit:     limit,
	})
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, items)
}

func (c *controllerV1) handlePostBotInbox(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	var req bot.DeliverInboxInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	msg, created, err := b.DeliverInbox(r.Context(), req)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	if created {
		w.WriteHeader(http.StatusAccepted)
	}
	jsonEncode(w, map[string]any{
		"message":      msg,
		"created":      created,
		"deduplicated": !created,
	})
}

func (c *controllerV1) handleGetBotInboxItem(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	msg, err := b.Store().GetInboxMessage(r.Context(), r.PathValue("mid"))
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if msg == nil {
		jsonError(w, http.StatusNotFound, "inbox message not found")
		return
	}
	jsonEncode(w, msg)
}

func (c *controllerV1) handlePutBotInboxItem(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	var req struct {
		Status      string  `json:"status,omitempty"`
		HandledNote *string `json:"handled_note,omitempty"`
		SpaceID     *string `json:"space_id,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	updated, err := b.UpdateInbox(r.Context(), r.PathValue("mid"), store.InboxStatus(req.Status), req.HandledNote, req.SpaceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			jsonError(w, http.StatusNotFound, "inbox message not found")
			return
		}
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	jsonEncode(w, updated)
}

func (c *controllerV1) handleDeleteBotInboxItem(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	if err := b.DeleteInbox(r.Context(), r.PathValue("mid")); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			jsonError(w, http.StatusNotFound, "inbox message not found")
			return
		}
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, map[string]any{"deleted": true})
}

func (c *controllerV1) handlePostBotInboxSend(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	var req bot.SendPeerInboxInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	sent, err := b.SendPeerInbox(r.Context(), req)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusAccepted)
	jsonEncode(w, sent)
}

func (c *controllerV1) handleGetBotInboxPeers(w http.ResponseWriter, _ *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	jsonEncode(w, b.ListPeers())
}

func (c *controllerV1) handleGetBotInboxPGP(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	snap, err := b.GetPGPSettings(r.Context())
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, snap)
}

func (c *controllerV1) handlePostBotInboxPGPGenerate(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	var req bot.GeneratePGPInput
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			jsonError(w, http.StatusBadRequest, "failed to decode request")
			return
		}
	}
	info, err := b.GenerateOwnPGPKey(r.Context(), req)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusCreated)
	jsonEncode(w, info)
}

func (c *controllerV1) handleDeleteBotInboxPGPKey(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	if err := b.DeleteOwnPGPKey(r.Context()); err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, map[string]any{"deleted": true})
}

func (c *controllerV1) handlePostBotInboxPGPTrusted(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	var req bot.AddTrustedPGPInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	key, err := b.AddTrustedPGPKey(r.Context(), req)
	if err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusCreated)
	jsonEncode(w, key)
}

func (c *controllerV1) handlePutBotInboxPGPTrusted(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	var req bot.UpdateTrustedPGPInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	updated, err := b.UpdateTrustedPGPKey(r.Context(), r.PathValue("kid"), req)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			jsonError(w, http.StatusNotFound, "trusted PGP key not found")
			return
		}
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	jsonEncode(w, updated)
}

func (c *controllerV1) handleDeleteBotInboxPGPTrusted(w http.ResponseWriter, r *http.Request) {
	b := c.requireBot(w)
	if b == nil {
		return
	}
	if err := b.DeleteTrustedPGPKey(r.Context(), r.PathValue("kid")); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			jsonError(w, http.StatusNotFound, "trusted PGP key not found")
			return
		}
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	jsonEncode(w, map[string]any{"deleted": true})
}
