package workspace

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/charmbracelet/crush/internal/agent/notify"
	"github.com/charmbracelet/crush/internal/dsh"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// harness session events
// ---------------------------------------------------------------------------

type dshEvent struct {
	Type      string          `json:"type"`
	Seq       int64           `json:"seq"`
	Time      int64           `json:"time"`
	Data      json.RawMessage `json:"data"`
	SurfaceOp json.RawMessage `json:"surfaceOp"`
}

type dshContentBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type dshWireMessage struct {
	ID         string            `json:"id"`
	Role       string            `json:"role"`
	Content    []dshContentBlock `json:"content"`
	Source     dshSource         `json:"source"`
	ToolCallID string            `json:"toolCallId"`
	IsError    bool              `json:"isError"`
}

type dshSource struct {
	Kind     string `json:"kind"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type dshFinishReason struct {
	Kind    string `json:"kind"`
	Failure *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"failure"`
}

// ---------------------------------------------------------------------------
// follow stream
// ---------------------------------------------------------------------------

func (w *DSHWorkspace) ensureFollow(ctx context.Context, sid string) error {
	w.mu.Lock()
	st := w.stateLocked(sid)
	w.order = appendUnique(w.order, sid)
	if st.following || st.follow != nil {
		w.mu.Unlock()
		return nil
	}
	st.following = true
	w.mu.Unlock()

	stream, err := w.client.OpenStream(w.ctx, "session/follow", map[string]any{
		"request": map[string]any{
			"address":         map[string]any{"kind": "session", "sessionId": sid},
			"activate":        true,
			"assistantStream": true,
		},
	})
	if err != nil {
		w.mu.Lock()
		st.following = false
		w.mu.Unlock()
		return err
	}
	w.mu.Lock()
	st.follow = stream
	loaded := st.loadedCh
	alreadyLoaded := st.loaded
	w.mu.Unlock()
	go w.followLoop(st, stream)
	if !alreadyLoaded {
		// Wait for the opening snapshot so callers reading history see
		// the window the host sent rather than an empty cache.
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		select {
		case <-loaded:
		case <-waitCtx.Done():
		}
	}
	return nil
}

func (w *DSHWorkspace) followLoop(st *dshSessionState, stream *dsh.Stream) {
	for frame := range stream.Frames() {
		if frame.End {
			break
		}
		w.handleFollowFrame(st, frame.Value)
	}
	w.mu.Lock()
	st.follow = nil
	st.following = false
	w.mu.Unlock()
	if w.ctx.Err() == nil {
		// Reopen lazily on the next read or prompt; a reconnect snapshot
		// reconciles the missing window.
	}
}

func (w *DSHWorkspace) handleFollowFrame(st *dshSessionState, raw json.RawMessage) {
	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return
	}
	switch probe.Type {
	case "snapshot":
		var snap struct {
			Type    string          `json:"type"`
			Cursor  int64           `json:"cursor"`
			Records []dshEventEntry `json:"records"`
		}
		if err := json.Unmarshal(raw, &snap); err != nil {
			return
		}
		w.mu.Lock()
		st.messages = nil
		st.msgIdx = make(map[string]int)
		st.toolIdx = make(map[string]int)
		for _, rec := range snap.Records {
			w.applyEventLocked(st, rec.Event, false)
		}
		if !st.loaded {
			st.loaded = true
			close(st.loadedCh)
		}
		w.mu.Unlock()
	case "event":
		var entry dshEventEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			return
		}
		w.handleLiveEvent(st, entry.Event)
	case "assistant-stream":
		var entry struct {
			Frame struct {
				Type      string          `json:"type"`
				AttemptID string          `json:"attemptId"`
				Index     int             `json:"index"`
				Time      int64           `json:"time"`
				Chunk     json.RawMessage `json:"chunk"`
				Outcome   struct {
					Kind      string `json:"kind"`
					EventType string `json:"eventType"`
					Seq       int64  `json:"seq"`
				} `json:"outcome"`
			} `json:"frame"`
		}
		if err := json.Unmarshal(raw, &entry); err != nil {
			return
		}
		w.handleAssistantFrame(st, &entry.Frame)
	}
}

type dshEventEntry struct {
	Type  string   `json:"type"`
	Event dshEvent `json:"event"`
}

func (w *DSHWorkspace) handleLiveEvent(st *dshSessionState, ev dshEvent) {
	w.mu.Lock()
	w.applyEventLocked(st, ev, true)
	w.mu.Unlock()
}

func (w *DSHWorkspace) handleAssistantFrame(st *dshSessionState, frame *struct {
	Type      string          `json:"type"`
	AttemptID string          `json:"attemptId"`
	Index     int             `json:"index"`
	Time      int64           `json:"time"`
	Chunk     json.RawMessage `json:"chunk"`
	Outcome   struct {
		Kind      string `json:"kind"`
		EventType string `json:"eventType"`
		Seq       int64  `json:"seq"`
	} `json:"outcome"`
},
) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch frame.Type {
	case "start":
		w.startLiveLocked(st)
	case "chunk":
		w.applyChunkLocked(st, frame.Chunk)
	case "end":
		if frame.Outcome.Kind != "committed" {
			w.finishLiveLocked(st, message.FinishReasonCanceled, "", true)
		}
	}
}

func (w *DSHWorkspace) startLiveLocked(st *dshSessionState) {
	if st.liveID != "" {
		return
	}
	st.liveID = uuid.NewString()
	st.liveFinish = ""
	st.liveTools = make(map[string]int)
	st.liveTextIdx = -1
	st.liveReasonIdx = -1
	msg := message.Message{
		ID:        st.liveID,
		Role:      message.Assistant,
		SessionID: st.sess.ID,
		Model:     w.model,
		ModelName: w.modelName,
		Provider:  w.provider,
		CreatedAt: time.Now().Unix(),
		UpdatedAt: time.Now().Unix(),
	}
	st.messages = append(st.messages, msg)
	st.msgIdx[st.liveID] = len(st.messages) - 1
	w.publishMessage(pubsub.CreatedEvent, msg)
}

func (w *DSHWorkspace) applyChunkLocked(st *dshSessionState, raw json.RawMessage) {
	if st.liveID == "" {
		return
	}
	var chunk struct {
		Type           string          `json:"type"`
		Index          int             `json:"index"`
		Text           string          `json:"text"`
		ID             string          `json:"id"`
		Name           string          `json:"name"`
		ArgumentsDelta string          `json:"argumentsDelta"`
		Block          dshContentBlock `json:"block"`
		Reason         dshFinishReason `json:"reason"`
	}
	if err := json.Unmarshal(raw, &chunk); err != nil {
		return
	}
	idx, ok := st.msgIdx[st.liveID]
	if !ok {
		return
	}
	msg := &st.messages[idx]
	switch chunk.Type {
	case "text-delta":
		if st.liveTextIdx < 0 {
			msg.Parts = append(msg.Parts, message.TextContent{})
			st.liveTextIdx = len(msg.Parts) - 1
		}
		tc := msg.Parts[st.liveTextIdx].(message.TextContent)
		tc.Text += chunk.Text
		msg.Parts[st.liveTextIdx] = tc
	case "reasoning-delta":
		if st.liveReasonIdx < 0 {
			msg.Parts = append(msg.Parts, message.ReasoningContent{})
			st.liveReasonIdx = len(msg.Parts) - 1
		}
		rc := msg.Parts[st.liveReasonIdx].(message.ReasoningContent)
		rc.Thinking += chunk.Text
		msg.Parts[st.liveReasonIdx] = rc
	case "tool-call-delta":
		partIdx, ok := st.liveTools[chunk.ID]
		if !ok {
			msg.Parts = append(msg.Parts, message.ToolCall{
				ID:    chunk.ID,
				Name:  chunk.Name,
				Input: chunk.ArgumentsDelta,
			})
			partIdx = len(msg.Parts) - 1
			st.liveTools[chunk.ID] = partIdx
			st.toolIdx[chunk.ID] = idx
		}
		tc := msg.Parts[partIdx].(message.ToolCall)
		tc.Input += chunk.ArgumentsDelta
		if chunk.Name != "" {
			tc.Name = chunk.Name
		}
		msg.Parts[partIdx] = tc
	case "block-end":
		w.applyBlockEndLocked(st, msg, chunk.Index, chunk.Block)
	case "finish":
		st.liveFinish = chunk.Reason.Kind
	case "block-start":
		// No part is created until content arrives.
	default:
		return
	}
	msg.UpdatedAt = time.Now().Unix()
	w.publishMessageDelta(*msg)
}

func (w *DSHWorkspace) applyBlockEndLocked(st *dshSessionState, msg *message.Message, index int, block dshContentBlock) {
	switch block.Type {
	case "text":
		if st.liveTextIdx >= 0 {
			msg.Parts[st.liveTextIdx] = message.TextContent{Text: block.Text}
		} else if block.Text != "" {
			msg.Parts = append(msg.Parts, message.TextContent{Text: block.Text})
			st.liveTextIdx = len(msg.Parts) - 1
		}
	case "reasoning":
		if st.liveReasonIdx >= 0 {
			msg.Parts[st.liveReasonIdx] = message.ReasoningContent{Thinking: block.Text}
		}
	case "tool-call":
		if block.ID == "" {
			return
		}
		partIdx, ok := st.liveTools[block.ID]
		if !ok {
			msg.Parts = append(msg.Parts, message.ToolCall{ID: block.ID, Name: block.Name, Input: block.Arguments})
			partIdx = len(msg.Parts) - 1
			st.liveTools[block.ID] = partIdx
		}
		msg.Parts[partIdx] = message.ToolCall{
			ID:          block.ID,
			Name:        block.Name,
			Input:       block.Arguments,
			Finished:    true,
			StartedAtMs: time.Now().UnixMilli(),
		}
	}
}

func (w *DSHWorkspace) finishLiveLocked(st *dshSessionState, reason message.FinishReason, text string, publish bool) {
	if st.liveID == "" {
		return
	}
	idx, ok := st.msgIdx[st.liveID]
	if ok {
		msg := &st.messages[idx]
		if text != "" {
			hasText := false
			for _, p := range msg.Parts {
				if _, ok := p.(message.TextContent); ok {
					hasText = true
				}
			}
			if !hasText {
				msg.Parts = append([]message.ContentPart{message.TextContent{Text: text}}, msg.Parts...)
			}
		}
		msg.Parts = append(msg.Parts, message.Finish{Reason: reason, Time: time.Now().Unix()})
		msg.UpdatedAt = time.Now().Unix()
		if publish {
			w.publishMessage(pubsub.UpdatedEvent, *msg)
		}
	}
	st.liveID = ""
}

// ---------------------------------------------------------------------------
// durable event mapping
// ---------------------------------------------------------------------------

func (w *DSHWorkspace) applyEventLocked(st *dshSessionState, ev dshEvent, publish bool) {
	at := ev.Time / 1000
	switch ev.Type {
	case "user/message":
		var data struct {
			Message dshWireMessage    `json:"message"`
			Content []dshContentBlock `json:"content"`
			ID      string            `json:"id"`
			Source  dshSource         `json:"source"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			return
		}
		wire := data.Message
		if wire.ID == "" {
			wire.ID = data.ID
			wire.Content = data.Content
			wire.Source = data.Source
		}
		if wire.ID == "" || w.messagesHasLocked(st, wire.ID) {
			return
		}
		if wire.Source.Kind != "" && wire.Source.Kind != "user" {
			return
		}
		text := contentText(wire.Content)
		if strings.HasPrefix(strings.TrimSpace(text), "<system-reminder>") || strings.TrimSpace(text) == "" {
			return
		}
		msg := message.Message{
			ID:        wire.ID,
			Role:      message.User,
			SessionID: st.sess.ID,
			Parts:     []message.ContentPart{message.TextContent{Text: text}, message.Finish{Reason: "stop"}},
			CreatedAt: at,
			UpdatedAt: at,
		}
		w.appendMessageLocked(st, msg)
		if publish {
			w.publishMessage(pubsub.CreatedEvent, msg)
		}
	case "assistant/message":
		var data struct {
			Turn    int               `json:"turn"`
			Step    int               `json:"step"`
			Message dshWireMessage    `json:"message"`
			Stream  []json.RawMessage `json:"stream"`
			Usage   struct {
				InputTokens  int64 `json:"inputTokens"`
				OutputTokens int64 `json:"outputTokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			return
		}
		reason := message.FinishReasonEndTurn
		for _, rawStream := range data.Stream {
			var entry struct {
				Type  string          `json:"type"`
				Chunk json.RawMessage `json:"chunk"`
			}
			if json.Unmarshal(rawStream, &entry) != nil {
				continue
			}
			var chunk struct {
				Type   string          `json:"type"`
				Reason dshFinishReason `json:"reason"`
			}
			if json.Unmarshal(entry.Chunk, &chunk) == nil && chunk.Type == "finish" {
				reason = mapFinishReason(chunk.Reason.Kind)
			}
		}
		parts := partsFromContent(data.Message.Content, reason, at, ev.Time)
		msg := message.Message{
			ID:        data.Message.ID,
			Role:      message.Assistant,
			SessionID: st.sess.ID,
			Parts:     parts,
			Model:     data.Message.Source.Model,
			Provider:  data.Message.Source.Provider,
			ModelName: w.modelName,
			CreatedAt: at,
			UpdatedAt: at,
		}
		if st.liveID != "" {
			idx, ok := st.msgIdx[st.liveID]
			if ok {
				msg.ID = st.liveID
				msg.CreatedAt = st.messages[idx].CreatedAt
				msg.Model = firstNonEmpty(msg.Model, st.messages[idx].Model)
				msg.Provider = firstNonEmpty(msg.Provider, st.messages[idx].Provider)
				w.replaceMessageLocked(st, idx, msg)
				st.msgIdx[data.Message.ID] = idx
				// Remember which tool calls belong to this message.
				for _, p := range msg.Parts {
					if tc, ok := p.(message.ToolCall); ok && tc.ID != "" {
						st.toolIdx[tc.ID] = idx
					}
				}
				st.liveID = ""
				if publish {
					w.publishMessage(pubsub.UpdatedEvent, msg)
				}
				w.addUsageLocked(st, data.Usage.InputTokens, data.Usage.OutputTokens, publish)
				return
			}
		}
		if w.messagesHasLocked(st, data.Message.ID) {
			return
		}
		w.appendMessageLocked(st, msg)
		for _, p := range msg.Parts {
			if tc, ok := p.(message.ToolCall); ok && tc.ID != "" {
				st.toolIdx[tc.ID] = len(st.messages) - 1
			}
		}
		if publish {
			w.publishMessage(pubsub.CreatedEvent, msg)
		}
		w.addUsageLocked(st, data.Usage.InputTokens, data.Usage.OutputTokens, publish)
	case "tool/result":
		var data struct {
			Message dshWireMessage `json:"message"`
			Meta    struct {
				Diff string `json:"diff"`
			} `json:"meta"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			return
		}
		callID := data.Message.ToolCallID
		if callID == "" {
			callID = data.Message.Source.Kind
		}
		if callID == "" || w.messagesHasLocked(st, data.Message.ID) {
			return
		}
		name := ""
		if idx, ok := st.toolIdx[callID]; ok {
			for _, p := range st.messages[idx].Parts {
				if tc, ok := p.(message.ToolCall); ok && tc.ID == callID {
					name = tc.Name
				}
			}
			// Mark the call finished now that its result exists.
			for i := range st.messages[idx].Parts {
				if tc, ok := st.messages[idx].Parts[i].(message.ToolCall); ok && tc.ID == callID {
					tc.Finished = true
					if tc.StartedAtMs == 0 {
						tc.StartedAtMs = ev.Time
					}
					st.messages[idx].Parts[i] = tc
					if publish {
						w.publishMessage(pubsub.UpdatedEvent, st.messages[idx])
					}
				}
			}
		}
		msg := message.Message{
			ID:        data.Message.ID,
			Role:      message.Tool,
			SessionID: st.sess.ID,
			Parts: []message.ContentPart{
				message.ToolResult{
					ToolCallID:   callID,
					Name:         name,
					Content:      contentText(data.Message.Content),
					IsError:      data.Message.IsError,
					Metadata:     "",
					FinishedAtMs: ev.Time,
				},
				message.Finish{Reason: "stop", Time: at},
			},
			CreatedAt: at,
			UpdatedAt: at,
		}
		w.appendMessageLocked(st, msg)
		if publish {
			w.publishMessage(pubsub.CreatedEvent, msg)
		}
	case "turn/start":
		st.running = true
		if publish {
			w.publishSession(st.sess)
		}
	case "turn/end":
		st.running = false
		var data struct {
			Turn   int             `json:"turn"`
			Reason dshFinishReason `json:"reason"`
		}
		_ = json.Unmarshal(ev.Data, &data)
		reason := mapFinishReason(data.Reason.Kind)
		text := ""
		if data.Reason.Failure != nil {
			text = data.Reason.Failure.Message
		}
		if reason != message.FinishReasonEndTurn && reason != message.FinishReasonToolUse {
			w.finishLiveLocked(st, reason, text, publish)
		}
		if publish {
			w.publishSession(st.sess)
			w.publishRunCompleteLocked(st, reason, text)
			// Titles and authoritative usage live in the session
			// projections, which follow streams do not carry.
			go w.syncProjections(st.sess.ID)
		}
	case "session/title":
		var data struct {
			Title string `json:"title"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			return
		}
		if data.Title != "" && data.Title != st.sess.Title {
			st.sess.Title = data.Title
			if publish {
				w.publishSession(st.sess)
			}
		}
	}
}

func (w *DSHWorkspace) addUsageLocked(st *dshSessionState, in, out int64, publish bool) {
	st.sess.PromptTokens += in
	st.sess.CompletionTokens += out
	if publish {
		w.publishSession(st.sess)
	}
}

func (w *DSHWorkspace) publishRunCompleteLocked(st *dshSessionState, reason message.FinishReason, errText string) {
	r := notify.RunComplete{
		SessionID: st.sess.ID,
		Cancelled: reason == message.FinishReasonCanceled,
		Error:     errText,
	}
	if reason == message.FinishReasonError && r.Error == "" {
		r.Error = "the harness run failed"
	}
	// Find the newest assistant message text for the plan handoff.
	for i := len(st.messages) - 1; i >= 0; i-- {
		if st.messages[i].Role == message.Assistant {
			r.MessageID = st.messages[i].ID
			r.Text = st.messages[i].Content().Text
			break
		}
	}
	w.runCompleteBroker.PublishMustDeliver(w.ctx, pubsub.UpdatedEvent, r)
	if reason == message.FinishReasonEndTurn || reason == message.FinishReasonToolUse || reason == message.FinishReasonMaxTokens {
		w.notifyBroker.PublishMustDeliver(w.ctx, pubsub.UpdatedEvent, notify.Notification{
			SessionID:    st.sess.ID,
			SessionTitle: st.sess.Title,
			Type:         notify.TypeAgentFinished,
		})
	}
}

// ---------------------------------------------------------------------------
// message helpers
// ---------------------------------------------------------------------------

func (w *DSHWorkspace) appendMessageLocked(st *dshSessionState, msg message.Message) {
	st.messages = append(st.messages, msg)
	st.msgIdx[msg.ID] = len(st.messages) - 1
	st.sess.MessageCount = int64(len(st.messages))
}

func (w *DSHWorkspace) replaceMessageLocked(st *dshSessionState, idx int, msg message.Message) {
	st.messages[idx] = msg
}

func (w *DSHWorkspace) messagesHasLocked(st *dshSessionState, id string) bool {
	if id == "" {
		return false
	}
	_, ok := st.msgIdx[id]
	return ok
}

func contentText(blocks []dshContentBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "")
}

func partsFromContent(blocks []dshContentBlock, reason message.FinishReason, at, atMs int64) []message.ContentPart {
	parts := make([]message.ContentPart, 0, len(blocks)+1)
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				parts = append(parts, message.TextContent{Text: b.Text})
			}
		case "reasoning":
			if b.Text != "" {
				parts = append(parts, message.ReasoningContent{Thinking: b.Text})
			}
		case "tool-call":
			parts = append(parts, message.ToolCall{
				ID:          b.ID,
				Name:        b.Name,
				Input:       b.Arguments,
				Finished:    true,
				StartedAtMs: atMs,
			})
		}
	}
	parts = append(parts, message.Finish{Reason: reason, Time: at})
	return parts
}

func mapFinishReason(kind string) message.FinishReason {
	switch kind {
	case "tool-calls":
		return message.FinishReasonToolUse
	case "max-tokens":
		return message.FinishReasonMaxTokens
	case "error":
		return message.FinishReasonError
	case "canceled", "cancelled", "aborted":
		return message.FinishReasonCanceled
	case "content-filter", "refusal":
		return message.FinishReasonContentFilter
	case "stop":
		return message.FinishReasonEndTurn
	default:
		return message.FinishReasonEndTurn
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
