package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/charmbracelet/crush/internal/agent/notify"
	"github.com/charmbracelet/crush/internal/agent/tools/mcp"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/skills"
	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// native slash commands
//
// The web host exposes commands/list and commands/execute; that is how the
// browser runs /compact, /plan, /goal, /permission, and /feedback without
// sending the line to the model. The TUI uses the same entry and falls back
// to an ordinary prompt when the line names no command (skills, for example,
// are recognized by the harness pre-step from plain prompt text).
// ---------------------------------------------------------------------------

type dshCommandExecution struct {
	CommandID string `json:"commandId"`
	Result    struct {
		Kind           string `json:"kind"`
		Text           string `json:"text"`
		SourceEventSeq int64  `json:"sourceEventSeq"`
	} `json:"result"`
}

// tryRunCommand runs one slash line through the harness command registry.
// handled is false when the line is not a command and should be sent as a
// prompt instead.
func (w *DSHWorkspace) tryRunCommand(ctx context.Context, sid, line string) (handled bool, err error) {
	raw, err := w.client.Call(ctx, "commands/execute", map[string]any{
		"agentId":              sid,
		"line":                 line,
		"submittedAttachments": []any{},
	})
	if err != nil {
		return false, err
	}
	if string(raw) == "null" {
		return false, nil
	}
	var exec dshCommandExecution
	if err := json.Unmarshal(raw, &exec); err != nil {
		return false, nil
	}
	if exec.CommandID == "" {
		return false, nil
	}
	failed := exec.Result.Kind != "success"
	text := exec.Result.Text
	if text == "" {
		text = "Command completed."
	}
	w.publishCommandExchange(sid, line, text, failed)
	// Commands can replace history (compaction) or start later work
	// (goal/plan); refresh the projection-backed facts either way.
	go w.syncProjections(sid)
	return true, nil
}

// publishCommandExchange renders a native command the way the TUI renders a
// turn: the typed line as a user message, then the command outcome.
func (w *DSHWorkspace) publishCommandExchange(sid, line, text string, failed bool) {
	w.mu.Lock()
	st := w.stateLocked(sid)
	now := time.Now().Unix()
	user := message.Message{
		ID:        uuid.NewString(),
		Role:      message.User,
		SessionID: sid,
		Parts:     []message.ContentPart{message.TextContent{Text: line}, message.Finish{Reason: "stop", Time: now}},
		CreatedAt: now,
		UpdatedAt: now,
	}
	w.appendMessageLocked(st, user)

	reason := message.FinishReasonEndTurn
	if failed {
		reason = message.FinishReasonError
	}
	assistant := message.Message{
		ID:        uuid.NewString(),
		Role:      message.Assistant,
		SessionID: sid,
		Parts: []message.ContentPart{
			message.TextContent{Text: text},
			message.Finish{Reason: reason, Time: now},
		},
		Model:     w.model,
		ModelName: w.modelName,
		Provider:  w.provider,
		CreatedAt: now,
		UpdatedAt: now,
	}
	w.appendMessageLocked(st, assistant)
	complete := notify.RunComplete{
		SessionID: sid,
		MessageID: assistant.ID,
		Text:      text,
	}
	if failed {
		complete.Error = text
	}
	sess := st.sess
	w.mu.Unlock()

	w.publishMessage(pubsub.CreatedEvent, user)
	w.publishMessage(pubsub.CreatedEvent, assistant)
	w.publishSession(sess)
	w.runCompleteBroker.PublishMustDeliver(w.ctx, pubsub.UpdatedEvent, complete)
	if !failed {
		w.notifyBroker.PublishMustDeliver(w.ctx, pubsub.UpdatedEvent, notify.Notification{
			SessionID:    sid,
			SessionTitle: sess.Title,
			Type:         notify.TypeAgentFinished,
		})
	}
}

// AgentSummarize implements Crush's /summarize by invoking the harness
// /compact command.
func (w *DSHWorkspace) AgentSummarize(ctx context.Context, sessionID, instructions string) error {
	command := "/compact"
	if instructions != "" {
		command += " " + instructions
	}
	handled, err := w.tryRunCommand(ctx, sessionID, command)
	if err != nil {
		return err
	}
	if !handled {
		return errors.New("the harness does not know the compact command")
	}
	return nil
}

// ---------------------------------------------------------------------------
// skills
// ---------------------------------------------------------------------------

type dshSkillEntry struct {
	ID             string
	Name           string
	Description    string
	WhenToUse      string
	Path           string
	ModelInvocable bool
}

func (w *DSHWorkspace) ListSkills(context.Context) ([]skills.CatalogEntry, error) {
	w.mu.Lock()
	sid := w.current
	w.mu.Unlock()
	if sid == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
	defer cancel()
	var v struct {
		Skills []struct {
			Name           string `json:"name"`
			Path           string `json:"path"`
			Description    string `json:"description"`
			WhenToUse      string `json:"whenToUse"`
			ModelInvocable bool   `json:"modelInvocable"`
		} `json:"skills"`
	}
	if err := w.client.DecodeValue(ctx, "skills/list", map[string]any{
		"request": map[string]any{"sessionId": sid},
	}, &v); err != nil {
		return nil, err
	}
	entries := make([]skills.CatalogEntry, 0, len(v.Skills))
	w.mu.Lock()
	if w.skillsCache == nil {
		w.skillsCache = make(map[string]dshSkillEntry)
	}
	w.mu.Unlock()
	for _, s := range v.Skills {
		source := skills.SourceSystem
		if s.Path != "" {
			source = skills.SourceUser
		}
		entries = append(entries, skills.CatalogEntry{
			ID:            s.Name,
			Name:          s.Name,
			Description:   s.Description,
			Label:         s.Name,
			Source:        source,
			UserInvocable: true,
		})
		w.mu.Lock()
		w.skillsCache[s.Name] = dshSkillEntry{
			Name:           s.Name,
			Description:    s.Description,
			WhenToUse:      s.WhenToUse,
			Path:           s.Path,
			ModelInvocable: s.ModelInvocable,
		}
		w.mu.Unlock()
	}
	return entries, nil
}

func (w *DSHWorkspace) ReadSkill(_ context.Context, skillID string) ([]byte, skills.SkillReadResult, error) {
	w.mu.Lock()
	entry, ok := w.skillsCache[skillID]
	w.mu.Unlock()
	if !ok {
		return nil, skills.SkillReadResult{}, fmt.Errorf("skill %q is not in the harness catalog", skillID)
	}
	if entry.Path == "" {
		return nil, skills.SkillReadResult{}, fmt.Errorf("skill %q has no readable instruction file", skillID)
	}
	data, err := os.ReadFile(entry.Path)
	if err != nil {
		return nil, skills.SkillReadResult{}, err
	}
	return data, skills.SkillReadResult{
		Name:        entry.Name,
		Description: entry.Description,
		Source:      skills.SourceUser,
		Builtin:     false,
	}, nil
}

// ---------------------------------------------------------------------------
// MCP management
// ---------------------------------------------------------------------------

type dshMCPStatus struct {
	State       string `json:"state"`
	ToolCount   int    `json:"toolCount"`
	ConnectedAt int64  `json:"connectedAt"`
	LastError   string `json:"lastError"`
}

type dshMCPView struct {
	Name       string       `json:"name"`
	Configured bool         `json:"configured"`
	Status     dshMCPStatus `json:"status"`
}

// startMCPWatch subscribes to the harness MCP manager's server list.
func (w *DSHWorkspace) startMCPWatch() {
	w.mu.Lock()
	if w.mcpWatchStarted {
		w.mu.Unlock()
		return
	}
	w.mcpWatchStarted = true
	w.mu.Unlock()
	stream, err := w.client.OpenStream(w.ctx, "mcpManager/watch", nil)
	if err != nil {
		w.mu.Lock()
		w.mcpWatchStarted = false
		w.mu.Unlock()
		return
	}
	go func() {
		for frame := range stream.Frames() {
			if frame.End {
				break
			}
			var views []dshMCPView
			if json.Unmarshal(frame.Value, &views) != nil {
				continue
			}
			w.mu.Lock()
			w.mcpViews = make(map[string]dshMCPView, len(views))
			for _, v := range views {
				w.mcpViews[v.Name] = v
			}
			w.mu.Unlock()
		}
		w.mu.Lock()
		w.mcpWatchStarted = false
		w.mu.Unlock()
	}()
}

func mapMCPState(status dshMCPStatus) (mcp.State, error) {
	switch status.State {
	case "connected":
		return mcp.StateConnected, nil
	case "connecting", "reconnecting":
		return mcp.StateStarting, nil
	case "disabled":
		return mcp.StateDisabled, nil
	case "waiting-credentials":
		return mcp.StateNeedsAuth, nil
	case "failed", "closed":
		if status.LastError != "" {
			return mcp.StateError, errors.New(status.LastError)
		}
		return mcp.StateError, errors.New("MCP server " + status.State)
	default:
		return mcp.StateStarting, nil
	}
}

func (w *DSHWorkspace) MCPGetStates() map[string]mcp.ClientInfo {
	if !w.mcpWatchActive() {
		w.startMCPWatch()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.mcpViews) == 0 {
		return nil
	}
	out := make(map[string]mcp.ClientInfo, len(w.mcpViews))
	for name, view := range w.mcpViews {
		state, err := mapMCPState(view.Status)
		out[name] = mcp.ClientInfo{
			Name:  name,
			State: state,
			Error: err,
			Counts: mcp.Counts{
				Tools: view.Status.ToolCount,
			},
			ConnectedAt: time.UnixMilli(view.Status.ConnectedAt),
		}
	}
	return out
}

func (w *DSHWorkspace) mcpWatchActive() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.mcpWatchStarted
}

func (w *DSHWorkspace) restartMCP(ctx context.Context, name string) error {
	if name == "" {
		return errors.New("no MCP server name given")
	}
	_, err := w.client.Call(ctx, "mcpManager/restart", map[string]any{"name": name})
	return err
}

func (w *DSHWorkspace) MCPStartServer(ctx context.Context, name string) error {
	return w.restartMCP(ctx, name)
}

func (w *DSHWorkspace) RefreshMCPTools(ctx context.Context, name string) {
	_ = w.restartMCP(ctx, name)
}

func (w *DSHWorkspace) MCPServersDisabled(context.Context) ([]string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for name, view := range w.mcpViews {
		if view.Status.State == "disabled" {
			out = append(out, name)
		}
	}
	return out, nil
}

func (w *DSHWorkspace) MCPServersEnabled(context.Context) ([]string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for name, view := range w.mcpViews {
		if view.Status.State == "connected" {
			out = append(out, name)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// unsupported harness mutations
// ---------------------------------------------------------------------------

func (w *DSHWorkspace) mcpUnsupported() error {
	return errors.New("MCP configuration is owned by the DSH profile; the harness exposes status and restart only")
}
