package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/agent"
	"github.com/charmbracelet/crush/internal/backend"
	botctx "github.com/charmbracelet/crush/internal/bot/context"
	"github.com/charmbracelet/crush/internal/bot/store"
	"github.com/charmbracelet/crush/internal/projects"
	"github.com/charmbracelet/crush/internal/proto"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/google/uuid"
)

const (
	maxCoordinatorSteps   = 24
	compactionTimeout     = 5 * time.Minute
	foregroundWaitTimeout = 2 * time.Minute
	schedulePollInterval  = 15 * time.Second
)

var backgroundRetryDelays = []time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
}

// Options configures the Bot Coordinator service.
type Options struct {
	Name                 string
	SelfURL              string
	HomeDir              string
	MemoryEnabled        bool
	HelperAgents         bool
	VerdictGate          bool
	ReviewChecks         bool
	MaxActiveAssignments int
	Peers                map[string]PeerConfig
	TrustedPGPKeys       map[string]string
	// ModelProvider overrides how the coordinator resolves its LLM (used in tests).
	ModelProvider func(ctx context.Context) (agent.Model, error)
}

// StatusSnapshot reports live diagnostics of the Bot Coordinator and its context state.
type StatusSnapshot struct {
	BotName            string                      `json:"bot_name,omitempty"`
	MainSessionID      string                      `json:"main_session_id"`
	SegmentID          string                      `json:"segment_id"`
	SegmentStartedAtMs int64                       `json:"segment_started_at_ms"`
	LastTurnAtMs       int64                       `json:"last_turn_at_ms"`
	Busy               bool                        `json:"busy"`
	ActiveMessages     int                         `json:"active_messages"`
	EstimatedTokens    int                         `json:"estimated_tokens"`
	Budget             botctx.SegmentContextBudget `json:"budget"`
	Layers             botctx.TurnStateLayers      `json:"layers"`
	SpacesCount        int                         `json:"spaces_count"`
	OpenTasksCount     int                         `json:"open_tasks_count"`
	ActiveLedgerCount  int                         `json:"active_ledger_count"`
	UnreadInboxCount   int                         `json:"unread_inbox_count"`
	MemoryEnabled      bool                        `json:"memory_enabled"`
	HelperAgents       bool                        `json:"helper_agents"`
	VerdictGate        bool                        `json:"verdict_gate"`
	ReviewChecks       bool                        `json:"review_checks"`
}

type queuedTurn struct {
	reasons         []botctx.WakeReason
	userKind        store.UserKind
	prompt          string
	attachments     []store.MessageAttachment
	reportedTaskIDs map[string]struct{}
	taskID          string
	spaceID         string
}

type readyCompaction struct {
	segmentID    string
	coveredCount int
	prefixDigest string
	parsed       *botctx.ParsedSegmentCheckpoint
	refs         botctx.ResolvedCheckpointRefs
	covered      []store.Message
	tokensBefore int
	createdAtMs  int64
}

type pendingQuestionWaiter struct {
	question PendingQuestion
	ch       chan string
}

// Service is Crush's Bunny-style Bot Coordinator running on top of `server.Server`
// and `backend.Backend`. It owns the persistent coordinator main conversation,
// faithful segment context management, task spaces, working-state ledger,
// isolated memory, conversation search, and delegated task orchestration.
type Service struct {
	opts        Options
	backend     *backend.Backend
	store       *store.Store
	spaces      *SpaceService
	memory      *MemoryService
	assignments *AssignmentManager
	prefixes    *botctx.FrozenTurnPrefixes
	events      *pubsub.Broker[Event]

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Coordinator workspace on backend (lazily opened for LLM model resolution).
	wsMu       sync.Mutex
	homeWSID   string
	homeClient string

	// Session & segment state.
	stateMu            sync.Mutex
	mainSessionID      string
	segmentID          string
	segmentStartedAtMs int64
	lastTurnAtMs       int64
	lastModelReqAt     time.Time
	providerSessionID  string
	segmentPrefixLen   int
	busy               bool
	turnCancel         context.CancelFunc
	pendingTurns       []queuedTurn
	steerQueue         []queuedTurn
	batchedReports     []TaskReportEvent
	batchedInbox       []store.InboxMessage

	// Background compaction state.
	compactMu          sync.Mutex
	compactRunning     bool
	compactCancel      context.CancelFunc
	compactReady       *readyCompaction
	compactFailures    int
	compactNextRetryAt time.Time

	// Blocking ask_user registry.
	askMu    sync.Mutex
	askWaits map[string]*pendingQuestionWaiter

	// Per-Bot OpenPGP keypair file synchronization.
	pgpMu sync.RWMutex
}

// NewService creates and initializes the Bot Coordinator service.
func NewService(ctx context.Context, b *backend.Backend, opts Options) (*Service, error) {
	if opts.HomeDir == "" {
		return nil, errors.New("bot home directory is required")
	}
	if err := os.MkdirAll(filepath.Join(opts.HomeDir, "home"), 0o700); err != nil {
		return nil, fmt.Errorf("failed to create bot home dir: %w", err)
	}
	st, err := store.Open(ctx, opts.HomeDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open bot store: %w", err)
	}

	svcCtx, cancel := context.WithCancel(context.Background())
	spaces := NewSpaceService(st, opts.HomeDir)
	mem := NewMemoryService(opts.HomeDir, opts.MemoryEnabled)

	s := &Service{
		opts:       opts,
		backend:    b,
		store:      st,
		spaces:     spaces,
		memory:     mem,
		prefixes:   botctx.NewFrozenTurnPrefixes(),
		events:     pubsub.NewBroker[Event](),
		ctx:        svcCtx,
		cancel:     cancel,
		homeClient: uuid.NewString(),
		askWaits:   make(map[string]*pendingQuestionWaiter),
	}

	s.assignments = NewAssignmentManager(
		b, st, spaces, opts.HomeDir,
		opts.MaxActiveAssignments, opts.VerdictGate, opts.ReviewChecks,
		s.onTaskReport,
		func(t store.AssignmentTask) {
			s.publishEvent(Event{Type: EventTaskUpdate, SessionID: s.MainSessionID(), TimestampMs: time.Now().UnixMilli(), Task: &t})
		},
	)

	if err := s.loadOrInitSessionState(ctx); err != nil {
		_ = st.Close()
		cancel()
		return nil, err
	}

	if err := s.assignments.Recover(ctx); err != nil {
		slog.Warn("Bot assignment startup recovery encountered errors", "error", err)
	}

	s.seedConfiguredTrustedKeys(ctx)
	s.startScheduleTicker()
	return s, nil
}

// Close shuts down background compaction, watchers, schedule ticker, and SQLite.
func (s *Service) Close() error {
	s.cancel()
	s.discardPendingCompaction()
	s.assignments.Close()
	s.wg.Wait()
	s.events.Shutdown()
	return s.store.Close()
}

// Store exposes the underlying Bot SQLite store for HTTP handlers and tests.
func (s *Service) Store() *store.Store { return s.store }

// Spaces exposes the SpaceService.
func (s *Service) Spaces() *SpaceService { return s.spaces }

// Memory exposes the MemoryService.
func (s *Service) Memory() *MemoryService { return s.memory }

// Assignments exposes the AssignmentManager.
func (s *Service) Assignments() *AssignmentManager { return s.assignments }

// Prefixes exposes FrozenTurnPrefixes (e.g., to notify MemoryEdited on settings edits).
func (s *Service) Prefixes() *botctx.FrozenTurnPrefixes { return s.prefixes }

// SubscribeEvents subscribes to live Bot coordinator events.
func (s *Service) SubscribeEvents(ctx context.Context) <-chan pubsub.Event[Event] {
	return s.events.Subscribe(ctx)
}

// MainSessionID returns the active Bot main conversation session ID.
func (s *Service) MainSessionID() string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.mainSessionID
}

func (s *Service) loadOrInitSessionState(ctx context.Context) error {
	now := time.Now().UnixMilli()
	var mainID string
	ok, err := s.store.GetSetting(ctx, "main_session_id", &mainID)
	if err != nil {
		return err
	}
	if !ok || mainID == "" {
		mainID = "bot_main_" + uuid.NewString()[:8]
		_ = s.store.SetSetting(ctx, "main_session_id", mainID)
		_ = s.store.SetSetting(ctx, "initialized_at_ms", now)
	}
	var segID string
	if ok, _ := s.store.GetSetting(ctx, "segment_id", &segID); !ok || segID == "" {
		segID = "seg_" + uuid.NewString()[:8]
		_ = s.store.SetSetting(ctx, "segment_id", segID)
	}
	var segStart int64
	if ok, _ := s.store.GetSetting(ctx, "segment_started_at_ms", &segStart); !ok || segStart == 0 {
		segStart = now
		_ = s.store.SetSetting(ctx, "segment_started_at_ms", segStart)
	}
	var lastTurn int64
	_, _ = s.store.GetSetting(ctx, "last_turn_at_ms", &lastTurn)
	var provSess string
	if ok, _ := s.store.GetSetting(ctx, "provider_session_id", &provSess); !ok || provSess == "" {
		provSess = uuid.NewString()
		_ = s.store.SetSetting(ctx, "provider_session_id", provSess)
	}
	var prefixLen int
	_, _ = s.store.GetSetting(ctx, "segment_prefix_len", &prefixLen)

	s.stateMu.Lock()
	s.mainSessionID = mainID
	s.segmentID = segID
	s.segmentStartedAtMs = segStart
	s.lastTurnAtMs = lastTurn
	s.providerSessionID = provSess
	s.segmentPrefixLen = prefixLen
	s.stateMu.Unlock()
	return nil
}

// SendUserMessage sends a user message to the Bot Coordinator.
// If the coordinator is currently busy on a turn, the message is injected as a
// mid-turn user steer (getting its own `<wake reasons="user" />` + `<bot-recall>`
// precheck pointers at the next step); otherwise it starts a new turn asynchronously.
func (s *Service) SendUserMessage(prompt string, attachments []store.MessageAttachment) (string, bool) {
	turn := queuedTurn{
		reasons:     []botctx.WakeReason{botctx.WakeUser},
		userKind:    store.UserKindTyped,
		prompt:      strings.TrimSpace(prompt),
		attachments: attachments,
	}
	s.stateMu.Lock()
	if s.busy {
		s.steerQueue = append(s.steerQueue, turn)
		sid := s.mainSessionID
		s.stateMu.Unlock()
		return sid, true
	}
	s.pendingTurns = append(s.pendingTurns, turn)
	sid := s.mainSessionID
	s.stateMu.Unlock()

	s.triggerDrain()
	return sid, false
}

// CancelTurn cancels the active coordinator turn if one is running.
func (s *Service) CancelTurn() bool {
	s.stateMu.Lock()
	cancel := s.turnCancel
	s.stateMu.Unlock()
	if cancel != nil {
		cancel()
		return true
	}
	return false
}

// AnswerQuestion delivers the user's answer to a pending blocking `ask_user` prompt.
func (s *Service) AnswerQuestion(questionID, answer string) error {
	s.askMu.Lock()
	w, ok := s.askWaits[questionID]
	if ok {
		delete(s.askWaits, questionID)
	}
	s.askMu.Unlock()
	if !ok {
		return fmt.Errorf("question %q not found or already answered", questionID)
	}
	select {
	case w.ch <- answer:
	default:
	}
	return nil
}

func (s *Service) askUserBlocking(ctx context.Context, sessionID, question string, options []string) (string, error) {
	q := PendingQuestion{
		ID:        "q_" + uuid.NewString()[:8],
		SessionID: sessionID,
		Question:  question,
		Options:   options,
		CreatedMs: time.Now().UnixMilli(),
	}
	ch := make(chan string, 1)
	s.askMu.Lock()
	s.askWaits[q.ID] = &pendingQuestionWaiter{question: q, ch: ch}
	s.askMu.Unlock()

	s.publishEvent(Event{
		Type:        EventAskUser,
		SessionID:   sessionID,
		TimestampMs: q.CreatedMs,
		Question:    &q,
	})

	select {
	case ans := <-ch:
		return ans, nil
	case <-ctx.Done():
		s.askMu.Lock()
		delete(s.askWaits, q.ID)
		s.askMu.Unlock()
		return "", ctx.Err()
	}
}

// onTaskReport batches task completions and flushes them in a dedicated system-woken
// turn ONLY after the coordinator settles (never interrupting a running turn).
func (s *Service) onTaskReport(ev TaskReportEvent) {
	s.stateMu.Lock()
	s.batchedReports = append(s.batchedReports, ev)
	busy := s.busy
	s.stateMu.Unlock()
	if !busy {
		s.flushBatchedReports()
	}
}

func (s *Service) flushBatchedReports() {
	s.stateMu.Lock()
	if s.busy || len(s.batchedReports) == 0 {
		s.stateMu.Unlock()
		return
	}
	reports := s.batchedReports
	s.batchedReports = nil

	var blocks []string
	reportedIDs := make(map[string]struct{}, len(reports))
	for _, r := range reports {
		reportedIDs[r.Task.SessionID] = struct{}{}
		blocks = append(blocks, formatTaskReportXML(r))
	}
	s.pendingTurns = append(s.pendingTurns, queuedTurn{
		reasons:         []botctx.WakeReason{botctx.WakeTaskReport},
		userKind:        store.UserKindReport,
		prompt:          strings.Join(blocks, "\n\n"),
		reportedTaskIDs: reportedIDs,
		taskID:          reports[0].Task.SessionID,
		spaceID:         reports[0].Task.SpaceID,
	})
	s.stateMu.Unlock()
	s.triggerDrain()
}

func formatTaskReportXML(r TaskReportEvent) string {
	var sb strings.Builder
	tag := "task-report"
	if r.IsVerdictNotice {
		tag = "verdict-notice"
	}
	fmt.Fprintf(&sb, "<%s task_id=\"%s\" title=%q status=\"%s\"", tag, r.Task.SessionID, r.Task.Title, r.Status)
	if r.ReviewedTaskID != "" {
		fmt.Fprintf(&sb, " review_of=\"%s\"", r.ReviewedTaskID)
	}
	sb.WriteString(">\n")
	if r.UserInitiated {
		sb.WriteString("发起：用户在任务会话里发起的一轮\n")
	}
	if r.Error != "" {
		fmt.Fprintf(&sb, "错误：%s\n", r.Error)
	}
	reply := strings.TrimSpace(r.Reply)
	if len([]rune(reply)) > TaskReportReplyExcerptChars {
		reply = string([]rune(reply)[:TaskReportReplyExcerptChars]) + "…"
	}
	if reply != "" {
		fmt.Fprintf(&sb, "最终回复：\n%s\n", reply)
	}
	if len(r.Task.Deliverables) > 0 {
		sb.WriteString("交付文件：\n")
		for _, d := range r.Task.Deliverables {
			fmt.Fprintf(&sb, "- [%s] %s (%s)\n", d.Type, d.Src, d.Name)
		}
	}
	if len(r.Task.Evidence) > 0 {
		sb.WriteString("核对材料：\n")
		for _, e := range r.Task.Evidence {
			fmt.Fprintf(&sb, "- [%s] %s (%s)\n", e.Type, e.Src, e.Name)
		}
	}
	if len(r.Checks) > 0 {
		sb.WriteString("<review-checks>\n")
		for _, c := range r.Checks {
			state := "PASS"
			if !c.Passed {
				state = "FAIL"
			}
			fmt.Fprintf(&sb, "- [%s] %s %s: %s\n", state, c.Check.Kind, c.Check.File, c.Detail)
		}
		sb.WriteString("</review-checks>\n")
	}
	fmt.Fprintf(&sb, "</%s>", tag)
	return sb.String()
}

func (s *Service) triggerDrain() {
	s.stateMu.Lock()
	if s.busy || len(s.pendingTurns) == 0 {
		s.stateMu.Unlock()
		return
	}
	next := s.pendingTurns[0]
	s.pendingTurns = s.pendingTurns[1:]
	s.busy = true
	turnCtx, cancel := context.WithCancel(s.ctx)
	s.turnCancel = cancel
	s.stateMu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		s.executeTurn(turnCtx, next)
		s.stateMu.Lock()
		s.busy = false
		s.turnCancel = nil
		hasMore := len(s.pendingTurns) > 0
		hasReports := len(s.batchedReports) > 0
		hasInbox := len(s.batchedInbox) > 0
		s.stateMu.Unlock()

		if hasMore {
			s.triggerDrain()
		} else if hasReports {
			s.flushBatchedReports()
		} else if hasInbox {
			s.flushBatchedInbox()
		}
	}()
}

// RunTurnSync executes one turn synchronously and waits for it to finish (useful for tests/CLI).
func (s *Service) RunTurnSync(ctx context.Context, reasons []botctx.WakeReason, kind store.UserKind, prompt string, attachments []store.MessageAttachment) error {
	s.stateMu.Lock()
	if s.busy {
		s.stateMu.Unlock()
		return errors.New("bot coordinator is currently busy")
	}
	s.busy = true
	turnCtx, cancel := context.WithCancel(ctx)
	s.turnCancel = cancel
	s.stateMu.Unlock()

	defer func() {
		cancel()
		s.stateMu.Lock()
		s.busy = false
		s.turnCancel = nil
		s.stateMu.Unlock()
	}()

	return s.executeTurn(turnCtx, queuedTurn{
		reasons:     reasons,
		userKind:    kind,
		prompt:      prompt,
		attachments: attachments,
	})
}

func (s *Service) executeTurn(ctx context.Context, turn queuedTurn) error {
	nowMs := time.Now().UnixMilli()
	turnID := "turn_" + uuid.NewString()[:8]

	s.stateMu.Lock()
	sessionID := s.mainSessionID
	segID := s.segmentID
	prevTurnMs := s.lastTurnAtMs
	s.stateMu.Unlock()

	wakeStrs := make([]string, len(turn.reasons))
	for i, r := range turn.reasons {
		wakeStrs[i] = string(r)
	}
	s.publishEvent(Event{
		Type:        EventTurnStart,
		SessionID:   sessionID,
		TurnID:      turnID,
		TimestampMs: nowMs,
		WakeReasons: wakeStrs,
	})

	// 1. Resolve LLM model & segment context budget.
	mdl, err := s.resolveModel(ctx)
	if err != nil {
		s.emitTurnFailure(sessionID, turnID, wakeStrs, err)
		return err
	}
	contextWindow := int(mdl.CatwalkCfg.ContextWindow)
	if contextWindow <= 0 {
		contextWindow = 200_000
	}
	maxOut := int(mdl.CatwalkCfg.DefaultMaxTokens)
	if mdl.ModelCfg.MaxTokens > 0 {
		maxOut = int(mdl.ModelCfg.MaxTokens)
	}

	// 2. Commit any ready background compaction before starting this turn.
	s.commitReadyCompactionAtTurnStart(ctx, sessionID, mdl, contextWindow, maxOut, turn.prompt)

	// Re-read segmentID in case compaction committed a new segment.
	s.stateMu.Lock()
	segID = s.segmentID
	s.stateMu.Unlock()

	// 3. Expire overdue working-state entries.
	_, _ = s.store.ExpireWorkingStateEntries(ctx, nowMs)

	// 4. Build per-turn hidden `<wake>` + `<mcode-state mode="full|delta">` block.
	activeMsgs, err := s.store.ListActiveSegment(ctx, sessionID)
	if err != nil {
		s.emitTurnFailure(sessionID, turnID, wakeStrs, err)
		return err
	}
	frontIDs := make(map[string]struct{}, len(activeMsgs))
	for _, m := range activeMsgs {
		frontIDs[m.ID] = struct{}{}
	}

	userMsgID := "msg-" + uuid.NewString()[:8]
	var recallPointers []botctx.PrecheckPointer
	var recallErr error
	if turn.userKind == store.UserKindTyped || turn.userKind == store.UserKindQuestionnaire {
		pre := botctx.PrecheckConversation(ctx, s.store, botctx.PrecheckInput{
			SessionID:              sessionID,
			UserText:               turn.prompt,
			FrontContextMessageIDs: frontIDs,
			CurrentMessageIDs:      []string{userMsgID},
		})
		recallPointers = pre.Pointers
		if pre.Trace.Failed {
			recallErr = errors.New("recall precheck failed")
		}
	}

	hasBaseline, baseline, _ := s.store.LoadBaseline(ctx, sessionID)
	tasks, tasksErr := s.store.ListTasks(ctx, "")
	spacesSnap, spacesErr := s.spaces.Snapshots(ctx)
	ledgerEntries, ledgerErr := s.store.ListWorkingStateEntries(ctx)
	knownProjects := s.listKnownProjects(ctx)

	memBlock, memErr := s.memory.RenderPromptBlock()
	memUnreadable := s.opts.MemoryEnabled && memErr != nil

	preparedAtMs := time.Now().UnixMilli()
	deltaOut := botctx.RenderStateDeltaBlock(botctx.StateBlockInput{
		SessionID:           sessionID,
		NowMs:               preparedAtMs,
		PreviousTurnStartMs: prevTurnMs,
		WakeReasons:         turn.reasons,
		HasBaseline:         hasBaseline,
		Baseline:            baseline,
		Tasks:               tasks,
		TasksErr:            tasksErr,
		ReportedTaskIDs:     turn.reportedTaskIDs,
		Spaces:              spacesSnap,
		SpacesErr:           spacesErr,
		Projects:            knownProjects,
		Ledger:              ledgerEntries,
		LedgerErr:           ledgerErr,
		RecallPointers:      recallPointers,
		RecallErr:           recallErr,
		MemoryUnreadable:    memUnreadable,
	})

	// Persist hidden delta message + user/event message, then advance baseline transactionally.
	deltaMsg := store.Message{
		ID:          "msg-delta-" + uuid.NewString()[:8],
		SessionID:   sessionID,
		SegmentID:   segID,
		TurnID:      turnID,
		Active:      true,
		Role:        store.RoleCustom,
		CustomType:  store.CustomTypeStateDelta,
		Display:     false,
		Parts:       []store.MessagePart{{Type: "text", Text: deltaOut.Text}},
		CreatedAtMs: preparedAtMs,
		UpdatedAtMs: preparedAtMs,
	}
	if _, err := s.store.AppendMessage(ctx, deltaMsg); err != nil {
		s.emitTurnFailure(sessionID, turnID, wakeStrs, err)
		return err
	}

	isDisplayUser := turn.userKind == store.UserKindTyped || turn.userKind == store.UserKindQuestionnaire || turn.userKind == store.UserKindReport
	userParts := []store.MessagePart{{Type: "text", Text: turn.prompt}}
	for _, a := range turn.attachments {
		if a.Kind == "image" || a.Kind == "video" {
			userParts = append(userParts, store.MessagePart{
				Type:     a.Kind,
				AssetID:  a.AssetID,
				Name:     a.Name,
				MimeType: a.MimeType,
				DataB64:  a.DataB64,
			})
		}
	}
	userMsg := store.Message{
		ID:          userMsgID,
		SessionID:   sessionID,
		SegmentID:   segID,
		TurnID:      turnID,
		Active:      true,
		Role:        store.RoleUser,
		UserKind:    turn.userKind,
		Display:     isDisplayUser,
		Parts:       userParts,
		Attachments: turn.attachments,
		VisibleText: turn.prompt,
		SpaceID:     turn.spaceID,
		TaskID:      turn.taskID,
		CreatedAtMs: preparedAtMs + 1,
		UpdatedAtMs: preparedAtMs + 1,
	}
	if _, err := s.store.AppendMessage(ctx, userMsg); err != nil {
		s.emitTurnFailure(sessionID, turnID, wakeStrs, err)
		return err
	}
	// Commit delivery baseline ONLY after both messages are persisted.
	_ = s.store.AdvanceBaseline(ctx, sessionID, preparedAtMs, deltaOut.BaselineUpdates, deltaOut.BaselineDeletes)

	// 5. Build tools + apply FrozenTurnPrefixes for cache stability.
	isReviewTurn := len(turn.reportedTaskIDs) > 0
	observer := NewRoundBudgetObserver(isReviewTurn)
	ts := &turnToolState{
		sessionID:        sessionID,
		turnID:           turnID,
		observer:         observer,
		askedMessageIDs:  map[string]struct{}{userMsgID: {}},
		currentUserWords: turn.prompt,
	}
	liveTools := s.buildCoordinatorTools(ts)
	liveSystemPrompt := RenderCoordinatorSystemPrompt(PromptOptions{
		HelperAgents: s.opts.HelperAgents,
		Memory:       s.opts.MemoryEnabled,
		VerdictGate:  s.opts.VerdictGate,
		MemoryBlock:  memBlock,
		HomeDir:      s.opts.HomeDir,
	})

	s.stateMu.Lock()
	lastReqAt := s.lastModelReqAt
	s.stateMu.Unlock()

	cacheTTL := botctx.ResolvePromptCacheTTL(string(mdl.ModelCfg.Provider), false, "")
	frozen := s.prefixes.Apply(botctx.FrozenPrefixInput{
		SessionID:          sessionID,
		Now:                time.Now(),
		CacheTTL:           cacheTTL,
		LastModelRequestAt: lastReqAt,
		ModelKey:           mdl.ModelCfg.Provider + "/" + mdl.ModelCfg.Model,
		SystemPrompt:       liveSystemPrompt,
		Tools:              liveTools,
		MemoryUnreadable:   memUnreadable,
	})

	toolsByName := make(map[string]fantasy.AgentTool, len(frozen.Tools))
	fantasyTools := make([]fantasy.Tool, 0, len(frozen.Tools))
	var toolsSchemaBuf strings.Builder
	for _, t := range frozen.Tools {
		info := t.Info()
		toolsByName[info.Name] = t
		schema := map[string]any{
			"type":       "object",
			"properties": info.Parameters,
			"required":   info.Required,
		}
		if raw, err := json.Marshal(schema); err == nil {
			toolsSchemaBuf.WriteString(info.Name)
			toolsSchemaBuf.Write(raw)
		}
		fantasyTools = append(fantasyTools, fantasy.FunctionTool{
			Name:        info.Name,
			Description: info.Description,
			InputSchema: schema,
		})
	}
	toolsSchemaText := toolsSchemaBuf.String()

	budget := botctx.ResolveSegmentContextBudget(botctx.BudgetInput{
		ContextWindow:   contextWindow,
		MaxOutputTokens: maxOut,
		SystemTokens:    botctx.EstimateTokens(frozen.SystemPrompt) + botctx.EstimateTokens(toolsSchemaText),
		MemoryTokens:    botctx.EstimateTokens(memBlock),
		HasMemoryTokens: true,
	})

	// 6. Multi-step coordinator loop with foreground compaction, emergency rebuild,
	//    round budget enforcement, mid-turn steering, and end_turn termination.
	consumedUserInput := turn.userKind == store.UserKindTyped || turn.userKind == store.UserKindQuestionnaire
	resendsUsed := 0
	rebuildsUsed := 0
	var turnErr error

	for step := 0; step < maxCoordinatorSteps; step++ {
		if ctx.Err() != nil {
			turnErr = ctx.Err()
			break
		}
		observer.BeginStep(step)

		// Drain any mid-turn user steering messages.
		if steered := s.drainSteerQueue(ctx, sessionID, segID, turnID, ts); steered {
			consumedUserInput = true
		}

		// Reload active segment messages.
		active, err := s.store.ListActiveSegment(ctx, sessionID)
		if err != nil {
			turnErr = err
			break
		}

		// Before-LLM request decision (HardLine / ProviderInputLimit).
		footprint := botctx.EstimateRequestFootprint(frozen.SystemPrompt, toolsSchemaText, active)
		if footprint > budget.ProviderInputLimit {
			if err := s.compactSync(ctx, sessionID, mdl, budget, frozen.SystemPrompt, toolsSchemaText, turnID); err != nil {
				slog.Warn("Foreground segment compaction failed", "error", err)
			} else {
				active, _ = s.store.ListActiveSegment(ctx, sessionID)
				s.stateMu.Lock()
				segID = s.segmentID
				s.stateMu.Unlock()
			}
		} else if footprint > budget.HardLine {
			s.startBackgroundCompaction(sessionID, mdl, budget, frozen.SystemPrompt, toolsSchemaText, turnID)
		}

		// Build fantasy.Prompt from frozen system prompt + active segment messages.
		promptMsgs := buildFantasyPrompt(frozen.SystemPrompt, active)

		s.stateMu.Lock()
		provSessID := s.providerSessionID
		s.lastModelReqAt = time.Now()
		s.stateMu.Unlock()

		headers := map[string]string{
			"x-session-id": provSessID,
		}
		if mdl.SessionAffinityHeader != "" {
			headers[mdl.SessionAffinityHeader] = provSessID
		}

		var maxOutPtr *int64
		if maxOut > 0 {
			v := int64(maxOut)
			maxOutPtr = &v
		}

		resp, genErr := generateViaStream(ctx, mdl.Model, fantasy.Call{
			Prompt:          promptMsgs,
			Tools:           fantasyTools,
			MaxOutputTokens: maxOutPtr,
			Headers:         headers,
		})
		if genErr != nil {
			if ctx.Err() != nil {
				turnErr = ctx.Err()
				break
			}
			// Classify failure for resend / zero-LLM emergency rebuild.
			statusCode := extractProviderStatusCode(genErr)
			cls := botctx.ClassifyTurnFailure(genErr, statusCode)
			if cls.AllowResend && resendsUsed == 0 {
				resendsUsed++
				step--
				continue
			}
			if cls.Recoverable && rebuildsUsed == 0 && s.canEmergencyRebuildSegment(ctx, segID) {
				rebuildsUsed++
				if rbErr := s.performEmergencyRebuild(ctx, sessionID, turnID, cls, active, budget, frozen.SystemPrompt, toolsSchemaText); rbErr == nil {
					s.stateMu.Lock()
					segID = s.segmentID
					s.stateMu.Unlock()
					// Refresh frozen prefix after emergency segment rebuild.
					frozen = s.prefixes.Apply(botctx.FrozenPrefixInput{
						SessionID:          sessionID,
						Now:                time.Now(),
						CacheTTL:           cacheTTL,
						LastModelRequestAt: time.Now(),
						ModelKey:           mdl.ModelCfg.Provider + "/" + mdl.ModelCfg.Model,
						SystemPrompt:       liveSystemPrompt,
						Tools:              liveTools,
						MemoryUnreadable:   memUnreadable,
					})
					step--
					continue
				}
			}
			turnErr = genErr
			break
		}

		// Persist assistant step message.
		stepNow := time.Now().UnixMilli()
		var assistantParts []store.MessagePart
		if reasoning := strings.TrimSpace(resp.Content.ReasoningText()); reasoning != "" {
			assistantParts = append(assistantParts, store.MessagePart{Type: "thinking", Text: reasoning})
		}
		if txt := strings.TrimSpace(resp.Content.Text()); txt != "" {
			assistantParts = append(assistantParts, store.MessagePart{Type: "text", Text: txt})
		}
		toolCalls := resp.Content.ToolCalls()
		for _, tc := range toolCalls {
			assistantParts = append(assistantParts, store.MessagePart{
				Type:       "tool_call",
				ToolCallID: tc.ToolCallID,
				ToolName:   tc.ToolName,
				ToolInput:  tc.Input,
			})
		}

		prevBubbleCount := len(ts.deliveredBubbles)

		// Execute tool calls if any.
		var toolResultParts []store.MessagePart
		for _, tc := range toolCalls {
			var toolResp fantasy.ToolResponse
			t, ok := toolsByName[tc.ToolName]
			if !ok {
				toolResp = fantasy.NewTextErrorResponse(fmt.Sprintf("tool %q is not available in coordinator mode; delegate execution via assignment_create", tc.ToolName))
			} else {
				var execErr error
				toolResp, execErr = t.Run(ctx, fantasy.ToolCall{
					ID:    tc.ToolCallID,
					Name:  tc.ToolName,
					Input: tc.Input,
				})
				if execErr != nil {
					toolResp = fantasy.NewTextErrorResponse(execErr.Error())
				}
			}
			toolResultParts = append(toolResultParts, store.MessagePart{
				Type:       "tool_result",
				ToolCallID: tc.ToolCallID,
				ToolName:   tc.ToolName,
				ToolOutput: toolResp.Content,
				IsError:    toolResp.IsError,
			})
		}

		// Record visible text ONLY from send_to_user deliveries (Bunny's replyChannel invariant).
		var newlyDelivered string
		if len(ts.deliveredBubbles) > prevBubbleCount {
			newlyDelivered = strings.Join(ts.deliveredBubbles[prevBubbleCount:], "\n\n")
		}

		assistantMsg := store.Message{
			ID:          "msg-ast-" + uuid.NewString()[:8],
			SessionID:   sessionID,
			SegmentID:   segID,
			TurnID:      turnID,
			Active:      true,
			Role:        store.RoleAssistant,
			Display:     newlyDelivered != "",
			Parts:       assistantParts,
			VisibleText: newlyDelivered,
			CreatedAtMs: stepNow,
			UpdatedAtMs: stepNow,
		}
		if _, err := s.store.AppendMessage(ctx, assistantMsg); err != nil {
			turnErr = err
			break
		}

		if len(toolResultParts) > 0 {
			toolMsg := store.Message{
				ID:          "msg-tool-" + uuid.NewString()[:8],
				SessionID:   sessionID,
				SegmentID:   segID,
				TurnID:      turnID,
				Active:      true,
				Role:        store.RoleTool,
				Display:     false,
				Parts:       toolResultParts,
				CreatedAtMs: stepNow + 1,
				UpdatedAtMs: stepNow + 1,
			}
			if _, err := s.store.AppendMessage(ctx, toolMsg); err != nil {
				turnErr = err
				break
			}
		}

		// Publish live step trace (thinking + tool calls + tool results) for UI clients.
		if len(assistantParts) > 0 || len(toolResultParts) > 0 {
			traceParts := make([]store.MessagePart, 0, len(assistantParts)+len(toolResultParts))
			for _, p := range assistantParts {
				if p.Type == "thinking" || p.Type == "tool_call" {
					traceParts = append(traceParts, p)
				}
			}
			traceParts = append(traceParts, toolResultParts...)
			if len(traceParts) > 0 {
				s.publishEvent(Event{
					Type:        EventStepUpdate,
					SessionID:   sessionID,
					TurnID:      turnID,
					MessageID:   assistantMsg.ID,
					TimestampMs: stepNow,
					Parts:       traceParts,
				})
			}
		}

		// Check immediate termination from `end_turn: true`.
		if observer.TurnTerminated() {
			break
		}

		// If model emitted no tool calls: check concluded-without-delivery guard before ending.
		if len(toolCalls) == 0 {
			if observer.NeedsDeliveryFollowUp() {
				followMsg := store.Message{
					ID:          "msg-follow-" + uuid.NewString()[:8],
					SessionID:   sessionID,
					SegmentID:   segID,
					TurnID:      turnID,
					Active:      true,
					Role:        store.RoleCustom,
					CustomType:  store.CustomTypeSegmentNote,
					Display:     false,
					Parts:       []store.MessagePart{{Type: "text", Text: ReviewConcludedWithoutDeliveryFollowUp}},
					CreatedAtMs: time.Now().UnixMilli(),
					UpdatedAtMs: time.Now().UnixMilli(),
				}
				_, _ = s.store.AppendMessage(ctx, followMsg)
				continue
			}
			break
		}

		// Inject one-time round budget steering reminder if threshold reached.
		if rem := observer.SteeringReminder(); rem != "" {
			remMsg := store.Message{
				ID:          "msg-rem-" + uuid.NewString()[:8],
				SessionID:   sessionID,
				SegmentID:   segID,
				TurnID:      turnID,
				Active:      true,
				Role:        store.RoleCustom,
				CustomType:  store.CustomTypeSegmentNote,
				Display:     false,
				Parts:       []store.MessagePart{{Type: "text", Text: rem}},
				CreatedAtMs: time.Now().UnixMilli(),
				UpdatedAtMs: time.Now().UnixMilli(),
			}
			_, _ = s.store.AppendMessage(ctx, remMsg)
		}
	}

	// 7. Post-turn bookkeeping, silent-turn evaluation, and background compaction trigger.
	finishMs := time.Now().UnixMilli()
	s.stateMu.Lock()
	s.lastTurnAtMs = finishMs
	s.stateMu.Unlock()
	_ = s.store.SetSetting(ctx, "last_turn_at_ms", finishMs)

	if turnErr != nil {
		s.emitTurnFailure(sessionID, turnID, wakeStrs, turnErr)
		return turnErr
	}

	// Clear segment emergency rebuild flag once a turn succeeds cleanly.
	_ = s.store.DeleteSetting(ctx, "emergency_rebuilt_segment")

	silent := botctx.IsSilenceableOnly(turn.reasons) && !consumedUserInput && observer.DeliveredCount() == 0
	s.publishEvent(Event{
		Type:        EventTurnFinish,
		SessionID:   sessionID,
		TurnID:      turnID,
		TimestampMs: finishMs,
		WakeReasons: wakeStrs,
		Silent:      silent,
		Status:      "completed",
	})

	// Measure post-turn footprint; kick off asynchronous background compaction if > SoftLine S
	// or tool-result watermark exceeded.
	if active, err := s.store.ListActiveSegment(ctx, sessionID); err == nil {
		footprint := botctx.EstimateRequestFootprint(frozen.SystemPrompt, toolsSchemaText, active)
		if footprint > budget.SoftLine || botctx.ExceedsToolResultWatermark(active, budget.SoftLine) {
			s.startBackgroundCompaction(sessionID, mdl, budget, frozen.SystemPrompt, toolsSchemaText, "")
		}
	}

	return nil
}

func (s *Service) drainSteerQueue(ctx context.Context, sessionID, segID, turnID string, ts *turnToolState) bool {
	s.stateMu.Lock()
	if len(s.steerQueue) == 0 {
		s.stateMu.Unlock()
		return false
	}
	steered := s.steerQueue
	s.steerQueue = nil
	s.stateMu.Unlock()

	active, _ := s.store.ListActiveSegment(ctx, sessionID)
	frontIDs := make(map[string]struct{}, len(active))
	for _, m := range active {
		frontIDs[m.ID] = struct{}{}
	}

	for _, st := range steered {
		now := time.Now().UnixMilli()
		msgID := "msg-" + uuid.NewString()[:8]
		ts.askedMessageIDs[msgID] = struct{}{}
		ts.currentUserWords = st.prompt

		// Inject hidden `<wake reasons="user" />`.
		_, _ = s.store.AppendMessage(ctx, store.Message{
			ID:          "msg-wake-" + uuid.NewString()[:8],
			SessionID:   sessionID,
			SegmentID:   segID,
			TurnID:      turnID,
			Active:      true,
			Role:        store.RoleCustom,
			CustomType:  store.CustomTypeWakeReasons,
			Display:     false,
			Parts:       []store.MessagePart{{Type: "text", Text: botctx.RenderWakeLine([]botctx.WakeReason{botctx.WakeUser})}},
			CreatedAtMs: now,
			UpdatedAtMs: now,
		})

		// Inject hidden `<bot-recall>` precheck pointers for steered message.
		pre := botctx.PrecheckConversation(ctx, s.store, botctx.PrecheckInput{
			SessionID:              sessionID,
			UserText:               st.prompt,
			FrontContextMessageIDs: frontIDs,
			CurrentMessageIDs:      []string{msgID},
		})
		if len(pre.Pointers) > 0 {
			recallBlock := "<bot-recall>\n" + botctx.RenderPrecheckPointers(pre.Pointers) + "\n</bot-recall>"
			_, _ = s.store.AppendMessage(ctx, store.Message{
				ID:          "msg-recall-" + uuid.NewString()[:8],
				SessionID:   sessionID,
				SegmentID:   segID,
				TurnID:      turnID,
				Active:      true,
				Role:        store.RoleCustom,
				CustomType:  store.CustomTypeRecallPointers,
				Display:     false,
				Parts:       []store.MessagePart{{Type: "text", Text: recallBlock}},
				CreatedAtMs: now + 1,
				UpdatedAtMs: now + 1,
			})
		}

		_, _ = s.store.AppendMessage(ctx, store.Message{
			ID:          msgID,
			SessionID:   sessionID,
			SegmentID:   segID,
			TurnID:      turnID,
			Active:      true,
			Role:        store.RoleUser,
			UserKind:    store.UserKindTyped,
			Display:     true,
			Parts:       []store.MessagePart{{Type: "text", Text: st.prompt}},
			Attachments: st.attachments,
			VisibleText: st.prompt,
			CreatedAtMs: now + 2,
			UpdatedAtMs: now + 2,
		})
	}
	return true
}

func (s *Service) emitTurnFailure(sessionID, turnID string, wakeStrs []string, err error) {
	status := "error"
	if errors.Is(err, context.Canceled) {
		status = "cancelled"
	}
	s.publishEvent(Event{
		Type:        EventTurnFinish,
		SessionID:   sessionID,
		TurnID:      turnID,
		TimestampMs: time.Now().UnixMilli(),
		WakeReasons: wakeStrs,
		Status:      status,
		Error:       err.Error(),
	})
}

// --- Segment Compaction, Emergency Rebuild & Manual Context Reset ---

// CompactNow runs a synchronous manual segment compaction over the entire active segment.
func (s *Service) CompactNow(ctx context.Context) error {
	mdl, err := s.resolveModel(ctx)
	if err != nil {
		return err
	}
	cw := int(mdl.CatwalkCfg.ContextWindow)
	if cw <= 0 {
		cw = 200_000
	}
	maxOut := int(mdl.CatwalkCfg.DefaultMaxTokens)
	budget := botctx.ResolveSegmentContextBudget(botctx.BudgetInput{
		ContextWindow:   cw,
		MaxOutputTokens: maxOut,
	})
	return s.compactSync(ctx, s.MainSessionID(), mdl, budget, "", "", "")
}

func (s *Service) startBackgroundCompaction(
	sessionID string,
	mdl agent.Model,
	budget botctx.SegmentContextBudget,
	sysPrompt, toolsSchema, excludeTurnID string,
) {
	s.compactMu.Lock()
	if s.compactRunning || s.compactReady != nil || time.Now().Before(s.compactNextRetryAt) {
		s.compactMu.Unlock()
		return
	}
	bgCtx, cancel := context.WithTimeout(s.ctx, compactionTimeout)
	s.compactRunning = true
	s.compactCancel = cancel
	s.compactMu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		ready, err := s.computeSegmentCompaction(bgCtx, sessionID, mdl, budget, sysPrompt, toolsSchema, excludeTurnID)

		s.compactMu.Lock()
		s.compactRunning = false
		s.compactCancel = nil
		if err != nil {
			idx := min(s.compactFailures, len(backgroundRetryDelays)-1)
			s.compactFailures++
			s.compactNextRetryAt = time.Now().Add(backgroundRetryDelays[idx])
			slog.Warn("Background bot segment compaction failed", "failures", s.compactFailures, "error", err)
		} else if ready != nil {
			s.compactReady = ready
			s.compactFailures = 0
			s.compactNextRetryAt = time.Time{}
		}
		s.compactMu.Unlock()
	}()
}

func (s *Service) discardPendingCompaction() {
	s.compactMu.Lock()
	cancel := s.compactCancel
	s.compactReady = nil
	s.compactFailures = 0
	s.compactNextRetryAt = time.Time{}
	s.compactMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Service) commitReadyCompactionAtTurnStart(
	ctx context.Context,
	sessionID string,
	mdl agent.Model,
	contextWindow, maxOut int,
	pendingInput string,
) {
	s.compactMu.Lock()
	ready := s.compactReady
	s.compactReady = nil
	s.compactMu.Unlock()
	if ready == nil {
		return
	}

	s.stateMu.Lock()
	curSegID := s.segmentID
	s.stateMu.Unlock()
	if ready.segmentID != curSegID {
		return
	}
	active, err := s.store.ListActiveSegment(ctx, sessionID)
	if err != nil || len(active) < ready.coveredCount {
		return
	}
	if botctx.SegmentPrefixDigest(active[:ready.coveredCount]) != ready.prefixDigest {
		return
	}

	budget := botctx.ResolveSegmentContextBudget(botctx.BudgetInput{
		ContextWindow:   contextWindow,
		MaxOutputTokens: maxOut,
	})
	_ = s.commitCompaction(ctx, sessionID, ready, active, budget, "", "", "", pendingInput)
}

func (s *Service) compactSync(
	ctx context.Context,
	sessionID string,
	mdl agent.Model,
	budget botctx.SegmentContextBudget,
	sysPrompt, toolsSchema, runningTurnID string,
) error {
	s.discardPendingCompaction()
	cCtx, cancel := context.WithTimeout(ctx, foregroundWaitTimeout)
	defer cancel()

	ready, err := s.computeSegmentCompaction(cCtx, sessionID, mdl, budget, sysPrompt, toolsSchema, runningTurnID)
	if err != nil {
		return err
	}
	if ready == nil {
		return nil
	}
	active, err := s.store.ListActiveSegment(ctx, sessionID)
	if err != nil {
		return err
	}
	return s.commitCompaction(ctx, sessionID, ready, active, budget, sysPrompt, toolsSchema, runningTurnID, "")
}

func (s *Service) computeSegmentCompaction(
	ctx context.Context,
	sessionID string,
	mdl agent.Model,
	budget botctx.SegmentContextBudget,
	sysPrompt, toolsSchema, excludeTurnID string,
) (*readyCompaction, error) {
	s.stateMu.Lock()
	segID := s.segmentID
	s.stateMu.Unlock()

	active, err := s.store.ListActiveSegment(ctx, sessionID)
	if err != nil || len(active) == 0 {
		return nil, err
	}
	coveredEnd := len(active)
	if excludeTurnID != "" {
		for i := len(active) - 1; i >= 0; i-- {
			if active[i].TurnID == excludeTurnID {
				coveredEnd = i
			} else {
				break
			}
		}
	}
	if coveredEnd == 0 {
		return nil, nil
	}
	covered := active[:coveredEnd]
	prefixDigest := botctx.SegmentPrefixDigest(covered)
	tokensBefore := botctx.EstimateRequestFootprint(sysPrompt, toolsSchema, covered)

	index, assets := botctx.BuildMessageIndex(covered)
	ledgerEntries, _ := s.store.ListWorkingStateEntries(ctx)
	var activeLedger, writtenNotInHeader []store.WorkingStateEntry
	for _, e := range ledgerEntries {
		if e.Status != store.LedgerStatusActive {
			continue
		}
		activeLedger = append(activeLedger, e)
		if e.UpdatedBy == store.LedgerActorCompactor && e.HandoffAtMs == 0 {
			writtenNotInHeader = append(writtenNotInHeader, e)
		}
	}
	spaces, _ := s.store.ListSpaces(ctx)
	validSpaces := make(map[string]bool, len(spaces))
	for _, sp := range spaces {
		validSpaces[sp.ID] = true
	}

	controlText := botctx.BuildSegmentControlText(botctx.SegmentControlInput{
		Index:              index,
		ActiveLedger:       activeLedger,
		WrittenNotInHeader: writtenNotInHeader,
		Assets:             assets,
		Spaces:             spaces,
		SummaryBudgetToks:  budget.Shares.Summary,
	})

	// Build isolated transcript + control message.
	promptMsgs := buildFantasyPrompt(botctx.SegmentProtocol, covered)
	promptMsgs = append(promptMsgs, fantasy.NewUserMessage(controlText))

	maxToks := int64(min(8_192, max(2_048, budget.Shares.Summary*2)))
	resp, err := generateViaStream(ctx, mdl.Model, fantasy.Call{
		Prompt:          promptMsgs,
		MaxOutputTokens: &maxToks,
	})
	if err != nil {
		return nil, err
	}
	if len(resp.Content.ToolCalls()) > 0 {
		return nil, errors.New("compaction model attempted a tool call")
	}
	rawText := strings.TrimSpace(resp.Content.Text())
	if rawText == "" {
		return nil, errors.New("compaction model returned empty response")
	}

	parsed, err := botctx.ParseSegmentCheckpoint(rawText)
	if err != nil {
		return nil, err
	}
	resolved := botctx.ResolveSummaryReferences(parsed, index)
	nowMs := time.Now().UnixMilli()
	refs := botctx.ResolveCheckpointReferences(sessionID, resolved, index, assets, validSpaces, nowMs)

	return &readyCompaction{
		segmentID:    segID,
		coveredCount: coveredEnd,
		prefixDigest: prefixDigest,
		parsed:       resolved,
		refs:         refs,
		covered:      covered,
		tokensBefore: tokensBefore,
		createdAtMs:  nowMs,
	}, nil
}

func (s *Service) commitCompaction(
	ctx context.Context,
	sessionID string,
	ready *readyCompaction,
	active []store.Message,
	budget botctx.SegmentContextBudget,
	sysPrompt, toolsSchema, runningTurnID, pendingInput string,
) error {
	nowMs := time.Now().UnixMilli()

	// Durable commit order (Bunny spec):
	// 1. Apply <ledger_delta> to Working-State Ledger in one SQLite transaction FIRST.
	if _, err := s.store.ApplyCompactorDelta(ctx, ready.refs.LedgerOps); err != nil {
		return fmt.Errorf("failed to apply compactor ledger delta: %w", err)
	}

	// 2. Re-render handoff header with the updated ledger, task snapshot, and space highlights.
	material := s.gatherHandoffMaterial(ctx, budget.Shares, nowMs)
	header := botctx.RenderHandoffHeader(botctx.HandoffRenderInput{
		Sections: ready.parsed.Sections,
		Material: material,
		Shares:   budget.Shares,
	})

	// 3. Plan retention over covered records.
	mediaDesc, _ := s.store.ListMediaDescriptions(ctx, sessionID)
	for _, m := range ready.refs.Media {
		mediaDesc[m.AssetID] = m.Description
	}
	tasks, _ := s.store.ListTasks(ctx, "")
	conclusions := make(map[string]string, len(tasks))
	for _, t := range tasks {
		if t.Conclusion != "" {
			conclusions[t.SessionID] = t.Conclusion
		}
	}
	retention := botctx.PlanRetention(botctx.RetentionInput{
		Records:           ready.covered,
		RecentTurnsTokens: budget.Shares.RecentTurns,
		UserWordsTokens:   budget.Shares.UserWords,
		MediaDescriptions: mediaDesc,
		TaskConclusions:   conclusions,
		DropThinking:      true,
		TimestampMs:       nowMs,
	})

	replacements := botctx.BuildSegmentReplacements(
		header.Summary, ready.covered, retention, active, ready.coveredCount, runningTurnID, nowMs,
	)

	// Measure rebuilt size.
	var rebuiltMsgs []store.Message
	for _, r := range replacements {
		if r.SourceID != "" {
			if m, err := s.store.GetMessage(ctx, sessionID, r.SourceID); err == nil && m != nil {
				rebuiltMsgs = append(rebuiltMsgs, *m)
			}
		} else {
			rebuiltMsgs = append(rebuiltMsgs, r.Message)
		}
	}
	afterTokens := botctx.EstimateRequestFootprint(sysPrompt, toolsSchema, rebuiltMsgs)
	currentTokens := botctx.EstimateRequestFootprint(sysPrompt, toolsSchema, active)
	if runningTurnID == "" && pendingInput != "" {
		if afterTokens+botctx.EstimateTokens(pendingInput) > budget.HardLine {
			return errors.New("compaction result plus pending input exceeds hard line")
		}
		if verdict := botctx.CheckSegmentSize(afterTokens, currentTokens, budget.SoftLine); verdict != botctx.SizeFits {
			return fmt.Errorf("compaction rejected by size check: %s", verdict)
		}
	}

	// 4. Atomically replace active segment records (preserving old records forever in DB).
	newSegID := "seg_" + uuid.NewString()[:8]
	if err := s.store.ReplaceActiveSegment(ctx, sessionID, newSegID, replacements); err != nil {
		return err
	}

	// 5. Mark shown ledger entries in handoff, save media descriptions, clear baseline, refresh prefix.
	_ = s.store.MarkWorkingStateInHandoff(ctx, header.LedgerShownIDs, nowMs)
	_ = s.store.SaveMediaDescriptions(ctx, ready.refs.Media)
	_ = s.store.ClearBaseline(ctx, sessionID)

	prefixLen := 1 + len(retention.Items)
	s.stateMu.Lock()
	s.segmentID = newSegID
	s.segmentStartedAtMs = nowMs
	s.segmentPrefixLen = prefixLen
	s.stateMu.Unlock()
	_ = s.store.SetSetting(ctx, "segment_id", newSegID)
	_ = s.store.SetSetting(ctx, "segment_started_at_ms", nowMs)
	_ = s.store.SetSetting(ctx, "segment_prefix_len", prefixLen)
	s.prefixes.SegmentRebuilt(sessionID)

	s.publishEvent(Event{
		Type:         EventCompaction,
		SessionID:    sessionID,
		SegmentID:    newSegID,
		TokensBefore: ready.tokensBefore,
		TokensAfter:  afterTokens,
		TimestampMs:  nowMs,
	})
	return nil
}

func (s *Service) canEmergencyRebuildSegment(ctx context.Context, segID string) bool {
	var rebuiltSeg string
	ok, _ := s.store.GetSetting(ctx, "emergency_rebuilt_segment", &rebuiltSeg)
	return !ok || rebuiltSeg != segID
}

func (s *Service) performEmergencyRebuild(
	ctx context.Context,
	sessionID, turnID string,
	cls botctx.FailureClassification,
	active []store.Message,
	budget botctx.SegmentContextBudget,
	sysPrompt, toolsSchema string,
) error {
	s.discardPendingCompaction()
	nowMs := time.Now().UnixMilli()
	material := s.gatherHandoffMaterial(ctx, budget.Shares, nowMs)
	mediaDesc, _ := s.store.ListMediaDescriptions(ctx, sessionID)
	tasks, _ := s.store.ListTasks(ctx, "")
	conclusions := make(map[string]string, len(tasks))
	for _, t := range tasks {
		if t.Conclusion != "" {
			conclusions[t.SessionID] = t.Conclusion
		}
	}

	out, err := botctx.BuildEmergencyRebuild(botctx.EmergencyRebuildInput{
		SessionID:         sessionID,
		TurnID:            turnID,
		Classification:    cls,
		ActiveRecords:     active,
		Material:          material,
		Budget:            budget,
		SystemPrompt:      sysPrompt,
		ToolsSchemaText:   toolsSchema,
		MediaDescriptions: mediaDesc,
		TaskConclusions:   conclusions,
		EmergencyDir:      filepath.Join(s.opts.HomeDir, "emergency"),
		NowMs:             nowMs,
	})
	if err != nil {
		return err
	}

	newSegID := "seg_" + uuid.NewString()[:8]
	newProvSess := uuid.NewString()
	if err := s.store.ReplaceActiveSegment(ctx, sessionID, newSegID, out.Replacements); err != nil {
		return err
	}
	_ = s.store.MarkWorkingStateInHandoff(ctx, out.LedgerShown, nowMs)
	_ = s.store.ClearBaseline(ctx, sessionID)
	_ = s.store.SetSetting(ctx, "emergency_rebuilt_segment", newSegID)
	_ = s.store.SetSetting(ctx, "segment_id", newSegID)
	_ = s.store.SetSetting(ctx, "segment_started_at_ms", nowMs)
	_ = s.store.SetSetting(ctx, "provider_session_id", newProvSess)

	s.stateMu.Lock()
	s.segmentID = newSegID
	s.segmentStartedAtMs = nowMs
	s.providerSessionID = newProvSess
	s.stateMu.Unlock()
	s.prefixes.SegmentRebuilt(sessionID)

	s.publishEvent(Event{
		Type:        EventEmergencyRebuild,
		SessionID:   sessionID,
		TurnID:      turnID,
		SegmentID:   newSegID,
		TokensAfter: out.AfterTokens,
		Level:       string(cls.Level),
		Detail:      cls.Category,
		TimestampMs: nowMs,
	})
	return nil
}

// ResetContext performs Bunny's zero-LLM manual context reset (`/new-bot`):
// builds a fresh `<bot-handoff>` header with `## 重置说明` listing unreplied user
// messages, deactivates old segment records (preserving them forever in DB for
// conversation_search/conversation_read), rotates providerSessionId, discards
// pending compactions, clears delivery baseline, and refreshes frozen prefixes.
func (s *Service) ResetContext(ctx context.Context) (string, error) {
	s.CancelTurn()
	s.discardPendingCompaction()

	sessionID := s.MainSessionID()
	nowMs := time.Now().UnixMilli()
	active, err := s.store.ListActiveSegment(ctx, sessionID)
	if err != nil {
		return "", err
	}

	budget := botctx.ResolveSegmentContextBudget(botctx.BudgetInput{ContextWindow: 200_000})
	material := s.gatherHandoffMaterial(ctx, budget.Shares, nowMs)
	hdr := botctx.BuildManualResetHeader(active, material, budget.Shares, nowMs)

	newSegID := "seg_" + uuid.NewString()[:8]
	newProvSess := uuid.NewString()
	headerMsg := store.Message{
		ID:          "msg-handoff-" + uuid.NewString()[:8],
		Active:      true,
		Role:        store.RoleCompactionSummary,
		Display:     false,
		Parts:       []store.MessagePart{{Type: "text", Text: hdr.Summary}},
		CreatedAtMs: nowMs,
		UpdatedAtMs: nowMs,
	}
	if err := s.store.ReplaceActiveSegment(ctx, sessionID, newSegID, []store.SegmentReplacement{{Message: headerMsg}}); err != nil {
		return "", err
	}
	_ = s.store.MarkWorkingStateInHandoff(ctx, hdr.LedgerShownIDs, nowMs)
	_ = s.store.ClearBaseline(ctx, sessionID)
	_ = s.store.DeleteSetting(ctx, "emergency_rebuilt_segment")
	_ = s.store.SetSetting(ctx, "segment_id", newSegID)
	_ = s.store.SetSetting(ctx, "segment_started_at_ms", nowMs)
	_ = s.store.SetSetting(ctx, "segment_prefix_len", 1)
	_ = s.store.SetSetting(ctx, "provider_session_id", newProvSess)

	s.stateMu.Lock()
	s.segmentID = newSegID
	s.segmentStartedAtMs = nowMs
	s.segmentPrefixLen = 1
	s.providerSessionID = newProvSess
	s.stateMu.Unlock()
	s.prefixes.SegmentRebuilt(sessionID)

	s.publishEvent(Event{
		Type:        EventContextReset,
		SessionID:   sessionID,
		SegmentID:   newSegID,
		TimestampMs: nowMs,
	})
	return newSegID, nil
}

// Initialize backs up current state and starts a brand-new Bot main conversation
// (mirroring BunnyService.initialize).
func (s *Service) Initialize(ctx context.Context) (*BackupManifest, string, error) {
	s.CancelTurn()
	s.discardPendingCompaction()

	oldSessionID := s.MainSessionID()
	manifest, err := CreateBackup(ctx, s.store, s.opts.HomeDir, oldSessionID, "initialize")
	if err != nil {
		return nil, "", err
	}

	_ = s.store.ClearSchedules(ctx)
	_ = s.store.ClearWorkingState(ctx)
	_ = s.store.ClearBaseline(ctx, "")
	_ = s.store.DeleteSetting(ctx, "emergency_rebuilt_segment")

	nowMs := time.Now().UnixMilli()
	newMainID := "bot_main_" + uuid.NewString()[:8]
	newSegID := "seg_" + uuid.NewString()[:8]
	newProvSess := uuid.NewString()

	_ = s.store.SetSetting(ctx, "main_session_id", newMainID)
	_ = s.store.SetSetting(ctx, "initialized_at_ms", nowMs)
	_ = s.store.SetSetting(ctx, "segment_id", newSegID)
	_ = s.store.SetSetting(ctx, "segment_started_at_ms", nowMs)
	_ = s.store.SetSetting(ctx, "segment_prefix_len", 0)
	_ = s.store.SetSetting(ctx, "provider_session_id", newProvSess)

	s.prefixes.Forget(oldSessionID)
	s.stateMu.Lock()
	s.mainSessionID = newMainID
	s.segmentID = newSegID
	s.segmentStartedAtMs = nowMs
	s.lastTurnAtMs = 0
	s.segmentPrefixLen = 0
	s.providerSessionID = newProvSess
	s.stateMu.Unlock()

	return manifest, newMainID, nil
}

// Status returns a live StatusSnapshot of the Bot Coordinator and context layers.
func (s *Service) Status(ctx context.Context) StatusSnapshot {
	s.stateMu.Lock()
	sid := s.mainSessionID
	segID := s.segmentID
	segStart := s.segmentStartedAtMs
	lastTurn := s.lastTurnAtMs
	busy := s.busy
	prefixLen := s.segmentPrefixLen
	s.stateMu.Unlock()

	active, _ := s.store.ListActiveSegment(ctx, sid)
	spaces, _ := s.store.ListSpaces(ctx)
	tasks, _ := s.store.ListTasks(ctx, "")
	ledger, _ := s.store.ListWorkingStateEntries(ctx)
	unreadInbox, _ := s.store.CountUnreadInbox(ctx)

	openTasks := 0
	for _, t := range tasks {
		if t.Status.IsOpen() {
			openTasks++
		}
	}
	activeLedger := 0
	for _, e := range ledger {
		if e.Status == store.LedgerStatusActive {
			activeLedger++
		}
	}

	cw := 200_000
	maxOut := 0
	if mdl, err := s.resolveModel(ctx); err == nil && mdl.CatwalkCfg.ContextWindow > 0 {
		cw = int(mdl.CatwalkCfg.ContextWindow)
		maxOut = int(mdl.CatwalkCfg.DefaultMaxTokens)
	}
	memBlock, _ := s.memory.RenderPromptBlock()
	sysNoMem := RenderCoordinatorSystemPrompt(PromptOptions{
		HelperAgents: s.opts.HelperAgents,
		Memory:       s.opts.MemoryEnabled,
		VerdictGate:  s.opts.VerdictGate,
		HomeDir:      s.opts.HomeDir,
	})
	budget := botctx.ResolveSegmentContextBudget(botctx.BudgetInput{
		ContextWindow:   cw,
		MaxOutputTokens: maxOut,
		SystemTokens:    botctx.EstimateTokens(sysNoMem),
		MemoryTokens:    botctx.EstimateTokens(memBlock),
		HasMemoryTokens: true,
	})
	layers := botctx.SplitTurnStateLayers(sysNoMem, memBlock, active, prefixLen)

	return StatusSnapshot{
		BotName:            s.BotIdentity(),
		MainSessionID:      sid,
		SegmentID:          segID,
		SegmentStartedAtMs: segStart,
		LastTurnAtMs:       lastTurn,
		Busy:               busy,
		ActiveMessages:     len(active),
		EstimatedTokens:    layers.SystemPromptTokens + layers.MemoryBlockTokens + layers.HandoffHeaderTokens + layers.RetainedPrefixTokens + layers.ActiveSegmentTokens,
		Budget:             budget,
		Layers:             layers,
		SpacesCount:        len(spaces),
		OpenTasksCount:     openTasks,
		ActiveLedgerCount:  activeLedger,
		UnreadInboxCount:   unreadInbox,
		MemoryEnabled:      s.opts.MemoryEnabled,
		HelperAgents:       s.opts.HelperAgents,
		VerdictGate:        s.opts.VerdictGate,
		ReviewChecks:       s.opts.ReviewChecks,
	}
}

func (s *Service) gatherHandoffMaterial(ctx context.Context, shares botctx.SegmentRebuildShares, nowMs int64) botctx.HandoffMaterial {
	unread := make(map[string]bool)

	var ledgerSec botctx.WorkingStateHeaderSection
	entries, err := s.store.ListWorkingStateEntries(ctx)
	if err != nil {
		unread["ledger"] = true
	} else {
		ledgerSec = botctx.RenderWorkingStateHeader(entries, nowMs, shares.Ledger)
	}

	tasks, tasksErr := s.store.ListTasks(ctx, "")
	spaces, spacesErr := s.store.ListSpaces(ctx)
	var statusLines []string
	if tasksErr != nil {
		unread["status"] = true
	} else {
		statusLines = botctx.RenderTaskSnapshot(tasks, spaces)
	}

	var highlights []botctx.SpaceHighlightView
	if spacesErr != nil {
		unread["spaces"] = true
	} else {
		highlights, _ = s.spaces.Highlights(ctx, tasks)
	}

	s.stateMu.Lock()
	lastTurn := s.lastTurnAtMs
	s.stateMu.Unlock()

	return botctx.HandoffMaterial{
		LedgerSection:      ledgerSec,
		StatusLines:        statusLines,
		StatusCutoffAtMs:   nowMs,
		Spaces:             highlights,
		SegmentStartedAtMs: nowMs,
		LastTurnAtMs:       lastTurn,
		Unread:             unread,
	}
}

func (s *Service) resolveModel(ctx context.Context) (agent.Model, error) {
	if s.opts.ModelProvider != nil {
		return s.opts.ModelProvider(ctx)
	}
	if s.backend == nil {
		return agent.Model{}, errors.New("no backend or model provider configured")
	}
	s.wsMu.Lock()
	wsID := s.homeWSID
	s.wsMu.Unlock()

	if wsID == "" {
		homeDir := filepath.Join(s.opts.HomeDir, "home")
		_ = os.MkdirAll(homeDir, 0o700)
		ws, _, err := s.backend.CreateWorkspace(proto.Workspace{
			Path:     homeDir,
			ClientID: s.homeClient,
		})
		if err != nil {
			return agent.Model{}, fmt.Errorf("failed to open bot home workspace: %w", err)
		}
		if err := s.backend.InitAgent(ctx, ws.ID, false); err != nil {
			return agent.Model{}, fmt.Errorf("failed to init bot home agent: %w", err)
		}
		s.wsMu.Lock()
		s.homeWSID = ws.ID
		wsID = ws.ID
		s.wsMu.Unlock()
	}

	ws, err := s.backend.GetWorkspace(wsID)
	if err != nil {
		return agent.Model{}, err
	}
	if ws.AgentCoordinator == nil {
		if err := s.backend.InitAgent(ctx, wsID, false); err != nil {
			return agent.Model{}, err
		}
	}
	return ws.AgentCoordinator.Model(), nil
}

func (s *Service) runReadOnlyHelper(ctx context.Context, role, prompt string) (string, error) {
	mdl, err := s.resolveModel(ctx)
	if err != nil {
		return "", err
	}
	sys := "You are a concise read-only " + role + " helper sub-agent for Bot Coordinator. Answer strictly with evidence and clear judgments."
	maxToks := int64(2_048)
	resp, err := generateViaStream(ctx, mdl.Model, fantasy.Call{
		Prompt: fantasy.Prompt{
			fantasy.NewSystemMessage(sys),
			fantasy.NewUserMessage(prompt),
		},
		MaxOutputTokens: &maxToks,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Content.Text()), nil
}

// generateViaStream invokes model.Stream and aggregates all StreamParts into a
// standard *fantasy.Response. Using Stream instead of non-streaming Generate is
// required by Anthropic/Claude whenever max_tokens is large (avoids the
// "Streaming is required for operations that may take longer than 10 minutes" error)
// and keeps long-running coordinator steps responsive to cancellation.
func generateViaStream(ctx context.Context, model fantasy.LanguageModel, call fantasy.Call) (*fantasy.Response, error) {
	stream, err := model.Stream(ctx, call)
	if err != nil {
		return nil, err
	}

	type reasoningBuf struct {
		text strings.Builder
		meta fantasy.ProviderMetadata
	}
	type toolInputBuf struct {
		name  string
		input strings.Builder
	}

	var content fantasy.ResponseContent
	var warnings []fantasy.CallWarning
	var usage fantasy.Usage
	var finishReason fantasy.FinishReason
	var respMeta fantasy.ProviderMetadata

	activeText := make(map[string]*strings.Builder)
	var activeTextOrder []string
	activeReasoning := make(map[string]*reasoningBuf)
	var activeReasoningOrder []string
	activeTools := make(map[string]*toolInputBuf)
	var activeToolOrder []string

	mergeMeta := func(dst, src fantasy.ProviderMetadata) fantasy.ProviderMetadata {
		if len(src) == 0 {
			return dst
		}
		if dst == nil {
			dst = make(fantasy.ProviderMetadata, len(src))
		}
		for k, v := range src {
			dst[k] = v
		}
		return dst
	}

	for part := range stream {
		switch part.Type {
		case fantasy.StreamPartTypeWarnings:
			warnings = append(warnings, part.Warnings...)

		case fantasy.StreamPartTypeTextStart:
			if _, ok := activeText[part.ID]; !ok {
				activeText[part.ID] = &strings.Builder{}
				activeTextOrder = append(activeTextOrder, part.ID)
			}
			if part.Delta != "" {
				activeText[part.ID].WriteString(part.Delta)
			}

		case fantasy.StreamPartTypeTextDelta:
			b, ok := activeText[part.ID]
			if !ok {
				b = &strings.Builder{}
				activeText[part.ID] = b
				activeTextOrder = append(activeTextOrder, part.ID)
			}
			b.WriteString(part.Delta)

		case fantasy.StreamPartTypeTextEnd:
			if b, ok := activeText[part.ID]; ok {
				content = append(content, fantasy.TextContent{
					Text:             b.String(),
					ProviderMetadata: part.ProviderMetadata,
				})
				delete(activeText, part.ID)
			}

		case fantasy.StreamPartTypeReasoningStart:
			rb, ok := activeReasoning[part.ID]
			if !ok {
				rb = &reasoningBuf{}
				activeReasoning[part.ID] = rb
				activeReasoningOrder = append(activeReasoningOrder, part.ID)
			}
			if part.Delta != "" {
				rb.text.WriteString(part.Delta)
			}
			rb.meta = mergeMeta(rb.meta, part.ProviderMetadata)

		case fantasy.StreamPartTypeReasoningDelta:
			rb, ok := activeReasoning[part.ID]
			if !ok {
				rb = &reasoningBuf{}
				activeReasoning[part.ID] = rb
				activeReasoningOrder = append(activeReasoningOrder, part.ID)
			}
			rb.text.WriteString(part.Delta)
			rb.meta = mergeMeta(rb.meta, part.ProviderMetadata)

		case fantasy.StreamPartTypeReasoningEnd:
			if rb, ok := activeReasoning[part.ID]; ok {
				rb.meta = mergeMeta(rb.meta, part.ProviderMetadata)
				content = append(content, fantasy.ReasoningContent{
					Text:             rb.text.String(),
					ProviderMetadata: rb.meta,
				})
				delete(activeReasoning, part.ID)
			}

		case fantasy.StreamPartTypeToolInputStart:
			tb, ok := activeTools[part.ID]
			if !ok {
				tb = &toolInputBuf{name: part.ToolCallName}
				activeTools[part.ID] = tb
				activeToolOrder = append(activeToolOrder, part.ID)
			} else if part.ToolCallName != "" {
				tb.name = part.ToolCallName
			}

		case fantasy.StreamPartTypeToolInputDelta:
			tb, ok := activeTools[part.ID]
			if !ok {
				tb = &toolInputBuf{name: part.ToolCallName}
				activeTools[part.ID] = tb
				activeToolOrder = append(activeToolOrder, part.ID)
			}
			tb.input.WriteString(part.Delta)

		case fantasy.StreamPartTypeToolInputEnd:
			// Complete tool call arrives via StreamPartTypeToolCall; keep buffer
			// only as fallback if StreamPartTypeToolCall is never emitted.

		case fantasy.StreamPartTypeToolCall:
			input := part.ToolCallInput
			name := part.ToolCallName
			if tb, ok := activeTools[part.ID]; ok {
				if input == "" {
					input = tb.input.String()
				}
				if name == "" {
					name = tb.name
				}
				delete(activeTools, part.ID)
			}
			content = append(content, fantasy.ToolCallContent{
				ToolCallID:       part.ID,
				ToolName:         name,
				Input:            input,
				ProviderExecuted: part.ProviderExecuted,
				ProviderMetadata: part.ProviderMetadata,
			})

		case fantasy.StreamPartTypeSource:
			content = append(content, fantasy.SourceContent{
				SourceType:       part.SourceType,
				ID:               part.ID,
				URL:              part.URL,
				Title:            part.Title,
				ProviderMetadata: part.ProviderMetadata,
			})

		case fantasy.StreamPartTypeFinish:
			usage = part.Usage
			finishReason = part.FinishReason
			respMeta = mergeMeta(respMeta, part.ProviderMetadata)

		case fantasy.StreamPartTypeError:
			if part.Error != nil {
				return nil, part.Error
			}
			return nil, errors.New("stream error")
		}
	}

	// Flush any unclosed buffers if a provider omitted explicit *End frames.
	for _, id := range activeReasoningOrder {
		if rb, ok := activeReasoning[id]; ok {
			content = append(content, fantasy.ReasoningContent{
				Text:             rb.text.String(),
				ProviderMetadata: rb.meta,
			})
		}
	}
	for _, id := range activeTextOrder {
		if b, ok := activeText[id]; ok {
			content = append(content, fantasy.TextContent{Text: b.String()})
		}
	}
	for _, id := range activeToolOrder {
		if tb, ok := activeTools[id]; ok && tb.name != "" {
			content = append(content, fantasy.ToolCallContent{
				ToolCallID: id,
				ToolName:   tb.name,
				Input:      tb.input.String(),
			})
		}
	}

	if ctx.Err() != nil && len(content) == 0 {
		return nil, ctx.Err()
	}

	return &fantasy.Response{
		Content:          content,
		FinishReason:     finishReason,
		Usage:            usage,
		Warnings:         warnings,
		ProviderMetadata: respMeta,
	}, nil
}

func (s *Service) listKnownProjects(ctx context.Context) []store.ProjectEntry {
	byDir := make(map[string]store.ProjectEntry)
	if stored, err := s.store.ListProjects(ctx, 50); err == nil {
		for _, p := range stored {
			byDir[p.WorkspaceDir] = p
		}
	}
	if crushProjects, err := projects.List(); err == nil {
		for _, p := range crushProjects {
			if _, ok := byDir[p.Path]; !ok {
				byDir[p.Path] = store.ProjectEntry{
					WorkspaceDir:   p.Path,
					Name:           filepath.Base(p.Path),
					LastActiveAtMs: time.Now().UnixMilli(),
				}
			}
		}
	}
	if s.backend != nil {
		for _, ws := range s.backend.ListWorkspaces() {
			if _, ok := byDir[ws.Path]; !ok {
				byDir[ws.Path] = store.ProjectEntry{
					WorkspaceDir:   ws.Path,
					Name:           filepath.Base(ws.Path),
					LastActiveAtMs: time.Now().UnixMilli(),
				}
			}
		}
	}
	out := make([]store.ProjectEntry, 0, len(byDir))
	for _, p := range byDir {
		out = append(out, p)
	}
	return out
}

func (s *Service) startScheduleTicker() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(schedulePollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
				s.fireDueSchedules()
			}
		}
	}()
}

func (s *Service) fireDueSchedules() {
	nowMs := time.Now().UnixMilli()
	due, err := s.store.ListDueSchedules(s.ctx, nowMs)
	if err != nil || len(due) == 0 {
		return
	}
	for _, sc := range due {
		reason := botctx.WakeCron
		prefix := "[System CronTask] "
		if sc.Kind == "self_reminder" {
			reason = botctx.WakeSelfReminder
			prefix = "[Self Reminder] "
			sc.Enabled = false
			sc.NextRunAtMs = 0
		} else {
			if dur, err := time.ParseDuration(sc.Expr); err == nil && dur > 0 {
				sc.NextRunAtMs = nowMs + dur.Milliseconds()
			} else {
				sc.Enabled = false
			}
		}
		sc.LastRunAtMs = nowMs
		_, _ = s.store.UpsertSchedule(s.ctx, sc)

		s.stateMu.Lock()
		s.pendingTurns = append(s.pendingTurns, queuedTurn{
			reasons:  []botctx.WakeReason{reason},
			userKind: store.UserKindSystem,
			prompt:   prefix + sc.Prompt,
			spaceID:  sc.SpaceID,
		})
		s.stateMu.Unlock()
	}
	s.triggerDrain()
}

func (s *Service) publishEvent(ev Event) {
	switch ev.Type {
	case EventTurnFinish, EventUserBubble, EventAskUser, EventInboxUpdate:
		s.events.PublishMustDeliver(s.ctx, pubsub.CreatedEvent, ev)
	default:
		s.events.Publish(pubsub.CreatedEvent, ev)
	}
}

func buildFantasyPrompt(systemPrompt string, active []store.Message) fantasy.Prompt {
	prompt := make(fantasy.Prompt, 0, len(active)+1)
	prompt = append(prompt, fantasy.NewSystemMessage(systemPrompt))
	for _, m := range active {
		switch m.Role {
		case store.RoleCompactionSummary, store.RoleCustom, store.RoleUser:
			var parts []fantasy.MessagePart
			for _, p := range m.Parts {
				if p.Type == "text" && p.Text != "" {
					parts = append(parts, fantasy.TextPart{Text: p.Text})
				}
			}
			if len(parts) > 0 {
				prompt = append(prompt, fantasy.Message{
					Role:    fantasy.MessageRoleUser,
					Content: parts,
				})
			}
		case store.RoleAssistant:
			var parts []fantasy.MessagePart
			for _, p := range m.Parts {
				switch p.Type {
				case "thinking":
					if p.Text != "" {
						parts = append(parts, fantasy.ReasoningPart{Text: p.Text})
					}
				case "text":
					if p.Text != "" {
						parts = append(parts, fantasy.TextPart{Text: p.Text})
					}
				case "tool_call":
					parts = append(parts, fantasy.ToolCallPart{
						ToolCallID: p.ToolCallID,
						ToolName:   p.ToolName,
						Input:      p.ToolInput,
					})
				}
			}
			if len(parts) > 0 {
				prompt = append(prompt, fantasy.Message{
					Role:    fantasy.MessageRoleAssistant,
					Content: parts,
				})
			}
		case store.RoleTool:
			var parts []fantasy.MessagePart
			for _, p := range m.Parts {
				if p.Type == "tool_result" {
					var out fantasy.ToolResultOutputContent
					if p.IsError {
						out = fantasy.ToolResultOutputContentError{Error: errors.New(p.ToolOutput)}
					} else {
						out = fantasy.ToolResultOutputContentText{Text: p.ToolOutput}
					}
					parts = append(parts, fantasy.ToolResultPart{
						ToolCallID: p.ToolCallID,
						Output:     out,
					})
				}
			}
			if len(parts) > 0 {
				prompt = append(prompt, fantasy.Message{
					Role:    fantasy.MessageRoleTool,
					Content: parts,
				})
			}
		}
	}
	return prompt
}

func extractProviderStatusCode(err error) int {
	var pe *fantasy.ProviderError
	if errors.As(err, &pe) {
		return pe.StatusCode
	}
	return 0
}
