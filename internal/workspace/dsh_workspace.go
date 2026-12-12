package workspace

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/catwalk/v3/pkg/catwalk"
	"github.com/charmbracelet/crush/internal/agent/notify"
	"github.com/charmbracelet/crush/internal/agent/tools/mcp"
	"github.com/charmbracelet/crush/internal/commands"
	"github.com/charmbracelet/crush/internal/compaction"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/dsh"
	"github.com/charmbracelet/crush/internal/history"
	"github.com/charmbracelet/crush/internal/lsp"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/oauth"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/proto"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/question"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/google/uuid"
)

// DSHWorkspace implements [Workspace] against a running DeepSeek Harness web
// host. The TUI is Crush's; every conversation fact comes from the harness
// through its Remote API and forwarded events.
type DSHWorkspace struct {
	client *dsh.Client
	store  *config.ConfigStore

	workingDir string
	provider   string
	model      string
	modelName  string
	effort     string

	catalog dshModelCatalog

	events *dsh.EventStream
	ctx    context.Context
	cancel context.CancelFunc

	mu              sync.Mutex
	applied         map[string]bool
	states          map[string]*dshSessionState
	skillsCache     map[string]dshSkillEntry
	mcpViews        map[string]dshMCPView
	mcpWatchStarted bool
	order           []string
	current         string
	perm            permission.Service
	questions       question.Service

	sessionBroker     *pubsub.Broker[session.Session]
	messageBroker     *pubsub.Broker[message.Message]
	notifyBroker      *pubsub.Broker[notify.Notification]
	runCompleteBroker *pubsub.Broker[notify.RunComplete]

	closed bool
}

type dshSessionState struct {
	sess session.Session

	messages []message.Message
	msgIdx   map[string]int // harness message id -> messages index
	toolIdx  map[string]int // tool call id -> assistant message index

	loaded    bool
	loadedCh  chan struct{}
	following bool
	follow    *dsh.Stream
	running   bool

	// live attempt currently streaming into one assistant message.
	liveID        string
	liveFinish    string
	liveTools     map[string]int // tool call id -> part index of the live message
	liveTextIdx   int
	liveReasonIdx int

	usageIn  int64
	usageOut int64
}

// DSHOptions configures the harness-backed workspace.
type DSHOptions struct {
	Client     *dsh.Client
	Store      *config.ConfigStore
	Provider   string
	Model      string
	WorkingDir string
}

// NewDSHWorkspace creates a workspace that drives the given harness host.
func NewDSHWorkspace(ctx context.Context, opts DSHOptions) (*DSHWorkspace, error) {
	if opts.Client == nil {
		return nil, errors.New("dsh workspace: client is required")
	}
	if opts.Store == nil {
		return nil, errors.New("dsh workspace: config store is required")
	}
	cctx, cancel := context.WithCancel(ctx)
	w := &DSHWorkspace{
		client:     opts.Client,
		store:      opts.Store,
		workingDir: opts.WorkingDir,
		states:     make(map[string]*dshSessionState),
		applied:    make(map[string]bool),
		ctx:        cctx,
		cancel:     cancel,

		perm:      permission.NewPermissionService(opts.WorkingDir, nil, nil),
		questions: question.NewService(),

		sessionBroker:     pubsub.NewBroker[session.Session](),
		messageBroker:     pubsub.NewBroker[message.Message](),
		notifyBroker:      pubsub.NewBroker[notify.Notification](),
		runCompleteBroker: pubsub.NewBroker[notify.RunComplete](),
	}
	if w.workingDir == "" {
		w.workingDir = opts.Store.WorkingDir()
	}

	if err := w.loadModelCatalog(cctx, opts.Provider, opts.Model); err != nil {
		slog.Warn("Failed to resolve the harness model catalog", "error", err)
	}
	if w.provider == "" {
		w.provider = "deepseek-official"
		w.model = "deepseek-flash"
	}
	w.configureCrushConfig()

	go w.startMCPWatch()
	ev, err := opts.Client.Subscribe(cctx, w.onForwardedEvent)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("dsh workspace: subscribe events: %w", err)
	}
	w.events = ev
	opts.Client.OnClose(func(err error) {
		slog.Warn("Harness event stream closed; the next request reconnects", "error", err)
	})
	return w, nil
}

// ---------------------------------------------------------------------------
// model catalog + synthetic Crush config
// ---------------------------------------------------------------------------

type dshModelGroup struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Models []struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"models"`
}

type dshModelCatalog struct {
	Default struct {
		Provider        string `json:"provider"`
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoningEffort"`
	} `json:"default"`
	Groups []dshModelGroup `json:"groups"`
}

func (w *DSHWorkspace) loadModelCatalog(ctx context.Context, provider, model string) error {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var cat dshModelCatalog
	if err := w.client.DecodeValue(cctx, "session/modelCatalog", nil, &cat); err != nil {
		return err
	}
	w.provider = cat.Default.Provider
	w.model = cat.Default.Model
	w.effort = cat.Default.ReasoningEffort
	w.modelName = cat.Default.Model
	for _, g := range cat.Groups {
		for _, m := range g.Models {
			if g.ID == w.provider && m.ID == w.model {
				w.modelName = m.Name
			}
		}
	}
	if provider != "" {
		w.provider = provider
	}
	if model != "" {
		w.model = model
		w.modelName = model
		for _, g := range cat.Groups {
			for _, m := range g.Models {
				if g.ID == w.provider && m.ID == model {
					w.modelName = m.Name
				}
			}
		}
	}
	w.catalog = cat
	return nil
}

func (w *DSHWorkspace) configureCrushConfig() {
	cfg := w.store.Config()
	if cfg == nil {
		return
	}
	providers := cfg.Providers
	if providers == nil {
		return
	}
	for _, g := range w.catalog.Groups {
		models := make([]catwalk.Model, 0, len(g.Models))
		for _, m := range g.Models {
			models = append(models, catwalk.Model{
				ID:               m.ID,
				Name:             m.Name,
				ContextWindow:    1_048_576,
				DefaultMaxTokens: 393216,
			})
		}
		providers.Set(g.ID, config.ProviderConfig{
			ID:     g.ID,
			Name:   g.Name,
			Models: models,
		})
	}
	if cfg.Models == nil {
		cfg.Models = make(map[config.SelectedModelType]config.SelectedModel)
	}
	sel := config.SelectedModel{
		Provider:        w.provider,
		Model:           w.model,
		ReasoningEffort: w.effort,
	}
	cfg.Models[config.SelectedModelTypeLarge] = sel
	cfg.Models[config.SelectedModelTypeSmall] = sel
}

// ---------------------------------------------------------------------------
// lifecycle + event forwarding
// ---------------------------------------------------------------------------

// Subscribe forwards workspace events to the Bubble Tea program.
func (w *DSHWorkspace) Subscribe(program *tea.Program) {
	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		for ev := range w.sessionBroker.Subscribe(ctx) {
			program.Send(ev)
		}
	}()
	go func() {
		defer wg.Done()
		for ev := range w.messageBroker.Subscribe(ctx) {
			program.Send(ev)
		}
	}()
	go func() {
		defer wg.Done()
		for ev := range w.perm.Subscribe(ctx) {
			program.Send(ev)
		}
	}()
	go func() {
		defer wg.Done()
		for ev := range w.perm.SubscribeNotifications(ctx) {
			program.Send(ev)
		}
	}()
	wg.Add(4)
	go func() {
		defer wg.Done()
		for ev := range w.questions.Subscribe(ctx) {
			program.Send(ev)
		}
	}()
	go func() {
		defer wg.Done()
		for ev := range w.notifyBroker.Subscribe(ctx) {
			program.Send(ev)
		}
	}()
	go func() {
		defer wg.Done()
		for ev := range w.runCompleteBroker.Subscribe(ctx) {
			program.Send(ev)
		}
	}()
	go func() {
		defer wg.Done()
		for ev := range w.questions.SubscribeNotifications(ctx) {
			program.Send(ev)
		}
	}()
	wg.Wait()
}

// Shutdown releases host resources.
func (w *DSHWorkspace) Shutdown() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.mu.Unlock()
	w.cancel()
	w.client.Close()
}

func (w *DSHWorkspace) onForwardedEvent(ev dsh.RemoteEvent) {
	switch ev.Kind {
	case dsh.EventEmit:
		w.handleHostEvent(ev)
	case dsh.EventWaterfall:
		go w.handleWaterfall(ev)
	}
}

func (w *DSHWorkspace) handleHostEvent(ev dsh.RemoteEvent) {
	switch ev.Event {
	case "api-session/status":
		if len(ev.Args) < 2 {
			return
		}
		var sid string
		var running bool
		_ = json.Unmarshal(ev.Args[0], &sid)
		_ = json.Unmarshal(ev.Args[1], &running)
		w.setRunning(sid, running)
	case "api-session/activity":
		if len(ev.Args) < 2 {
			return
		}
		var sid string
		var at int64
		_ = json.Unmarshal(ev.Args[0], &sid)
		_ = json.Unmarshal(ev.Args[1], &at)
		w.touchSession(sid, at)
	}
}

func (w *DSHWorkspace) handleWaterfall(ev dsh.RemoteEvent) {
	switch ev.Event {
	case "approval/request":
		w.answerApproval(ev)
	case "user-questions/request":
		w.answerQuestion(ev)
	default:
		_ = w.events.Delegate(w.ctx, ev.EventID)
	}
}

// ---------------------------------------------------------------------------
// sessions
// ---------------------------------------------------------------------------

func (w *DSHWorkspace) CreateSession(ctx context.Context, title string) (session.Session, error) {
	var res struct {
		SessionID string `json:"sessionId"`
	}
	err := w.client.DecodeValue(ctx, "session/create", map[string]any{
		"request": map[string]any{"cwd": w.workingDir},
	}, &res)
	if err != nil {
		return session.Session{}, err
	}
	if title != "" && title != "New Session" {
		_ = w.rename(ctx, res.SessionID, title)
	}
	sess := session.Session{
		ID:        res.SessionID,
		Title:     title,
		CreatedAt: time.Now().Unix(),
		UpdatedAt: time.Now().Unix(),
	}
	w.mu.Lock()
	st := w.stateLocked(res.SessionID)
	st.sess = sess
	w.order = appendUnique(w.order, res.SessionID)
	w.mu.Unlock()
	return sess, nil
}

func (w *DSHWorkspace) rename(ctx context.Context, sid, title string) error {
	_, err := w.client.Call(ctx, "session/rename", map[string]any{
		"request": map[string]any{"sessionId": sid, "title": title},
	})
	return err
}

func (w *DSHWorkspace) GetSession(ctx context.Context, sessionID string) (session.Session, error) {
	if err := w.refreshSessions(ctx); err != nil {
		slog.Warn("Failed to refresh harness sessions", "error", err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if st, ok := w.states[sessionID]; ok && st.sess.ID != "" {
		return st.sess, nil
	}
	return session.Session{}, fmt.Errorf("session %q not found", sessionID)
}

type dshSessionSummary struct {
	SessionID       string `json:"sessionId"`
	UpdatedAt       int64  `json:"updatedAt"`
	Running         bool   `json:"running"`
	Blank           bool   `json:"blank"`
	ParentSessionID string `json:"parentSessionId"`
	Origin          string `json:"origin"`
	Cwd             string `json:"cwd"`
	Projections     *struct {
		Kind   string `json:"kind"`
		Values struct {
			Title *string `json:"title"`
		} `json:"values"`
	} `json:"projections"`
}

type dshSessionList struct {
	Items []dshSessionSummary `json:"items"`
}

func (w *DSHWorkspace) refreshSessions(ctx context.Context) error {
	var list dshSessionList
	if err := w.client.DecodeValue(ctx, "session/list", map[string]any{"_request": map[string]any{}}, &list); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, item := range list.Items {
		st := w.stateLocked(item.SessionID)
		title := st.sess.Title
		if item.Projections != nil && item.Projections.Values.Title != nil {
			title = *item.Projections.Values.Title
		}
		titleChanged := title != "" && title != st.sess.Title
		st.sess.ID = item.SessionID
		st.sess.Title = title
		st.sess.ParentSessionID = item.ParentSessionID
		st.sess.UpdatedAt = item.UpdatedAt / 1000
		st.running = item.Running
		if st.sess.CreatedAt == 0 {
			st.sess.CreatedAt = item.UpdatedAt / 1000
		}
		w.order = appendUnique(w.order, item.SessionID)
		if titleChanged {
			w.publishSession(st.sess)
		}
	}
	return nil
}

func (w *DSHWorkspace) ListSessions(ctx context.Context) ([]session.Session, error) {
	if err := w.refreshSessions(ctx); err != nil {
		slog.Warn("Failed to refresh harness sessions", "error", err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]session.Session, 0, len(w.order))
	for _, sid := range w.order {
		st := w.states[sid]
		if st == nil || st.sess.ID == "" {
			continue
		}
		out = append(out, st.sess)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].UpdatedAt > out[j].UpdatedAt })
	return out, nil
}

func (w *DSHWorkspace) SaveSession(ctx context.Context, sess session.Session) (session.Session, error) {
	w.mu.Lock()
	st := w.states[sess.ID]
	prevTitle := ""
	if st != nil {
		prevTitle = st.sess.Title
	}
	w.mu.Unlock()
	if sess.ID == "" {
		return sess, errors.New("cannot save a session without an id")
	}
	if sess.Title != "" && sess.Title != prevTitle {
		if err := w.rename(ctx, sess.ID, sess.Title); err != nil {
			return sess, err
		}
	}
	w.mu.Lock()
	st = w.stateLocked(sess.ID)
	st.sess = sess
	st.sess.UpdatedAt = time.Now().Unix()
	w.order = appendUnique(w.order, sess.ID)
	cp := st.sess
	w.mu.Unlock()
	w.publishSession(cp)
	return sess, nil
}

func (w *DSHWorkspace) DeleteSession(ctx context.Context, sessionID string) error {
	// The harness Remote API exposes no deletion endpoint; removing it
	// locally would only hide a session that still exists on the host.
	return errors.New("the harness backend does not support deleting sessions")
}

func (w *DSHWorkspace) CreateAgentToolSessionID(messageID, toolCallID string) string {
	return messageID + "-" + toolCallID
}

func (w *DSHWorkspace) ParseAgentToolSessionID(sessionID string) (string, string, bool) {
	parts := strings.SplitN(sessionID, "-", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func (w *DSHWorkspace) SetCurrentSession(_ context.Context, sessionID string) error {
	w.mu.Lock()
	w.current = sessionID
	w.mu.Unlock()
	return nil
}

// ---------------------------------------------------------------------------
// messages
// ---------------------------------------------------------------------------

func (w *DSHWorkspace) ListMessages(ctx context.Context, sessionID string) ([]message.Message, error) {
	if err := w.ensureFollow(ctx, sessionID); err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.states[sessionID]
	if st == nil {
		return nil, nil
	}
	out := make([]message.Message, len(st.messages))
	copy(out, st.messages)
	return out, nil
}

func (w *DSHWorkspace) ListUserMessages(ctx context.Context, sessionID string) ([]message.Message, error) {
	msgs, err := w.ListMessages(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var out []message.Message
	for _, m := range msgs {
		if m.Role == message.User {
			out = append(out, m)
		}
	}
	return out, nil
}

func (w *DSHWorkspace) ListAllUserMessages(context.Context) ([]message.Message, error) {
	// Only sessions this process has already observed have cached
	// transcripts; opening a follow stream for every stored session just
	// to seed prompt history would be wasteful.
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []message.Message
	for _, st := range w.states {
		if !st.loaded {
			continue
		}
		for _, msg := range st.messages {
			if msg.Role == message.User {
				out = append(out, msg)
			}
		}
	}
	return out, nil
}

func (w *DSHWorkspace) RoutesChannelEvents() bool { return true }

// ---------------------------------------------------------------------------
// agent
// ---------------------------------------------------------------------------

func (w *DSHWorkspace) AgentRun(ctx context.Context, sessionID, prompt string, attachments ...message.Attachment) error {
	var media []any
	var textParts []any
	for _, a := range attachments {
		if a.IsImage() {
			mime := a.MimeType
			switch mime {
			case "image/png", "image/jpeg", "image/webp", "image/gif":
			default:
				mime = "image/png"
			}
			part := map[string]any{
				"type":      "image",
				"mediaType": mime,
				"data":      base64.StdEncoding.EncodeToString(a.Content),
			}
			if a.FileName != "" {
				part["name"] = a.FileName
			}
			media = append(media, part)
			continue
		}
		if len(a.Content) > 0 {
			textParts = append(textParts, map[string]any{"type": "text", "text": string(a.Content)})
		}
	}
	content := append(media, textParts...)
	content = append(content, map[string]any{"type": "text", "text": prompt})
	if err := w.ensureFollow(ctx, sessionID); err != nil {
		return err
	}
	if line := strings.TrimSpace(prompt); strings.HasPrefix(line, "/") && len(attachments) == 0 {
		handled, err := w.tryRunCommand(ctx, sessionID, line)
		if err != nil {
			return err
		}
		if handled {
			return nil
		}
	}
	args := map[string]any{
		"request": map[string]any{
			"requestId":      uuid.NewString(),
			"sessionId":      sessionID,
			"mode":           "queue",
			"content":        content,
			"clientTimeZone": timeZone(),
		},
	}
	if !w.modelApplied(sessionID) {
		if err := w.applyConfiguredModel(ctx, sessionID); err != nil {
			slog.Warn("Failed to select the configured harness model", "error", err)
		}
	}
	if _, err := w.client.Call(ctx, "session/prompt", args); err != nil {
		return err
	}
	w.setRunning(sessionID, true)
	return nil
}

func (w *DSHWorkspace) modelApplied(sid string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.applied[sid]
}

// applyConfiguredModel pins the Crush-selected model onto the harness
// session before its first prompt, so the model picker governs new
// sessions instead of the host's saved default.
func (w *DSHWorkspace) applyConfiguredModel(ctx context.Context, sid string) error {
	cfg := w.store.Config()
	if cfg == nil {
		return nil
	}
	sel := cfg.Models[config.SelectedModelTypeLarge]
	if sel.Provider == "" || sel.Model == "" {
		return nil
	}
	req := map[string]any{"sessionId": sid, "provider": sel.Provider, "model": sel.Model}
	if sel.ReasoningEffort != "" {
		req["reasoningEffort"] = sel.ReasoningEffort
	}
	if _, err := w.client.Call(ctx, "session/selectModel", map[string]any{"request": req}); err != nil {
		return err
	}
	w.mu.Lock()
	w.applied[sid] = true
	w.provider = sel.Provider
	w.model = sel.Model
	w.mu.Unlock()
	return nil
}

func (w *DSHWorkspace) AgentRunChannel(ctx context.Context, channel, sessionID, prompt string, attachments ...message.Attachment) error {
	return w.AgentRun(ctx, sessionID, prompt, attachments...)
}

func (w *DSHWorkspace) AgentRunShellCommand(ctx context.Context, sessionID, command string, termWidth int, onProgress func(string), isFirstMessage bool) (proto.ShellCommandResponse, error) {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = w.workingDir
	out, err := cmd.CombinedOutput()
	resp := proto.ShellCommandResponse{Output: string(out)}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			resp.ExitCode = exitErr.ExitCode()
			return resp, nil
		}
		return resp, err
	}
	return resp, nil
}

func (w *DSHWorkspace) AgentCancel(sessionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := w.client.Call(ctx, "session/cancel", map[string]any{
		"request": map[string]any{"sessionId": sessionID},
	})
	if err != nil {
		slog.Warn("Failed to cancel harness session", "error", err)
	}
}

func (w *DSHWorkspace) AgentIsBusy() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.current != "" {
		if st := w.states[w.current]; st != nil {
			return st.running
		}
	}
	for _, st := range w.states {
		if st.running {
			return true
		}
	}
	return false
}

func (w *DSHWorkspace) AgentIsSessionBusy(sessionID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.states[sessionID]
	return st != nil && st.running
}

func (w *DSHWorkspace) AgentModel() AgentModel {
	w.mu.Lock()
	provider, model, modelName, effort := w.provider, w.model, w.modelName, w.effort
	w.mu.Unlock()
	return AgentModel{
		CatwalkCfg: catwalk.Model{
			ID:               model,
			Name:             modelName,
			ContextWindow:    1_048_576,
			DefaultMaxTokens: 393216,
		},
		ModelCfg: config.SelectedModel{
			Provider:        provider,
			Model:           model,
			ReasoningEffort: effort,
		},
	}
}

func (w *DSHWorkspace) AgentIsReady() bool { return true }

func (w *DSHWorkspace) AgentReadyErr() error { return nil }

func (w *DSHWorkspace) AgentQueuedPrompts(string) int { return 0 }

func (w *DSHWorkspace) AgentQueuedPromptsList(string) []string { return nil }

func (w *DSHWorkspace) AgentClearQueue(string) {}

func (w *DSHWorkspace) AgentSetMain(string) error { return nil }

// SetSessionModel asks the harness to switch the session's model.
func (w *DSHWorkspace) SetSessionModel(ctx context.Context, sessionID string, sel config.SelectedModel) error {
	if sel.Model == "" {
		return nil
	}
	req := map[string]any{"sessionId": sessionID, "provider": sel.Provider, "model": sel.Model}
	if sel.ReasoningEffort != "" {
		req["reasoningEffort"] = sel.ReasoningEffort
	}
	_, err := w.client.Call(ctx, "session/selectModel", map[string]any{"request": req})
	return err
}

// errDSHUnsupported reports a Workspace capability the harness does not
// expose. The TUI hides these actions for the dsh backend.
var errDSHUnsupported = errors.New("the dsh backend does not support this action")

func (w *DSHWorkspace) AgentRestoreSummarize(context.Context, string) error {
	return errDSHUnsupported
}

func (w *DSHWorkspace) AgentSummarizePreview(context.Context, string, string) (compaction.Preview, error) {
	return compaction.Preview{}, errDSHUnsupported
}

func (w *DSHWorkspace) AgentConfirmSummarize(context.Context, string, compaction.Preview) error {
	return errDSHUnsupported
}

func (w *DSHWorkspace) AgentDiscardSummarize(context.Context, string, string) error {
	return errDSHUnsupported
}

func (w *DSHWorkspace) AgentRunningBackgroundJobs(string) int { return 0 }

func (w *DSHWorkspace) AgentSessionStatus(string) (bool, AgentModel) {
	return w.AgentIsBusy(), w.AgentModel()
}

func (w *DSHWorkspace) UpdateAgentModel(ctx context.Context) error {
	cfg := w.store.Config()
	if cfg == nil {
		return nil
	}
	sel := cfg.Models[config.SelectedModelTypeLarge]
	if sel.Model == "" {
		return nil
	}
	w.mu.Lock()
	w.provider = sel.Provider
	w.model = sel.Model
	w.mu.Unlock()
	w.mu.Lock()
	sid := w.current
	w.mu.Unlock()
	if sid == "" {
		return nil
	}
	req := map[string]any{"sessionId": sid, "provider": sel.Provider, "model": sel.Model}
	if sel.ReasoningEffort != "" {
		req["reasoningEffort"] = sel.ReasoningEffort
	}
	_, err := w.client.Call(ctx, "session/selectModel", map[string]any{"request": req})
	return err
}

func (w *DSHWorkspace) InitCoderAgent(context.Context) error { return nil }

func (w *DSHWorkspace) InitCoderAgentNonInteractive(context.Context) error { return nil }

func (w *DSHWorkspace) GetDefaultSmallModel(string) config.SelectedModel {
	if cfg := w.store.Config(); cfg != nil {
		return cfg.Models[config.SelectedModelTypeSmall]
	}
	return config.SelectedModel{}
}

// ---------------------------------------------------------------------------
// permissions + questions
// ---------------------------------------------------------------------------

func (w *DSHWorkspace) PermissionGrant(perm permission.PermissionRequest) bool {
	return w.perm.Grant(perm)
}

func (w *DSHWorkspace) PermissionGrantPersistent(perm permission.PermissionRequest) bool {
	return w.perm.GrantPersistent(perm)
}

func (w *DSHWorkspace) PermissionDeny(perm permission.PermissionRequest) bool {
	return w.perm.Deny(perm)
}

func (w *DSHWorkspace) PermissionMode() permission.PermissionMode {
	return w.perm.PermissionMode()
}

func (w *DSHWorkspace) PermissionSetMode(mode permission.PermissionMode) {
	w.perm.SetPermissionMode(mode)
}

func (w *DSHWorkspace) answerApproval(ev dsh.RemoteEvent) {
	var req struct {
		ToolName      string `json:"toolName"`
		CallID        string `json:"callId"`
		Reason        string `json:"reason"`
		DisplayReason struct {
			EN string `json:"en"`
		} `json:"displayReason"`
	}
	_ = json.Unmarshal(ev.Request, &req)
	description := req.Reason
	if description == "" {
		description = req.DisplayReason.EN
	}
	if description == "" {
		description = fmt.Sprintf("DeepSeek Harness wants to use the %s tool.", req.ToolName)
	}
	granted, err := w.perm.Request(w.ctx, permission.CreatePermissionRequest{
		SessionID:   ev.AgentID,
		ToolCallID:  req.CallID,
		ToolName:    req.ToolName,
		Description: description,
		Action:      "execute",
		Path:        w.workingDir,
	})
	answerCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err != nil {
		_ = w.events.Answer(answerCtx, ev.EventID, "cancelled")
		return
	}
	if granted {
		_ = w.events.Answer(answerCtx, ev.EventID, "allowed-once")
		return
	}
	_ = w.events.Answer(answerCtx, ev.EventID, "rejected")
}

func (w *DSHWorkspace) answerQuestion(ev dsh.RemoteEvent) {
	var req struct {
		CallID    string `json:"callId"`
		Questions []struct {
			ID          string `json:"id"`
			Question    string `json:"question"`
			Detail      string `json:"detail"`
			Header      string `json:"header"`
			MultiSelect bool   `json:"multiSelect"`
			Options     []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
	}
	_ = json.Unmarshal(ev.Request, &req)

	crushReq := question.Request{
		ID:         uuid.NewString(),
		SessionID:  ev.AgentID,
		ToolCallID: req.CallID,
	}
	for _, q := range req.Questions {
		item := question.Question{
			ID:          q.ID,
			Text:        q.Question,
			Description: q.Detail,
			Label:       q.Header,
		}
		if item.Description == "" {
			item.Description = "DeepSeek Harness is asking for your input."
		}
		if len(q.Options) > 0 {
			item.Type = question.TypeSingleChoice
			if q.MultiSelect {
				item.Type = question.TypeMultiChoice
			}
			for _, o := range q.Options {
				item.Choices = append(item.Choices, question.Choice{
					ID:          o.Label,
					Label:       o.Label,
					Description: o.Description,
				})
			}
		} else {
			item.Type = question.TypeFreeText
		}
		crushReq.Questions = append(crushReq.Questions, item)
	}
	if len(crushReq.Questions) > 1 {
		crushReq.ConfirmTitle = "DeepSeek Harness needs your input"
		crushReq.ConfirmDescription = "Answer the questions to continue the run."
	}

	answers, err := w.questions.Ask(w.ctx, crushReq)
	answerCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err != nil {
		_ = w.events.Answer(answerCtx, ev.EventID, map[string]any{"cancelled": true})
		return
	}
	out := map[string]any{"answers": []any{}}
	list := make([]map[string]any, 0, len(answers))
	for _, a := range answers {
		labels := append([]string{}, a.SelectedIDs...)
		list = append(list, map[string]any{
			"id":       a.QuestionID,
			"selected": labels,
			"custom":   a.FillInText,
		})
	}
	out["answers"] = list
	_ = w.events.Answer(answerCtx, ev.EventID, out)
}

func (w *DSHWorkspace) QuestionAnswer(batchID string, responses []question.Answer) bool {
	return w.questions.Answer(batchID, responses)
}

func (w *DSHWorkspace) QuestionCancel(batchID string) bool { return w.questions.Cancel(batchID) }

// ---------------------------------------------------------------------------
// host, pinentry, ssh, files, history
// ---------------------------------------------------------------------------

// PersistShellCommand cannot store the result locally: the conversation
// lives in the harness, which owns the session database.
func (w *DSHWorkspace) PersistShellCommand(context.Context, string, string, string, int) error {
	return errDSHUnsupported
}

func (w *DSHWorkspace) HostContext(context.Context) (proto.HostContext, error) {
	return proto.HostContext{}, nil
}

func (w *DSHWorkspace) PinentryRespond(string, string) bool { return false }
func (w *DSHWorkspace) PinentryCancel(string) bool          { return false }
func (w *DSHWorkspace) SSHRespond(string, string) bool      { return false }
func (w *DSHWorkspace) SSHCancel(string) bool               { return false }

func (w *DSHWorkspace) FileTrackerRecordRead(context.Context, string, string) {}
func (w *DSHWorkspace) FileTrackerLastReadTime(context.Context, string, string) time.Time {
	return time.Time{}
}

func (w *DSHWorkspace) FileTrackerListReadFiles(context.Context, string) ([]string, error) {
	return nil, nil
}

func (w *DSHWorkspace) ListSessionHistory(context.Context, string) ([]history.File, error) {
	return nil, nil
}

// ---------------------------------------------------------------------------
// LSP
// ---------------------------------------------------------------------------

func (w *DSHWorkspace) LSPStart(context.Context, string) {}
func (w *DSHWorkspace) LSPStopAll(context.Context)       {}
func (w *DSHWorkspace) LSPGetStates() map[string]LSPClientInfo {
	return nil
}

func (w *DSHWorkspace) LSPGetDiagnosticCounts(string) lsp.DiagnosticCounts {
	return lsp.DiagnosticCounts{}
}

// ---------------------------------------------------------------------------
// config
// ---------------------------------------------------------------------------

func (w *DSHWorkspace) Config() *config.Config { return w.store.Config() }

func (w *DSHWorkspace) WorkingDir() string { return w.workingDir }

func (w *DSHWorkspace) ShouldOnboard() bool { return w.store.ShouldOnboard() }

func (w *DSHWorkspace) GitBranch(context.Context) (string, error) { return "", nil }

func (w *DSHWorkspace) Resolver() config.VariableResolver { return w.store.Resolver() }

func (w *DSHWorkspace) UpdatePreferredModel(scope config.Scope, modelType config.SelectedModelType, model config.SelectedModel) error {
	if err := w.store.UpdatePreferredModel(scope, modelType, model); err != nil {
		return err
	}
	w.mu.Lock()
	w.provider = model.Provider
	w.model = model.Model
	w.effort = model.ReasoningEffort
	w.mu.Unlock()
	return nil
}

func (w *DSHWorkspace) SetCompactMode(scope config.Scope, enabled bool) error {
	return w.store.SetCompactMode(scope, enabled)
}

func (w *DSHWorkspace) SetProviderAPIKey(scope config.Scope, providerID string, apiKey any) error {
	return w.store.SetConfigField(scope, "providers."+providerID+".api_key", apiKey)
}

func (w *DSHWorkspace) SetConfigField(scope config.Scope, key string, value any) error {
	return w.store.SetConfigField(scope, key, value)
}

func (w *DSHWorkspace) SetConfigFields(scope config.Scope, fields map[string]any) error {
	return w.store.SetConfigFields(scope, fields)
}

func (w *DSHWorkspace) RemoveConfigField(scope config.Scope, key string) error {
	return w.store.RemoveConfigField(scope, key)
}

func (w *DSHWorkspace) ImportCopilot() (*oauth.Token, bool) { return nil, false }
func (w *DSHWorkspace) RefreshOAuthToken(context.Context, config.Scope, string) error {
	return nil
}

func (w *DSHWorkspace) ProjectNeedsInitialization() (bool, error) { return false, nil }
func (w *DSHWorkspace) MarkProjectInitialized() error             { return nil }
func (w *DSHWorkspace) InitializePrompt() (string, error)         { return "", nil }

// ---------------------------------------------------------------------------
// MCP
// ---------------------------------------------------------------------------

func (w *DSHWorkspace) MCPRefreshPrompts(context.Context, string)   {}
func (w *DSHWorkspace) MCPRefreshResources(context.Context, string) {}
func (w *DSHWorkspace) ReadMCPResource(context.Context, string, string) ([]MCPResourceContents, error) {
	return nil, nil
}

func (w *DSHWorkspace) ListMCPPrompts(context.Context) ([]commands.MCPPrompt, error) {
	return nil, nil
}

func (w *DSHWorkspace) GetMCPPrompt(string, string, map[string]string) (string, error) {
	return "", nil
}
func (w *DSHWorkspace) EnableDockerMCP(context.Context) error { return nil }
func (w *DSHWorkspace) DisableDockerMCP() error               { return nil }
func (w *DSHWorkspace) MCPSetServerDisabled(context.Context, string, bool) error {
	return w.mcpUnsupported()
}

func (w *DSHWorkspace) MCPSetServerConfigDisabled(context.Context, string, bool) error {
	return w.mcpUnsupported()
}
func (w *DSHWorkspace) MCPAuthenticate(context.Context, string) error { return nil }
func (w *DSHWorkspace) MCPPendingAuth() []mcp.PendingAuthServer       { return nil }
func (w *DSHWorkspace) MCPAuthURL(string) string                      { return "" }

func (w *DSHWorkspace) SkillsDisabled(context.Context) ([]string, error)     { return nil, nil }
func (w *DSHWorkspace) SkillSetDisabled(context.Context, string, bool) error { return nil }
func (w *DSHWorkspace) SkillsEnabled(context.Context) ([]string, error)      { return nil, nil }
func (w *DSHWorkspace) SkillSetConfigDisabled(context.Context, string, bool) error {
	return nil
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func (w *DSHWorkspace) stateLocked(sid string) *dshSessionState {
	st := w.states[sid]
	if st == nil {
		st = &dshSessionState{
			sess:      session.Session{ID: sid},
			msgIdx:    make(map[string]int),
			toolIdx:   make(map[string]int),
			liveTools: make(map[string]int),
			loadedCh:  make(chan struct{}),
		}
		w.states[sid] = st
	}
	return st
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

func (w *DSHWorkspace) publishSession(sess session.Session) {
	w.sessionBroker.PublishMustDeliver(w.ctx, pubsub.UpdatedEvent, sess)
}

func (w *DSHWorkspace) publishMessage(evType pubsub.EventType, msg message.Message) {
	w.messageBroker.PublishMustDeliver(w.ctx, evType, msg)
}

func (w *DSHWorkspace) publishMessageDelta(msg message.Message) {
	w.messageBroker.Publish(pubsub.UpdatedEvent, msg)
}

func (w *DSHWorkspace) setRunning(sid string, running bool) {
	w.mu.Lock()
	st := w.stateLocked(sid)
	st.running = running
	sess := st.sess
	w.mu.Unlock()
	w.publishSession(sess)
}

// syncProjections refreshes the title and usage facts the host folds into
// per-session projections.
func (w *DSHWorkspace) syncProjections(sid string) {
	ctx, cancel := context.WithTimeout(w.ctx, 15*time.Second)
	defer cancel()
	var v struct {
		Values struct {
			Title      *string `json:"title"`
			TokenUsage struct {
				UncachedInputTokens int64 `json:"uncachedInputTokens"`
				OutputTokens        int64 `json:"outputTokens"`
				CacheReadTokens     int64 `json:"cacheReadTokens"`
				CacheWriteTokens    int64 `json:"cacheWriteTokens"`
			} `json:"tokenUsage"`
			ModelSelection struct {
				LastUsed struct {
					Provider string `json:"provider"`
					Model    string `json:"model"`
				} `json:"lastUsed"`
			} `json:"modelSelection"`
			Todos []struct {
				Content string `json:"content"`
				Status  string `json:"status"`
			} `json:"todos"`
		} `json:"values"`
	}
	if err := w.client.DecodeValue(ctx, "session/projections", map[string]any{
		"request": map[string]any{"sessionId": sid},
	}, &v); err != nil {
		return
	}
	w.mu.Lock()
	st := w.states[sid]
	if st == nil {
		w.mu.Unlock()
		return
	}
	if v.Values.Title != nil && *v.Values.Title != "" && st.sess.Title != *v.Values.Title {
		st.sess.Title = *v.Values.Title
	}
	in := v.Values.TokenUsage.UncachedInputTokens + v.Values.TokenUsage.CacheReadTokens + v.Values.TokenUsage.CacheWriteTokens
	if in > 0 {
		st.sess.PromptTokens = in
	}
	if v.Values.TokenUsage.OutputTokens > 0 {
		st.sess.CompletionTokens = v.Values.TokenUsage.OutputTokens
	}
	if v.Values.ModelSelection.LastUsed.Provider != "" {
		w.provider = v.Values.ModelSelection.LastUsed.Provider
		w.model = v.Values.ModelSelection.LastUsed.Model
	}
	if v.Values.Todos != nil {
		todos := make([]session.Todo, 0, len(v.Values.Todos))
		for _, item := range v.Values.Todos {
			todos = append(todos, session.Todo{
				Content: item.Content,
				Status:  session.TodoStatus(item.Status),
			})
		}
		st.sess.Todos = todos
	}
	sess := st.sess
	w.mu.Unlock()
	w.publishSession(sess)
}

func (w *DSHWorkspace) touchSession(sid string, atMs int64) {
	at := atMs / 1000
	w.mu.Lock()
	st := w.stateLocked(sid)
	st.sess.UpdatedAt = at
	w.order = appendUnique(w.order, sid)
	sess := st.sess
	w.mu.Unlock()
	w.publishSession(sess)
}

func timeZone() string {
	if tz := os.Getenv("TZ"); tz != "" {
		return tz
	}
	return "UTC"
}

var _ Workspace = (*DSHWorkspace)(nil)
