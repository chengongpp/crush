package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/crush/internal/agent/notify"
	"github.com/charmbracelet/crush/internal/backend"
	botctx "github.com/charmbracelet/crush/internal/bot/context"
	"github.com/charmbracelet/crush/internal/bot/store"
	"github.com/charmbracelet/crush/internal/proto"
	"github.com/google/uuid"
)

const (
	// DefaultMaxActiveAssignments matches Bunny's MAX_ACTIVE_ASSIGNMENTS = 20.
	DefaultMaxActiveAssignments = 20
	// TaskReportReplyExcerptChars limits the final reply excerpt included in <task-report>.
	TaskReportReplyExcerptChars = 1_200
)

// TaskReportEvent is queued for the Bot Coordinator when a delegated task finishes,
// fails, or completes a verdict review.
type TaskReportEvent struct {
	Task            store.AssignmentTask
	Status          string // "completed" | "error" | "stopped"
	Reply           string
	Error           string
	Checks          []ReviewCheckResult
	IsVerdictNotice bool
	ReviewedTaskID  string
	UserInitiated   bool
}

// CreateAssignmentInput holds parameters for `assignment_create`.
type CreateAssignmentInput struct {
	Title             string
	Content           string
	DoneWhen          []store.DoneWhenItem
	UserWords         string
	Attachments       []store.MessageAttachment
	Project           string // absolute workspace dir (optional; defaults to bot home)
	SpaceID           string
	Worktree          bool
	TakesOver         string // existing task session ID to take over
	ReviewOfSessionID string // set when verdictGate is enabled
}

// AssignmentManager orchestrates delegated tasks on Crush's `backend.Backend`,
// enforcing concurrency limits (20), FIFO queueing, worktree isolation, execution
// reminders, deliverable parsing, verdict gating, and batched report delivery.
type AssignmentManager struct {
	mu                 sync.Mutex
	backend            *backend.Backend
	store              *store.Store
	spaces             *SpaceService
	homeDir            string
	botClientID        string
	maxActive          int
	verdictGate        bool
	reviewChecks       bool
	onReport           func(TaskReportEvent)
	onTaskUpdate       func(store.AssignmentTask)
	watchingWorkspaces map[string]context.CancelFunc
	pendingRunIDs      map[string]string // taskSessionID -> active runID
}

// NewAssignmentManager constructs an AssignmentManager connected to Crush's backend.
func NewAssignmentManager(
	b *backend.Backend,
	st *store.Store,
	spaces *SpaceService,
	homeDir string,
	maxActive int,
	verdictGate, reviewChecks bool,
	onReport func(TaskReportEvent),
	onTaskUpdate func(store.AssignmentTask),
) *AssignmentManager {
	if maxActive <= 0 {
		maxActive = DefaultMaxActiveAssignments
	}
	return &AssignmentManager{
		backend:            b,
		store:              st,
		spaces:             spaces,
		homeDir:            homeDir,
		botClientID:        uuid.NewString(),
		maxActive:          maxActive,
		verdictGate:        verdictGate,
		reviewChecks:       reviewChecks,
		onReport:           onReport,
		onTaskUpdate:       onTaskUpdate,
		watchingWorkspaces: make(map[string]context.CancelFunc),
		pendingRunIDs:      make(map[string]string),
	}
}

// Close stops all workspace completion watchers.
func (m *AssignmentManager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, cancel := range m.watchingWorkspaces {
		cancel()
		delete(m.watchingWorkspaces, id)
	}
}

// Recover scans tasks left running on startup (marking interrupted rounds as failed
// so the coordinator can decide next steps) and starts any queued FIFO tasks if slots exist.
func (m *AssignmentManager) Recover(ctx context.Context) error {
	tasks, err := m.store.ListTasks(ctx, "")
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if t.Status == store.TaskStatusRunning {
			t.Status = store.TaskStatusError
			t.LastError = "ROUND_INTERRUPTED_BY_RESTART: server restarted while task was running"
			updated, err := m.store.UpsertTask(ctx, t)
			if err == nil && m.onTaskUpdate != nil {
				m.onTaskUpdate(updated)
			}
		}
	}
	m.drainQueue(ctx)
	return nil
}

// Create dispatches a new delegated task (or queues it FIFO when all active slots are full).
func (m *AssignmentManager) Create(ctx context.Context, assignerSessionID string, in CreateAssignmentInput) (store.AssignmentTask, error) {
	if strings.TrimSpace(in.Title) == "" {
		return store.AssignmentTask{}, errors.New("assignment title is required")
	}
	if strings.TrimSpace(in.Content) == "" {
		return store.AssignmentTask{}, errors.New("assignment content is required")
	}
	if in.ReviewOfSessionID != "" && !m.verdictGate {
		return store.AssignmentTask{}, errors.New("review_of requires verdict_gate to be enabled")
	}

	// Validate takeover target if provided.
	var takeoverTarget *store.AssignmentTask
	if in.TakesOver != "" {
		target, err := m.store.GetTask(ctx, in.TakesOver)
		if err != nil {
			return store.AssignmentTask{}, err
		}
		if target == nil {
			return store.AssignmentTask{}, fmt.Errorf("takes_over task %q not found", in.TakesOver)
		}
		if !target.Status.IsOpen() {
			return store.AssignmentTask{}, fmt.Errorf("takes_over task %q is already %s", target.SessionID, target.Status)
		}
		takeoverTarget = target
		if in.SpaceID == "" {
			in.SpaceID = target.SpaceID
		}
	}

	// Validate review_of target if provided.
	var reviewedTarget *store.AssignmentTask
	if in.ReviewOfSessionID != "" {
		target, err := m.store.GetTask(ctx, in.ReviewOfSessionID)
		if err != nil {
			return store.AssignmentTask{}, err
		}
		if target == nil {
			return store.AssignmentTask{}, fmt.Errorf("review_of task %q not found", in.ReviewOfSessionID)
		}
		reviewedTarget = target
		if in.SpaceID == "" {
			in.SpaceID = target.SpaceID
		}
	}

	// Resolve execution directory (project workspace or bot tasks sandbox dir).
	execDir := strings.TrimSpace(in.Project)
	if execDir == "" {
		execDir = filepath.Join(m.homeDir, "home")
		_ = os.MkdirAll(execDir, 0o700)
	}
	absDir, err := filepath.Abs(execDir)
	if err != nil {
		return store.AssignmentTask{}, fmt.Errorf("invalid project directory: %w", err)
	}
	if stat, err := os.Stat(absDir); err != nil || !stat.IsDir() {
		return store.AssignmentTask{}, fmt.Errorf("project directory does not exist: %s", absDir)
	}

	// Optional git worktree creation under `<repo>/.worktrees/`.
	var worktreeDir, worktreeBranch string
	workspaceDir := absDir
	if in.Worktree {
		wtDir, wtBranch, err := createGitWorktree(ctx, absDir, in.Title)
		if err != nil {
			return store.AssignmentTask{}, fmt.Errorf("failed to create git worktree: %w", err)
		}
		worktreeDir = wtDir
		worktreeBranch = wtBranch
		workspaceDir = wtDir
	}

	// Ensure Crush workspace + task session exist if backend is attached.
	var workspaceID, taskSessionID string
	if m.backend != nil {
		ws, _, err := m.backend.CreateWorkspace(proto.Workspace{
			Path:     workspaceDir,
			ClientID: m.botClientID,
		})
		if err != nil {
			return store.AssignmentTask{}, fmt.Errorf("failed to open task workspace: %w", err)
		}
		workspaceID = ws.ID
		if err := m.backend.InitAgent(ctx, ws.ID, false); err != nil {
			slog.Warn("Task workspace agent init deferred", "workspace_id", ws.ID, "error", err)
		}
		sess, err := m.backend.CreateSession(ctx, ws.ID, in.Title)
		if err != nil {
			return store.AssignmentTask{}, fmt.Errorf("failed to create task session: %w", err)
		}
		taskSessionID = sess.ID
		_ = m.backend.AutoApproveSession(ctx, ws.ID, sess.ID)
		m.ensureWorkspaceWatcher(ws)
	} else {
		taskSessionID = "tsk_" + uuid.NewString()[:8]
	}

	now := time.Now().UnixMilli()
	task := store.AssignmentTask{
		SessionID:         taskSessionID,
		WorkspaceID:       workspaceID,
		WorkspaceDir:      absDir,
		WorktreeDir:       worktreeDir,
		WorktreeBranch:    worktreeBranch,
		SpaceID:           in.SpaceID,
		AssignerSessionID: assignerSessionID,
		Title:             strings.TrimSpace(in.Title),
		Content:           strings.TrimSpace(in.Content),
		DoneWhen:          in.DoneWhen,
		UserWords:         strings.TrimSpace(in.UserWords),
		Attachments:       in.Attachments,
		ReviewOfSessionID: in.ReviewOfSessionID,
		Status:            store.TaskStatusQueued,
		CreatedAtMs:       now,
		UpdatedAtMs:       now,
	}

	// Handle takeover atomically before starting successor.
	if takeoverTarget != nil {
		_ = m.Stop(ctx, takeoverTarget.SessionID, "coordinator")
		takeoverTarget.Status = store.TaskStatusTakenOver
		takeoverTarget.CloseReason = "taken_over"
		takeoverTarget.CloseBy = "coordinator"
		takeoverTarget.SuccessorSessionID = task.SessionID
		takeoverTarget.ClosedAtMs = now
		if updated, err := m.store.UpsertTask(ctx, *takeoverTarget); err == nil && m.onTaskUpdate != nil {
			m.onTaskUpdate(updated)
		}
	}

	// Link verdict gate onto reviewed task.
	if reviewedTarget != nil {
		reviewedTarget.ReviewTaskSessionID = task.SessionID
		reviewedTarget.VerdictStatus = "pending"
		reviewedTarget.VerdictRevision++
		if updated, err := m.store.UpsertTask(ctx, *reviewedTarget); err == nil && m.onTaskUpdate != nil {
			m.onTaskUpdate(updated)
		}
	}

	// Check concurrency slots (user-wide cap = MaxActiveAssignments).
	running, _ := m.store.CountRunningTasks(ctx)
	if running >= m.maxActive {
		task.Status = store.TaskStatusQueued
		task.PendingStart = &store.PendingStart{
			Content:     task.Content,
			Attachments: task.Attachments,
			QueuedAtMs:  now,
		}
		saved, err := m.store.UpsertTask(ctx, task)
		if err != nil {
			return store.AssignmentTask{}, err
		}
		_ = m.store.TouchSpaceActivity(ctx, saved.SpaceID)
		if m.onTaskUpdate != nil {
			m.onTaskUpdate(saved)
		}
		return saved, nil
	}

	return m.startTask(ctx, task, true)
}

func (m *AssignmentManager) startTask(ctx context.Context, task store.AssignmentTask, isFirstMessage bool) (store.AssignmentTask, error) {
	task.Status = store.TaskStatusRunning
	task.PendingStart = nil
	task.StalledReason = ""
	task.LastError = ""
	saved, err := m.store.UpsertTask(ctx, task)
	if err != nil {
		return store.AssignmentTask{}, err
	}
	_ = m.store.TouchSpaceActivity(ctx, saved.SpaceID)
	_ = m.store.UpsertProject(ctx, store.ProjectEntry{
		WorkspaceDir:   saved.WorkspaceDir,
		Name:           filepath.Base(saved.WorkspaceDir),
		LastActiveAtMs: time.Now().UnixMilli(),
	})

	if m.backend != nil && saved.WorkspaceID != "" {
		reminder := m.buildExecutionReminder(ctx, saved)
		if reminder != "" {
			_ = m.backend.AddNote(ctx, saved.WorkspaceID, saved.SessionID, reminder)
		}
		promptText := saved.Content
		if isFirstMessage {
			promptText = RenderTaskFirstMessage(saved.Content, criteriaStrings(saved.DoneWhen), saved.UserWords)
		}
		runID := "bot-run-" + uuid.NewString()[:8]
		m.mu.Lock()
		m.pendingRunIDs[saved.SessionID] = runID
		m.mu.Unlock()
		if err := m.backend.SendMessage(saved.WorkspaceID, proto.AgentMessage{
			SessionID: saved.SessionID,
			RunID:     runID,
			Prompt:    promptText,
		}); err != nil {
			saved.Status = store.TaskStatusError
			saved.LastError = err.Error()
			saved, _ = m.store.UpsertTask(ctx, saved)
			if m.onTaskUpdate != nil {
				m.onTaskUpdate(saved)
			}
			return saved, err
		}
	}

	if m.onTaskUpdate != nil {
		m.onTaskUpdate(saved)
	}
	return saved, nil
}

// Send dispatches a follow-up instruction (`rework`, `supplement`, `decision`) to an
// existing task session (re-opening it if idle/stopped/closed).
func (m *AssignmentManager) Send(ctx context.Context, sessionID, content, reason string, nextTurn bool) (store.AssignmentTask, error) {
	task, err := m.store.GetTask(ctx, sessionID)
	if err != nil {
		return store.AssignmentTask{}, err
	}
	if task == nil {
		return store.AssignmentTask{}, fmt.Errorf("task %q not found", sessionID)
	}
	if strings.TrimSpace(content) == "" {
		return store.AssignmentTask{}, errors.New("content is required")
	}
	prefix := ""
	switch reason {
	case "rework":
		prefix = "[返工说明] "
	case "supplement":
		prefix = "[补充要求] "
	case "decision":
		prefix = "[新决定通知] "
	}
	task.Content = prefix + strings.TrimSpace(content)
	task.Status = store.TaskStatusRunning
	task.ClosedAtMs = 0
	task.CloseReason = ""
	task.StopBy = ""
	task.StalledReason = ""

	if m.backend != nil && task.WorkspaceID != "" {
		reminder := m.buildExecutionReminder(ctx, *task)
		if reminder != "" {
			_ = m.backend.AddNote(ctx, task.WorkspaceID, task.SessionID, reminder)
		}
		runID := ""
		if nextTurn {
			runID = "bot-run-" + uuid.NewString()[:8]
		}
		if err := m.backend.SendMessage(task.WorkspaceID, proto.AgentMessage{
			SessionID: task.SessionID,
			RunID:     runID,
			Prompt:    task.Content,
		}); err != nil {
			return store.AssignmentTask{}, err
		}
	}
	saved, err := m.store.UpsertTask(ctx, *task)
	if err != nil {
		return store.AssignmentTask{}, err
	}
	_ = m.store.TouchSpaceActivity(ctx, saved.SpaceID)
	if m.onTaskUpdate != nil {
		m.onTaskUpdate(saved)
	}
	return saved, nil
}

// SummaryItem is one task closure request passed to `assignment_summary`.
type SummaryItem struct {
	SessionID        string            `json:"session_id"`
	Summary          string            `json:"summary"`
	Deliverables     []store.TaskAsset `json:"deliverables,omitempty"`
	UserAskedRecheck bool              `json:"user_asked_recheck,omitempty"`
}

// CloseWithSummary verifies gate conditions (verdict claim, user-stopped review)
// and irreversibly closes tasks via `assignment_summary`.
func (m *AssignmentManager) CloseWithSummary(ctx context.Context, items []SummaryItem) ([]store.AssignmentTask, error) {
	if len(items) == 0 {
		return nil, errors.New("items must not be empty")
	}
	now := time.Now().UnixMilli()
	var closed []store.AssignmentTask
	for _, item := range items {
		task, err := m.store.GetTask(ctx, item.SessionID)
		if err != nil {
			return nil, err
		}
		if task == nil {
			return nil, fmt.Errorf("task %q not found", item.SessionID)
		}
		if task.Status == store.TaskStatusRunning {
			return nil, fmt.Errorf("task %q is still running; wait for completion before closing", task.SessionID)
		}
		if m.verdictGate && task.VerdictStatus != "" && task.VerdictStatus != "claimed" && task.VerdictStatus != "failed" {
			return nil, fmt.Errorf("ASSIGNMENT_VERDICT_REQUIRED: call assignment_claim_verdict(%q) before closing", task.SessionID)
		}
		if task.ReviewStoppedByUser && !item.UserAskedRecheck {
			return nil, fmt.Errorf("task %q review was stopped by user; require user_asked_recheck=true to close", task.SessionID)
		}

		task.Status = store.TaskStatusCompleted
		task.CloseBy = "coordinator"
		if item.UserAskedRecheck {
			task.CloseReason = "re_reviewed"
		} else {
			task.CloseReason = "review_passed"
		}
		task.Conclusion = strings.TrimSpace(item.Summary)
		if len(item.Deliverables) > 0 {
			task.Deliverables = item.Deliverables
		}
		task.ClosedAtMs = now

		saved, err := m.store.UpsertTask(ctx, *task)
		if err != nil {
			return nil, err
		}
		closed = append(closed, saved)
		if m.onTaskUpdate != nil {
			m.onTaskUpdate(saved)
		}
	}
	m.drainQueue(ctx)
	return closed, nil
}

// ClaimVerdict marks the current verdict revision on taskSessionID as read by the coordinator.
func (m *AssignmentManager) ClaimVerdict(ctx context.Context, taskSessionID string) (store.AssignmentTask, error) {
	task, err := m.store.GetTask(ctx, taskSessionID)
	if err != nil {
		return store.AssignmentTask{}, err
	}
	if task == nil {
		return store.AssignmentTask{}, fmt.Errorf("task %q not found", taskSessionID)
	}
	if task.VerdictStatus != "ready" && task.VerdictStatus != "claimed" {
		return store.AssignmentTask{}, fmt.Errorf("task %q has no ready verdict (status=%q)", taskSessionID, task.VerdictStatus)
	}
	task.VerdictStatus = "claimed"
	task.VerdictClaimedRevision = task.VerdictRevision
	saved, err := m.store.UpsertTask(ctx, *task)
	if err != nil {
		return store.AssignmentTask{}, err
	}
	if m.onTaskUpdate != nil {
		m.onTaskUpdate(saved)
	}
	return saved, nil
}

// Stop stops the active turn of a task while leaving the task open as `stopped`.
func (m *AssignmentManager) Stop(ctx context.Context, sessionID, by string) error {
	task, err := m.store.GetTask(ctx, sessionID)
	if err != nil || task == nil {
		return err
	}
	if m.backend != nil && task.WorkspaceID != "" {
		_ = m.backend.CancelSession(task.WorkspaceID, task.SessionID)
	}
	task.Status = store.TaskStatusStopped
	task.StopBy = by
	saved, err := m.store.UpsertTask(ctx, *task)
	if err != nil {
		return err
	}
	if m.onTaskUpdate != nil {
		m.onTaskUpdate(saved)
	}
	m.drainQueue(ctx)
	return nil
}

// Cancel interrupts a task, clears its queue, and permanently closes it as `cancelled`.
func (m *AssignmentManager) Cancel(ctx context.Context, sessionID, by string) (store.AssignmentTask, error) {
	task, err := m.store.GetTask(ctx, sessionID)
	if err != nil {
		return store.AssignmentTask{}, err
	}
	if task == nil {
		return store.AssignmentTask{}, fmt.Errorf("task %q not found", sessionID)
	}
	if m.backend != nil && task.WorkspaceID != "" {
		_ = m.backend.CancelSession(task.WorkspaceID, task.SessionID)
		_ = m.backend.ClearQueue(task.WorkspaceID, task.SessionID)
	}
	task.Status = store.TaskStatusCancelled
	task.CloseReason = "cancelled"
	task.CloseBy = by
	task.PendingStart = nil
	task.ClosedAtMs = time.Now().UnixMilli()
	saved, err := m.store.UpsertTask(ctx, *task)
	if err != nil {
		return store.AssignmentTask{}, err
	}
	if m.onTaskUpdate != nil {
		m.onTaskUpdate(saved)
	}
	m.drainQueue(ctx)
	return saved, nil
}

// MarkCompleteByUser marks an open task completed directly from user UI/API action.
func (m *AssignmentManager) MarkCompleteByUser(ctx context.Context, sessionID string) (store.AssignmentTask, error) {
	task, err := m.store.GetTask(ctx, sessionID)
	if err != nil {
		return store.AssignmentTask{}, err
	}
	if task == nil {
		return store.AssignmentTask{}, fmt.Errorf("task %q not found", sessionID)
	}
	task.Status = store.TaskStatusCompleted
	task.CloseBy = "user"
	task.CloseReason = "user_marked"
	task.ClosedAtMs = time.Now().UnixMilli()
	saved, err := m.store.UpsertTask(ctx, *task)
	if err != nil {
		return store.AssignmentTask{}, err
	}
	if m.onTaskUpdate != nil {
		m.onTaskUpdate(saved)
	}
	m.drainQueue(ctx)
	return saved, nil
}

func (m *AssignmentManager) drainQueue(ctx context.Context) {
	for {
		running, err := m.store.CountRunningTasks(ctx)
		if err != nil || running >= m.maxActive {
			return
		}
		next, err := m.store.NextQueuedTask(ctx)
		if err != nil || next == nil {
			return
		}
		if _, err := m.startTask(ctx, *next, true); err != nil {
			slog.Error("Failed to start queued bot task", "session_id", next.SessionID, "error", err)
			return
		}
	}
}

func (m *AssignmentManager) ensureWorkspaceWatcher(ws *backend.Workspace) {
	m.mu.Lock()
	if _, ok := m.watchingWorkspaces[ws.ID]; ok {
		m.mu.Unlock()
		return
	}
	watchCtx, cancel := context.WithCancel(context.Background())
	m.watchingWorkspaces[ws.ID] = cancel
	m.mu.Unlock()

	sub := ws.RunCompletions().Subscribe(watchCtx)
	go func() {
		for ev := range sub {
			m.handleRunComplete(watchCtx, ev.Payload)
		}
	}()
}

func (m *AssignmentManager) handleRunComplete(ctx context.Context, rc notify.RunComplete) {
	task, err := m.store.GetTask(ctx, rc.SessionID)
	if err != nil || task == nil {
		return
	}
	// Ignore completions for tasks explicitly stopped or cancelled by coordinator.
	if task.Status == store.TaskStatusCancelled || task.Status == store.TaskStatusTakenOver ||
		(task.Status == store.TaskStatusStopped && task.StopBy == "coordinator") {
		return
	}

	task.LastReply = rc.Text
	deliv, evid := ParseDeliverAssets(rc.Text)
	if len(deliv) > 0 {
		task.Deliverables = deliv
	}
	if len(evid) > 0 {
		task.Evidence = evid
	}

	status := "completed"
	if rc.Cancelled {
		status = "stopped"
		task.Status = store.TaskStatusStopped
		if task.StopBy == "" {
			task.StopBy = "user"
		}
	} else if rc.Error != "" {
		status = "error"
		task.Status = store.TaskStatusError
		task.LastError = rc.Error
	} else {
		task.Status = store.TaskStatusReviewing
	}

	var checks []ReviewCheckResult
	if m.reviewChecks && status == "completed" {
		wd := task.WorkspaceDir
		if task.WorktreeDir != "" {
			wd = task.WorktreeDir
		}
		checks = EvaluateDoneWhenChecks(wd, task.DoneWhen)
	}

	// If this task was a verdict review task, update the reviewed task's verdict gate.
	isVerdict := false
	reviewedID := task.ReviewOfSessionID
	if reviewedID != "" {
		isVerdict = true
		if reviewed, err := m.store.GetTask(ctx, reviewedID); err == nil && reviewed != nil {
			if status == "completed" {
				reviewed.VerdictStatus = "ready"
				reviewed.VerdictSummary = rc.Text
			} else {
				reviewed.VerdictStatus = "failed"
			}
			if updatedReviewed, err := m.store.UpsertTask(ctx, *reviewed); err == nil && m.onTaskUpdate != nil {
				m.onTaskUpdate(updatedReviewed)
			}
		}
		if status == "completed" {
			task.Status = store.TaskStatusCompleted
			task.CloseBy = "system"
			task.CloseReason = "review_passed"
			task.ClosedAtMs = time.Now().UnixMilli()
		}
	}

	saved, err := m.store.UpsertTask(ctx, *task)
	if err != nil {
		return
	}
	if m.onTaskUpdate != nil {
		m.onTaskUpdate(saved)
	}
	m.drainQueue(ctx)

	if m.onReport != nil {
		m.onReport(TaskReportEvent{
			Task:            saved,
			Status:          status,
			Reply:           rc.Text,
			Error:           rc.Error,
			Checks:          checks,
			IsVerdictNotice: isVerdict,
			ReviewedTaskID:  reviewedID,
			UserInitiated:   saved.UserInitiatedRound,
		})
	}
}

func (m *AssignmentManager) buildExecutionReminder(ctx context.Context, task store.AssignmentTask) string {
	var in ExecutionReminderInput
	if task.SpaceID != "" {
		if sp, err := m.store.GetSpace(ctx, task.SpaceID); err == nil && sp != nil {
			in.SpaceName = sp.Name
			in.OverallGoal = sp.Goal
			in.SpaceDir = m.spaces.SpaceDir(sp.ID)
			if doc, err := m.spaces.ReadContext(ctx, sp.ID); err == nil && doc != nil {
				in.ContextExcerpt = SectionCutExcerpt(doc.Summary, 1_500)
			}
		}
	}
	if entries, err := m.store.ListWorkingStateEntries(ctx); err == nil {
		in.GlobalConstraint = botctx.RenderGlobalConstraintExcerpt(entries, botctx.GlobalConstraintExcerptTokens)
	}
	in.Criteria = criteriaStrings(task.DoneWhen)
	if task.WorktreeDir != "" {
		in.WorkingDir = task.WorktreeDir
		in.IsWorktree = true
	} else {
		in.WorkingDir = task.WorkspaceDir
	}
	return RenderExecutionReminder(in)
}

func criteriaStrings(items []store.DoneWhenItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		if it.Text != "" {
			out = append(out, it.Text)
		} else if it.Kind != "" && it.File != "" {
			out = append(out, fmt.Sprintf("[%s] %s", it.Kind, it.File))
		}
	}
	return out
}

func createGitWorktree(ctx context.Context, repoDir, title string) (string, string, error) {
	slug := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return '-'
	}, title)
	slug = strings.Trim(slug, "-")
	if len(slug) > 24 {
		slug = slug[:24]
	}
	if slug == "" {
		slug = "task"
	}
	id := uuid.NewString()[:6]
	branch := fmt.Sprintf("bot/%s-%s", slug, id)
	wtDir := filepath.Join(repoDir, ".worktrees", fmt.Sprintf("%s-%s", slug, id))
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o755); err != nil {
		return "", "", err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "worktree", "add", "-b", branch, wtDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("git worktree add failed: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return wtDir, branch, nil
}
