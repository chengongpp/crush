package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"charm.land/fantasy"
	botctx "github.com/charmbracelet/crush/internal/bot/context"
	"github.com/charmbracelet/crush/internal/bot/store"
	"github.com/google/uuid"
)

// turnToolState holds per-turn mutable state shared between coordinator tools
// and the turn execution loop.
type turnToolState struct {
	sessionID        string
	turnID           string
	observer         *RoundBudgetObserver
	askedMessageIDs  map[string]struct{}
	currentUserWords string
	deliveredBubbles []string
}

// buildCoordinatorTools constructs the strict-allowlist tool suite for the Bot
// Coordinator. Operator tools (bash, edit, write, multiedit) are deliberately
// excluded to enforce Bunny's coordinator trust boundary.
func (s *Service) buildCoordinatorTools(ts *turnToolState) []fantasy.AgentTool {
	tools := []fantasy.AgentTool{
		s.newSendToUserTool(ts),
		s.newAssignmentCreateTool(ts),
		s.newAssignmentSendTool(),
		s.newAssignmentSummaryTool(ts),
		s.newAssignmentStopTool(),
		s.newAssignmentCancelTool(),
		s.newSpaceListTool(),
		s.newSpaceGetTool(),
		s.newSpaceCreateTool(ts),
		s.newSpaceUpdateTool(ts),
		s.newSpaceContextReadTool(),
		s.newSpaceContextWriteTool(ts),
		s.newWorkingStateTool(ts),
		s.newConversationSearchTool(ts),
		s.newConversationReadTool(ts),
		s.newProjectListTool(),
		s.newSessionListTool(),
		s.newSessionGetTool(),
		s.newSessionMessagesTool(),
		s.newCronCreateTool(),
		s.newCronReadTool(),
		s.newCronUpdateTool(),
		s.newCronDeleteTool(),
		s.newSelfReminderTool(),
		s.newInboxListTool(),
		s.newInboxReadTool(),
		s.newInboxUpdateTool(),
		s.newInboxSendPeerTool(),
		s.newInboxPeersTool(),
		s.newAskUserTool(ts),
	}
	if s.opts.VerdictGate {
		tools = append(tools, s.newAssignmentClaimVerdictTool())
	}
	if s.opts.MemoryEnabled {
		tools = append(tools, s.newRememberTool())
	}
	if s.opts.HelperAgents {
		tools = append(tools, s.newHelperTaskTool(ts))
	}

	wrapped := make([]fantasy.AgentTool, len(tools))
	for i, t := range tools {
		wrapped[i] = &guardedCoordinatorTool{
			AgentTool: t,
			observer:  ts.observer,
		}
	}
	return wrapped
}

// guardedCoordinatorTool enforces RoundBudgetObserver limits on every tool call.
type guardedCoordinatorTool struct {
	fantasy.AgentTool
	observer *RoundBudgetObserver
}

func (g *guardedCoordinatorTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	if g.observer != nil {
		if refusal := g.observer.CheckAndRecord(call.Name, call.Input); refusal != "" {
			return fantasy.NewTextErrorResponse(refusal), nil
		}
	}
	return g.AgentTool.Run(ctx, call)
}

// --- 1. send_to_user ---

// stringList generates a clean JSON Schema (`{"type":"array","items":{"type":"string"}}`)
// while gracefully accepting either a JSON array of strings or a single JSON string at runtime.
type stringList []string

func (l *stringList) UnmarshalJSON(data []byte) error {
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		var out []string
		for _, item := range arr {
			if t := strings.TrimSpace(item); t != "" {
				out = append(out, t)
			}
		}
		*l = out
		return nil
	}
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		if t := strings.TrimSpace(single); t != "" {
			*l = []string{t}
		} else {
			*l = nil
		}
		return nil
	}
	return fmt.Errorf("content must be a string or an array of strings")
}

type sendToUserParams struct {
	Content       stringList `json:"content" description:"Array of Markdown strings to display to the user (each element renders as one message bubble)."`
	QuoteQuestion string     `json:"quote_question,omitempty" description:"Optional question being replied to."`
	EndTurn       bool       `json:"end_turn,omitempty" description:"Set true on the final reply to immediately terminate the current turn."`
}

func (s *Service) newSendToUserTool(ts *turnToolState) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"send_to_user",
		"Deliver visible Markdown messages to the user. Users ONLY see what send_to_user delivers. Pass content as an array of Markdown strings (even for one bubble). Set end_turn=true only when all work for this turn is complete.",
		func(ctx context.Context, params sendToUserParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			bubbles := []string(params.Content)
			if len(bubbles) == 0 {
				return fantasy.NewTextErrorResponse("send_to_user requires non-empty content (array of Markdown strings)"), nil
			}
			now := time.Now().UnixMilli()
			msgID := "msg-" + uuid.NewString()[:8]
			if ts != nil {
				ts.deliveredBubbles = append(ts.deliveredBubbles, bubbles...)
				if ts.observer != nil {
					ts.observer.RecordSendToUser(params.EndTurn)
				}
			}
			s.publishEvent(Event{
				Type:          EventUserBubble,
				SessionID:     ts.sessionID,
				TurnID:        ts.turnID,
				MessageID:     msgID,
				TimestampMs:   now,
				Bubbles:       bubbles,
				QuoteQuestion: params.QuoteQuestion,
				EndTurn:       params.EndTurn,
			})
			resp := map[string]any{
				"delivered":  true,
				"message_id": msgID,
				"bubbles":    len(bubbles),
				"end_turn":   params.EndTurn,
			}
			return jsonToolResponse(resp), nil
		},
	)
}

// --- 2. Assignment Lifecycle Tools ---

// doneWhenArg generates a clean JSON Schema for typed completion check objects
// while also accepting plain string criteria at runtime.
type doneWhenArg struct {
	Text string   `json:"text,omitempty" description:"Plain completion criterion text."`
	Kind string   `json:"kind,omitempty" description:"Optional automated file check kind: file_exists, contains, not_contains, or heading."`
	File string   `json:"file,omitempty" description:"Target file path relative to workspace for automated checks."`
	All  []string `json:"all,omitempty" description:"Substrings/headings that must all match."`
	Any  []string `json:"any,omitempty" description:"Substrings/headings where at least one must match."`
}

func (d *doneWhenArg) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		d.Text = strings.TrimSpace(s)
		return nil
	}
	type alias doneWhenArg
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*d = doneWhenArg(a)
	return nil
}

type assignmentCreateParams struct {
	Title     string        `json:"title" description:"Short, stable noun-phrase label (2-6 words) naming the deliverable."`
	Content   string        `json:"content" description:"Self-contained task brief in the user's language."`
	DoneWhen  []doneWhenArg `json:"done_when,omitempty" description:"Completion criteria: list of {text} or typed check objects {kind, file, all?, any?} (plain strings also accepted)."`
	UserWords string        `json:"user_words,omitempty" description:"Verbatim user request words."`
	Project   string        `json:"project,omitempty" description:"Absolute workspace directory from project_list."`
	Space     string        `json:"space,omitempty" description:"Space ID (from bot_task_space_list or bot_task_space_create)."`
	Worktree  bool          `json:"worktree,omitempty" description:"Create an isolated git worktree under .worktrees/ when modifying tracked code."`
	TakesOver string        `json:"takes_over,omitempty" description:"Existing open task session_id to supersede."`
	ReviewOf  string        `json:"review_of,omitempty" description:"Task session_id to independently verify (requires verdict_gate)."`
}

func (s *Service) newAssignmentCreateTool(ts *turnToolState) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"assignment_create",
		"Dispatch a delegated execution task to an independent Crush session. Put every task into a space. Tasks run asynchronously and report back via <task-report>.",
		func(ctx context.Context, params assignmentCreateParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			doneWhen := parseDoneWhenArgs(params.DoneWhen)
			userWords := params.UserWords
			if userWords == "" && ts != nil {
				userWords = ts.currentUserWords
			}
			task, err := s.assignments.Create(ctx, ts.sessionID, CreateAssignmentInput{
				Title:             params.Title,
				Content:           params.Content,
				DoneWhen:          doneWhen,
				UserWords:         userWords,
				Project:           params.Project,
				SpaceID:           params.Space,
				Worktree:          params.Worktree,
				TakesOver:         params.TakesOver,
				ReviewOfSessionID: params.ReviewOf,
			})
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(map[string]any{
				"session_id":      task.SessionID,
				"title":           task.Title,
				"space_id":        task.SpaceID,
				"status":          task.Status,
				"workspace_dir":   task.WorkspaceDir,
				"worktree_dir":    task.WorktreeDir,
				"worktree_branch": task.WorktreeBranch,
			}), nil
		},
	)
}

func parseDoneWhenArgs(args []doneWhenArg) []store.DoneWhenItem {
	var out []store.DoneWhenItem
	for _, a := range args {
		if strings.TrimSpace(a.Text) == "" && strings.TrimSpace(a.Kind) == "" {
			continue
		}
		out = append(out, store.DoneWhenItem{
			Text: strings.TrimSpace(a.Text),
			Kind: strings.TrimSpace(a.Kind),
			File: strings.TrimSpace(a.File),
			All:  a.All,
			Any:  a.Any,
		})
	}
	return out
}

type assignmentSendParams struct {
	SessionID string `json:"session_id" description:"Target task session ID."`
	Content   string `json:"content" description:"Follow-up instructions in the user's language."`
	Reason    string `json:"reason" description:"One of: rework, supplement, decision."`
	NextTurn  bool   `json:"next_turn,omitempty" description:"Queue as next turn instead of steering active turn."`
}

func (s *Service) newAssignmentSendTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"assignment_send",
		"Send follow-up instructions (rework, supplement, or decision) to an existing delegated task session.",
		func(ctx context.Context, params assignmentSendParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			task, err := s.assignments.Send(ctx, params.SessionID, params.Content, params.Reason, params.NextTurn)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(map[string]any{
				"session_id": task.SessionID,
				"status":     task.Status,
				"reason":     params.Reason,
			}), nil
		},
	)
}

type assignmentSummaryParams struct {
	Items []SummaryItem `json:"items" description:"List of tasks to close with verified conclusions and optional deliverables."`
}

func (s *Service) newAssignmentSummaryTool(ts *turnToolState) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"assignment_summary",
		"Record verified conclusions and close delegated tasks after reviewing their results. Always report the verified outcome to the user via send_to_user.",
		func(ctx context.Context, params assignmentSummaryParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			closed, err := s.assignments.CloseWithSummary(ctx, params.Items)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if ts != nil && ts.observer != nil {
				ts.observer.RecordSummaryConcluded(len(closed))
			}
			ids := make([]string, len(closed))
			for i, t := range closed {
				ids[i] = t.SessionID
			}
			return jsonToolResponse(map[string]any{
				"closed": ids,
				"count":  len(closed),
			}), nil
		},
	)
}

type assignmentIDParams struct {
	SessionID string `json:"session_id" description:"Target task session ID."`
}

func (s *Service) newAssignmentStopTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"assignment_stop",
		"Stop the currently running round of a task while leaving the task open as stopped.",
		func(ctx context.Context, params assignmentIDParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if err := s.assignments.Stop(ctx, params.SessionID, "coordinator"); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(map[string]any{"session_id": params.SessionID, "status": "stopped"}), nil
		},
	)
}

func (s *Service) newAssignmentCancelTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"assignment_cancel",
		"Interrupt a task, clear queued messages, and permanently close it as cancelled.",
		func(ctx context.Context, params assignmentIDParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			task, err := s.assignments.Cancel(ctx, params.SessionID, "coordinator")
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(map[string]any{"session_id": task.SessionID, "status": task.Status}), nil
		},
	)
}

func (s *Service) newAssignmentClaimVerdictTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"assignment_claim_verdict",
		"Acknowledge a completed review verdict for a task before closing it with assignment_summary.",
		func(ctx context.Context, params assignmentIDParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			task, err := s.assignments.ClaimVerdict(ctx, params.SessionID)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(map[string]any{
				"session_id":       task.SessionID,
				"verdict_status":   task.VerdictStatus,
				"verdict_revision": task.VerdictRevision,
			}), nil
		},
	)
}

// --- 3. Task Space & context.md Tools ---

type emptyParams struct{}

func (s *Service) newSpaceListTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"bot_task_space_list",
		"List all task spaces (事项) with their goals, linked projects, and open task counts.",
		func(ctx context.Context, _ emptyParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			spaces, err := s.store.ListSpaces(ctx)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			tasks, _ := s.store.ListTasks(ctx, "")
			openCount := make(map[string]int)
			for _, t := range tasks {
				if t.Status.IsOpen() {
					openCount[t.SpaceID]++
				}
			}
			type row struct {
				store.TaskSpace
				OpenTasks int `json:"open_tasks"`
			}
			out := make([]row, len(spaces))
			for i, sp := range spaces {
				out[i] = row{TaskSpace: sp, OpenTasks: openCount[sp.ID]}
			}
			return jsonToolResponse(out), nil
		},
	)
}

type spaceIDParams struct {
	SpaceID string `json:"space_id" description:"Target space ID."`
}

func (s *Service) newSpaceGetTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"bot_task_space_get",
		"Get details and associated tasks of a single task space.",
		func(ctx context.Context, params spaceIDParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			sp, err := s.store.GetSpace(ctx, params.SpaceID)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if sp == nil {
				return fantasy.NewTextErrorResponse("space not found"), nil
			}
			tasks, _ := s.store.ListTasks(ctx, sp.ID)
			return jsonToolResponse(map[string]any{
				"space": sp,
				"tasks": tasks,
			}), nil
		},
	)
}

type spaceCreateParams struct {
	Name     string   `json:"name" description:"Concise noun-phrase space name in the user's language."`
	Goal     string   `json:"goal" description:"Clear objective of this space."`
	Color    string   `json:"color,omitempty" description:"Optional color tag."`
	Projects []string `json:"projects,omitempty" description:"Associated workspace directories."`
}

func (s *Service) newSpaceCreateTool(ts *turnToolState) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"bot_task_space_create",
		"Create a new task space (事项) with its own context.md brief and artifacts directory.",
		func(ctx context.Context, params spaceCreateParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			sp, err := s.spaces.Create(ctx, params.Name, params.Goal, params.Color, params.Projects, ts.sessionID)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			s.publishEvent(Event{Type: EventSpaceUpdate, SessionID: ts.sessionID, TimestampMs: time.Now().UnixMilli(), Detail: sp.ID})
			return jsonToolResponse(sp), nil
		},
	)
}

type spaceUpdateParams struct {
	SpaceID  string   `json:"space_id" description:"Target space ID."`
	Name     *string  `json:"name,omitempty" description:"Updated space name."`
	Goal     *string  `json:"goal,omitempty" description:"Updated space goal."`
	Color    *string  `json:"color,omitempty" description:"Updated color."`
	Projects []string `json:"projects,omitempty" description:"Updated associated project directories."`
}

func (s *Service) newSpaceUpdateTool(ts *turnToolState) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"bot_task_space_update",
		"Update a task space's name, goal, color, or linked projects.",
		func(ctx context.Context, params spaceUpdateParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			sp, err := s.spaces.Update(ctx, params.SpaceID, params.Name, params.Goal, params.Color, params.Projects, params.Projects != nil, ts.sessionID, true)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			s.publishEvent(Event{Type: EventSpaceUpdate, SessionID: ts.sessionID, TimestampMs: time.Now().UnixMilli(), Detail: sp.ID})
			return jsonToolResponse(sp), nil
		},
	)
}

func (s *Service) newSpaceContextReadTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"bot_task_space_context_read",
		"Read a space's context.md brief and its current optimistic locking revision.",
		func(ctx context.Context, params spaceIDParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			doc, err := s.spaces.ReadContext(ctx, params.SpaceID)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(map[string]any{
				"space_id":  doc.SpaceID,
				"goal":      doc.Goal,
				"summary":   doc.Summary,
				"revision":  doc.Revision,
				"space_dir": doc.SpaceDir,
			}), nil
		},
	)
}

type spaceContextWriteParams struct {
	SpaceID  string              `json:"space_id" description:"Target space ID."`
	Revision string              `json:"revision" description:"Exact revision returned by bot_task_space_context_read."`
	Summary  *string             `json:"summary,omitempty" description:"Full replacement summary Markdown (mutually exclusive with sections)."`
	Sections []SpaceSectionPatch `json:"sections,omitempty" description:"Partial section updates [{heading, content}]."`
	EndTurn  bool                `json:"end_turn,omitempty" description:"Set true to end this turn immediately after writing."`
}

func (s *Service) newSpaceContextWriteTool(ts *turnToolState) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"bot_task_space_context_write",
		"Update a space's context.md brief using optimistic revision locking. Pass either summary or sections. Set end_turn=true only when nothing else remains for this turn.",
		func(ctx context.Context, params spaceContextWriteParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Revision == "" {
				return fantasy.NewTextErrorResponse("revision is required; call bot_task_space_context_read first"), nil
			}
			doc, err := s.spaces.WriteContext(ctx, params.SpaceID, params.Revision, params.Summary, params.Sections, ts.sessionID, true)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if params.EndTurn && ts != nil && ts.observer != nil {
				ts.observer.RecordContextWriteEndTurn()
			}
			tasks, _ := s.store.ListTasks(ctx, params.SpaceID)
			var openTasks []map[string]string
			for _, t := range tasks {
				if t.Status.IsOpen() {
					openTasks = append(openTasks, map[string]string{"session_id": t.SessionID, "title": t.Title, "status": string(t.Status)})
				}
			}
			resp := map[string]any{
				"space_id": doc.SpaceID,
				"revision": doc.Revision,
				"end_turn": params.EndTurn,
			}
			if len(openTasks) > 0 {
				resp["open_tasks"] = openTasks
				resp["notice_hint"] = SpaceContextNoticeHint
			}
			return jsonToolResponse(resp), nil
		},
	)
}

// --- 4. Working-State Ledger Tool ---

type workingStateParams struct {
	Action      string `json:"action" description:"One of: add, update, close, list."`
	Kind        string `json:"kind,omitempty" description:"For add: correction, constraint, open_question, context_gap."`
	Scope       string `json:"scope,omitempty" description:"global (default) or space:<id> (only for context_gap)."`
	Text        string `json:"text,omitempty" description:"Entry wording (prefer user's verbatim words)."`
	Replaces    string `json:"replaces,omitempty" description:"Old behavior being corrected (only for kind=correction)."`
	ExpiresInMs int64  `json:"expires_in_ms,omitempty" description:"Optional expiry duration in milliseconds."`
	ID          string `json:"id,omitempty" description:"Target entry ID for update or close."`
	Reason      string `json:"reason,omitempty" description:"For close: done, answered, withdrawn."`
	Note        string `json:"note,omitempty" description:"For close: user's answer or resolution note."`
}

func (s *Service) newWorkingStateTool(ts *turnToolState) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"working_state",
		"Read and maintain the working-state ledger (近期约定): cross-matter corrections, constraints, unanswered open_questions, and space context_gap items.",
		func(ctx context.Context, params workingStateParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			switch params.Action {
			case "list":
				entries, err := s.store.ListWorkingStateEntries(ctx)
				if err != nil {
					return fantasy.NewTextErrorResponse(err.Error()), nil
				}
				now := time.Now().UnixMilli()
				var visible []store.WorkingStateEntry
				for _, e := range entries {
					if botctx.IsInjectedWorkingStateEntry(e, now) {
						visible = append(visible, e)
					}
				}
				return jsonToolResponse(visible), nil

			case "add":
				scope := params.Scope
				if scope == "" {
					scope = "global"
				}
				var exp int64
				if params.ExpiresInMs > 0 {
					exp = time.Now().UnixMilli() + params.ExpiresInMs
				}
				entry, err := s.store.AddWorkingStateEntry(ctx, store.WorkingStateEntry{
					Kind:        store.WorkingStateKind(params.Kind),
					Scope:       scope,
					Text:        params.Text,
					Replaces:    params.Replaces,
					ExpiresAtMs: exp,
					UpdatedBy:   store.LedgerActorFront,
				})
				if err != nil {
					return fantasy.NewTextErrorResponse(err.Error()), nil
				}
				// Coordinator's own writes silently absorb into baseline.
				_ = s.store.LateAbsorb(ctx, ts.sessionID, "ledger:"+entry.ID, botctx.WorkingStateDeliveryKey(entry))
				s.publishEvent(Event{Type: EventLedgerUpdate, SessionID: ts.sessionID, TimestampMs: time.Now().UnixMilli(), Detail: entry.ID})
				return jsonToolResponse(entry), nil

			case "update":
				entry, err := s.store.UpdateWorkingStateEntry(ctx, params.ID, params.Text, store.LedgerActorFront, "", 0)
				if err != nil {
					return fantasy.NewTextErrorResponse(err.Error()), nil
				}
				_ = s.store.LateAbsorb(ctx, ts.sessionID, "ledger:"+entry.ID, botctx.WorkingStateDeliveryKey(entry))
				s.publishEvent(Event{Type: EventLedgerUpdate, SessionID: ts.sessionID, TimestampMs: time.Now().UnixMilli(), Detail: entry.ID})
				return jsonToolResponse(entry), nil

			case "close":
				entry, err := s.store.CloseWorkingStateEntry(ctx, params.ID, store.WorkingStateCloseReason(params.Reason), params.Note, store.LedgerActorFront)
				if err != nil {
					return fantasy.NewTextErrorResponse(err.Error()), nil
				}
				_ = s.store.LateAbsorb(ctx, ts.sessionID, "ledger:"+entry.ID, botctx.WorkingStateDeliveryKey(entry))
				s.publishEvent(Event{Type: EventLedgerUpdate, SessionID: ts.sessionID, TimestampMs: time.Now().UnixMilli(), Detail: entry.ID})
				return jsonToolResponse(entry), nil

			default:
				return fantasy.NewTextErrorResponse("working_state action must be add, update, close, or list"), nil
			}
		},
	)
}

// --- 5. Conversation Search & Read (Full-History Recall Across Compacted Segments) ---

type convSearchParams struct {
	Query   string `json:"query" description:"Keywords to search across earlier main conversation messages (supports OR)."`
	SinceMs int64  `json:"since_ms,omitempty" description:"Filter messages at or after this Unix ms timestamp."`
	UntilMs int64  `json:"until_ms,omitempty" description:"Filter messages at or before this Unix ms timestamp."`
	Space   string `json:"space,omitempty" description:"Filter by space ID."`
	Task    string `json:"task,omitempty" description:"Filter by task ID."`
	Role    string `json:"role,omitempty" description:"Filter by role: user, assistant, report."`
	Offset  int    `json:"offset,omitempty" description:"Pagination offset."`
	Limit   int    `json:"limit,omitempty" description:"Maximum matches to return (default 10)."`
}

func (s *Service) newConversationSearchTool(ts *turnToolState) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"conversation_search",
		"Search archived and active messages in the Bot main conversation by keywords (supports OR and relaxed fallback). Returns display message IDs for conversation_read.",
		func(ctx context.Context, params convSearchParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			limit := params.Limit
			if limit <= 0 || limit > 30 {
				limit = 10
			}
			matches, err := s.store.SearchMessages(ctx, store.SearchOptions{
				SessionID:         ts.sessionID,
				Query:             params.Query,
				SinceMs:           params.SinceMs,
				UntilMs:           params.UntilMs,
				SpaceID:           params.Space,
				TaskID:            params.Task,
				Role:              params.Role,
				ExcludeMessageIDs: ts.askedMessageIDs,
				Limit:             limit,
				Offset:            params.Offset,
			})
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			type hit struct {
				MessageID string `json:"message_id"`
				Role      string `json:"role"`
				Time      string `json:"time"`
				Snippet   string `json:"snippet"`
			}
			out := make([]hit, len(matches))
			for i, m := range matches {
				out[i] = hit{
					MessageID: m.MessageID,
					Role:      m.Role,
					Time:      botctx.FormatHandoffTime(m.CreatedAtMs),
					Snippet:   botctx.PreviewBody(m.Body, 160),
				}
			}
			return jsonToolResponse(map[string]any{
				"hits":   out,
				"count":  len(out),
				"offset": params.Offset,
			}), nil
		},
	)
}

type convReadParams struct {
	MessageID string `json:"message_id" description:"Display message ID returned by conversation_search, handoff header, or recall pointers."`
	Around    int    `json:"around,omitempty" description:"Number of neighboring messages before and after to include (0..3)."`
	Offset    int    `json:"offset,omitempty" description:"Character offset for reading very long messages."`
}

func (s *Service) newConversationReadTool(ts *turnToolState) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"conversation_read",
		"Read the full verbatim text of an earlier main conversation message by display message_id, plus optional neighboring messages (around: 0..3).",
		func(ctx context.Context, params convReadParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			msgs, err := s.store.ReadMessagesAround(ctx, ts.sessionID, params.MessageID, params.Around)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if len(msgs) == 0 {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("message %q not found", params.MessageID)), nil
			}
			type item struct {
				MessageID   string                    `json:"message_id"`
				Role        string                    `json:"role"`
				Time        string                    `json:"time"`
				Text        string                    `json:"text"`
				Truncated   bool                      `json:"truncated,omitempty"`
				NextOffset  int                       `json:"next_offset,omitempty"`
				Attachments []store.MessageAttachment `json:"attachments,omitempty"`
			}
			const maxChunk = 6_000
			out := make([]item, len(msgs))
			for i, m := range msgs {
				body := m.VisibleText
				if body == "" {
					body = m.TextContent()
				}
				runes := []rune(body)
				truncated := false
				nextOff := 0
				if m.ID == params.MessageID && params.Offset > 0 && params.Offset < len(runes) {
					runes = runes[params.Offset:]
				}
				if len(runes) > maxChunk {
					runes = runes[:maxChunk]
					truncated = true
					nextOff = params.Offset + maxChunk
				}
				out[i] = item{
					MessageID:   m.ID,
					Role:        m.Role,
					Time:        botctx.FormatHandoffTime(m.CreatedAtMs),
					Text:        string(runes),
					Truncated:   truncated,
					NextOffset:  nextOff,
					Attachments: m.Attachments,
				}
			}
			return jsonToolResponse(out), nil
		},
	)
}

// --- 6. Read-Only Project & Session Queries ---

func (s *Service) newProjectListTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"project_list",
		"List registered project workspace directories. Use workspace_dir when passing project to assignment_create.",
		func(ctx context.Context, _ emptyParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			projects := s.listKnownProjects(ctx)
			return jsonToolResponse(projects), nil
		},
	)
}

type sessionListParams struct {
	SpaceID string `json:"space_id,omitempty" description:"Optional space ID filter."`
}

func (s *Service) newSessionListTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"session_list",
		"List delegated task sessions and hosted Crush sessions (read-only).",
		func(ctx context.Context, params sessionListParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			tasks, err := s.store.ListTasks(ctx, params.SpaceID)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(tasks), nil
		},
	)
}

func (s *Service) newSessionGetTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"session_get",
		"Get status and metadata of a task session (read-only).",
		func(ctx context.Context, params assignmentIDParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			task, err := s.store.GetTask(ctx, params.SessionID)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if task == nil {
				return fantasy.NewTextErrorResponse("session not found"), nil
			}
			return jsonToolResponse(task), nil
		},
	)
}

type sessionMessagesParams struct {
	SessionID string `json:"session_id" description:"Task session ID to inspect."`
	Limit     int    `json:"limit,omitempty" description:"Maximum recent messages to return (default 20)."`
}

func (s *Service) newSessionMessagesTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"session_messages",
		"Read messages from a delegated task session (read-only).",
		func(ctx context.Context, params sessionMessagesParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			task, err := s.store.GetTask(ctx, params.SessionID)
			if err != nil || task == nil {
				return fantasy.NewTextErrorResponse("task session not found"), nil
			}
			if s.backend == nil || task.WorkspaceID == "" {
				return jsonToolResponse(map[string]any{
					"session_id": task.SessionID,
					"last_reply": task.LastReply,
				}), nil
			}
			msgs, err := s.backend.ListSessionMessages(ctx, task.WorkspaceID, task.SessionID)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			limit := params.Limit
			if limit <= 0 {
				limit = 20
			}
			if len(msgs) > limit {
				msgs = msgs[len(msgs)-limit:]
			}
			type view struct {
				ID   string `json:"id"`
				Role string `json:"role"`
				Text string `json:"text"`
			}
			out := make([]view, len(msgs))
			for i, m := range msgs {
				out[i] = view{ID: m.ID, Role: string(m.Role), Text: m.Content().String()}
			}
			return jsonToolResponse(out), nil
		},
	)
}

// --- 7. Schedules & Self-Reminder Tools ---

type cronCreateParams struct {
	Name    string `json:"name" description:"Name of the recurring schedule."`
	Every   string `json:"every" description:"Interval duration (e.g. 5m, 1h, 24h)."`
	Prompt  string `json:"prompt" description:"Prompt executed when the schedule triggers."`
	SpaceID string `json:"space,omitempty" description:"Optional space ID."`
}

func (s *Service) newCronCreateTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"cron_create",
		"Create a recurring scheduled routine for the Bot main conversation.",
		func(ctx context.Context, params cronCreateParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			dur, err := time.ParseDuration(strings.TrimSpace(params.Every))
			if err != nil || dur < time.Minute {
				return fantasy.NewTextErrorResponse("every must be a valid Go duration >= 1m (e.g. 15m, 1h, 24h)"), nil
			}
			now := time.Now().UnixMilli()
			sc, err := s.store.UpsertSchedule(ctx, store.Schedule{
				ID:          "crn_" + uuid.NewString()[:8],
				Kind:        "cron",
				Name:        strings.TrimSpace(params.Name),
				Expr:        dur.String(),
				Prompt:      strings.TrimSpace(params.Prompt),
				SpaceID:     params.SpaceID,
				Enabled:     true,
				NextRunAtMs: now + dur.Milliseconds(),
			})
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(sc), nil
		},
	)
}

func (s *Service) newCronReadTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"cron_read",
		"List all scheduled routines and self-reminders.",
		func(ctx context.Context, _ emptyParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			list, err := s.store.ListSchedules(ctx)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(list), nil
		},
	)
}

type cronUpdateParams struct {
	ID      string  `json:"id" description:"Schedule ID."`
	Enabled *bool   `json:"enabled,omitempty" description:"Enable or disable the schedule."`
	Every   *string `json:"every,omitempty" description:"Updated interval duration."`
	Prompt  *string `json:"prompt,omitempty" description:"Updated prompt."`
}

func (s *Service) newCronUpdateTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"cron_update",
		"Update an existing scheduled routine.",
		func(ctx context.Context, params cronUpdateParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			sc, err := s.store.GetSchedule(ctx, params.ID)
			if err != nil || sc == nil {
				return fantasy.NewTextErrorResponse("schedule not found"), nil
			}
			if params.Enabled != nil {
				sc.Enabled = *params.Enabled
			}
			if params.Prompt != nil && strings.TrimSpace(*params.Prompt) != "" {
				sc.Prompt = strings.TrimSpace(*params.Prompt)
			}
			if params.Every != nil {
				dur, err := time.ParseDuration(strings.TrimSpace(*params.Every))
				if err != nil || dur < time.Minute {
					return fantasy.NewTextErrorResponse("every must be a valid Go duration >= 1m"), nil
				}
				sc.Expr = dur.String()
				sc.NextRunAtMs = time.Now().UnixMilli() + dur.Milliseconds()
			}
			updated, err := s.store.UpsertSchedule(ctx, *sc)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(updated), nil
		},
	)
}

type idOnlyParams struct {
	ID string `json:"id" description:"Target ID."`
}

func (s *Service) newCronDeleteTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"cron_delete",
		"Delete a scheduled routine or reminder.",
		func(ctx context.Context, params idOnlyParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if err := s.store.DeleteSchedule(ctx, params.ID); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(map[string]any{"deleted": params.ID}), nil
		},
	)
}

type selfReminderParams struct {
	Delay  string `json:"delay" description:"One-shot delay duration (e.g. 10m, 2h)."`
	Prompt string `json:"prompt" description:"What to check when the reminder fires."`
}

func (s *Service) newSelfReminderTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"self_reminder",
		"Schedule a single one-shot self-reminder for an agreed future check (never use for polling tasks).",
		func(ctx context.Context, params selfReminderParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			dur, err := time.ParseDuration(strings.TrimSpace(params.Delay))
			if err != nil || dur < 10*time.Second {
				return fantasy.NewTextErrorResponse("delay must be a valid duration >= 10s"), nil
			}
			now := time.Now().UnixMilli()
			sc, err := s.store.UpsertSchedule(ctx, store.Schedule{
				ID:          "rem_" + uuid.NewString()[:8],
				Kind:        "self_reminder",
				Name:        "self_reminder",
				Expr:        dur.String(),
				Prompt:      strings.TrimSpace(params.Prompt),
				Enabled:     true,
				NextRunAtMs: now + dur.Milliseconds(),
			})
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(sc), nil
		},
	)
}

// --- 8. Inbox & Peer-Bot Messaging Tools ---

// agentInboxMessage is the strictly sanitized inbox view exposed to the LLM agent.
// It intentionally omits all PGP verification metadata (trust_status, fingerprints,
// key labels, signatures) and exposes ONLY the system-decided boolean Suspicious flag.
type agentInboxMessage struct {
	ID          string               `json:"id"`
	Direction   store.InboxDirection `json:"direction"`
	Source      string               `json:"source"`
	Sender      string               `json:"sender"`
	SenderKind  store.InboxSenderKind `json:"sender_kind"`
	Recipient   string               `json:"recipient,omitempty"`
	ReplyToURL  string               `json:"reply_to_url,omitempty"`
	ThreadID    string               `json:"thread_id,omitempty"`
	Subject     string               `json:"subject"`
	Body        string               `json:"body"`
	Priority    store.InboxPriority  `json:"priority"`
	Status      store.InboxStatus    `json:"status"`
	SpaceID     string               `json:"space_id,omitempty"`
	Metadata    map[string]string    `json:"metadata,omitempty"`
	HandledNote string               `json:"handled_note,omitempty"`
	Suspicious  bool                 `json:"suspicious"`
	CreatedAtMs int64                `json:"created_at_ms"`
	ReadAtMs    int64                `json:"read_at_ms,omitempty"`
	UpdatedAtMs int64                `json:"updated_at_ms"`
}

func sanitizeInboxForAgent(m store.InboxMessage) agentInboxMessage {
	var cleanMeta map[string]string
	if len(m.Metadata) > 0 {
		for k, v := range m.Metadata {
			if isPGPInternalKey(k) {
				continue
			}
			if cleanMeta == nil {
				cleanMeta = make(map[string]string, len(m.Metadata))
			}
			cleanMeta[k] = v
		}
	}
	return agentInboxMessage{
		ID:          m.ID,
		Direction:   m.Direction,
		Source:      m.Source,
		Sender:      m.Sender,
		SenderKind:  m.SenderKind,
		Recipient:   m.Recipient,
		ReplyToURL:  m.ReplyToURL,
		ThreadID:    m.ThreadID,
		Subject:     m.Subject,
		Body:        m.Body,
		Priority:    m.Priority,
		Status:      m.Status,
		SpaceID:     m.SpaceID,
		Metadata:    cleanMeta,
		HandledNote: m.HandledNote,
		Suspicious:  m.Suspicious,
		CreatedAtMs: m.CreatedAtMs,
		ReadAtMs:    m.ReadAtMs,
		UpdatedAtMs: m.UpdatedAtMs,
	}
}

func sanitizeInboxListForAgent(items []store.InboxMessage) []agentInboxMessage {
	out := make([]agentInboxMessage, 0, len(items))
	for _, m := range items {
		out = append(out, sanitizeInboxForAgent(m))
	}
	return out
}

type inboxListParams struct {
	Status    string `json:"status,omitempty" description:"Filter by status: unread, read, actioned, archived."`
	Source    string `json:"source,omitempty" description:"Filter by source system (e.g. inmail, peer_bot, github)."`
	Direction string `json:"direction,omitempty" description:"Filter by direction: inbound or outbound."`
	ThreadID  string `json:"thread_id,omitempty" description:"Filter by thread_id."`
	Limit     int    `json:"limit,omitempty" description:"Maximum items to return (default 30)."`
}

func (s *Service) newInboxListTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"inbox_list",
		"List messages in Bot's inbox (inbound mail from external systems or peer Bots, and outbound peer mail).",
		func(ctx context.Context, params inboxListParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			limit := params.Limit
			if limit <= 0 || limit > 100 {
				limit = 30
			}
			items, err := s.store.ListInboxMessages(ctx, store.InboxListOptions{
				Direction: params.Direction,
				Source:    params.Source,
				Status:    params.Status,
				ThreadID:  params.ThreadID,
				Limit:     limit,
			})
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(sanitizeInboxListForAgent(items)), nil
		},
	)
}

func (s *Service) newInboxReadTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"inbox_read",
		"Read full details of one inbox message by ID and mark it read if currently unread.",
		func(ctx context.Context, params idOnlyParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			msg, err := s.store.GetInboxMessage(ctx, params.ID)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if msg == nil {
				return fantasy.NewTextErrorResponse("inbox message not found"), nil
			}
			if msg.Status == store.InboxStatusUnread {
				if updated, err := s.UpdateInbox(ctx, msg.ID, store.InboxStatusRead, nil, nil); err == nil {
					msg = &updated
				}
			}
			return jsonToolResponse(sanitizeInboxForAgent(*msg)), nil
		},
	)
}

type inboxUpdateParams struct {
	ID          string  `json:"id" description:"Inbox message ID."`
	Status      string  `json:"status" description:"New status: unread, read, actioned, or archived."`
	HandledNote *string `json:"handled_note,omitempty" description:"Brief note describing what action was taken."`
	SpaceID     *string `json:"space_id,omitempty" description:"Optional linked task space ID."`
}

func (s *Service) newInboxUpdateTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"inbox_update",
		"Update an inbox message's triage status (read, actioned, archived), resolution note, or linked space.",
		func(ctx context.Context, params inboxUpdateParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			updated, err := s.UpdateInbox(ctx, params.ID, store.InboxStatus(params.Status), params.HandledNote, params.SpaceID)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(sanitizeInboxForAgent(updated)), nil
		},
	)
}

type inboxSendPeerParams struct {
	Peer     string `json:"peer" description:"Configured peer Bot name (from inbox_peers) or direct http(s):// URL (e.g. reply_to_url)."`
	Subject  string `json:"subject" description:"Concise message subject."`
	Body     string `json:"body" description:"Message content in Markdown."`
	ThreadID string `json:"thread_id,omitempty" description:"Thread ID to keep a multi-turn Bot-to-Bot conversation grouped."`
	Priority string `json:"priority,omitempty" description:"low, normal (default), high, or urgent."`
	SpaceID  string `json:"space_id,omitempty" description:"Optional local space ID associated with this thread."`
}

func (s *Service) newInboxSendPeerTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"inbox_send_peer",
		"Send a message to another Crush Bot's inbox (by configured peer name or reply_to_url) and record an outbound copy in this Bot's inbox.",
		func(ctx context.Context, params inboxSendPeerParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			sent, err := s.SendPeerInbox(ctx, SendPeerInboxInput{
				Peer:     params.Peer,
				Subject:  params.Subject,
				Body:     params.Body,
				ThreadID: params.ThreadID,
				Priority: params.Priority,
				SpaceID:  params.SpaceID,
			})
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(sanitizeInboxForAgent(sent)), nil
		},
	)
}

func (s *Service) newInboxPeersTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"inbox_peers",
		"List configured peer Crush Bots that this Bot can message via inbox_send_peer.",
		func(_ context.Context, _ emptyParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return jsonToolResponse(s.ListPeers()), nil
		},
	)
}

// --- 9. ask_user, remember, and read-only helper task ---

type askUserParams struct {
	Question string   `json:"question" description:"Clear question requiring the user's decision or consent."`
	Options  []string `json:"options,omitempty" description:"Optional list of choices."`
}

func (s *Service) newAskUserTool(ts *turnToolState) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"ask_user",
		"Ask the user a blocking question when a decision or consent under <red_lines> is required.",
		func(ctx context.Context, params askUserParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if strings.TrimSpace(params.Question) == "" {
				return fantasy.NewTextErrorResponse("question is required"), nil
			}
			answer, err := s.askUserBlocking(ctx, ts.sessionID, params.Question, params.Options)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(map[string]any{"answer": answer}), nil
		},
	)
}

type rememberParams struct {
	Category string `json:"category,omitempty" description:"Memory category (e.g. 工作习惯与偏好)."`
	Content  string `json:"content" description:"Durable preference or habit to remember."`
	Example  string `json:"example,omitempty" description:"Optional brief example."`
}

func (s *Service) newRememberTool() fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"remember",
		"Record a durable user preference or working habit into Bot's isolated long-term MEMORY.md.",
		func(_ context.Context, params rememberParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if err := s.memory.Remember(params.Category, params.Content, params.Example); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return jsonToolResponse(map[string]any{"saved": true}), nil
		},
	)
}

type helperTaskParams struct {
	Role   string `json:"role" description:"Helper role: explore (fact lookup) or verifier (result check)."`
	Prompt string `json:"prompt" description:"Clear read-only investigation or verification instructions."`
}

func (s *Service) newHelperTaskTool(_ *turnToolState) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		"task",
		"Delegate a small-scope read-only fact check (explore) or verification (verifier) to a foreground helper sub-agent without creating a user-facing assignment card.",
		func(ctx context.Context, params helperTaskParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			role := strings.ToLower(strings.TrimSpace(params.Role))
			if role != "explore" && role != "verifier" {
				return fantasy.NewTextErrorResponse("role must be explore or verifier"), nil
			}
			if strings.TrimSpace(params.Prompt) == "" {
				return fantasy.NewTextErrorResponse("prompt is required"), nil
			}
			res, err := s.runReadOnlyHelper(ctx, role, params.Prompt)
			if err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return fantasy.NewTextResponse(res), nil
		},
	)
}

func jsonToolResponse(v any) fantasy.ToolResponse {
	raw, err := json.Marshal(v)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error())
	}
	return fantasy.NewTextResponse(string(raw))
}
