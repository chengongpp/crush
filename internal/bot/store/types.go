package store

// Role constants for canonical Bot main conversation messages.
const (
	RoleUser              = "user"
	RoleAssistant         = "assistant"
	RoleTool              = "tool"
	RoleCompactionSummary = "compaction_summary"
	RoleCustom            = "custom"
)

// CustomType constants matching Bunny's hidden canonical record types.
const (
	CustomTypeStateDelta     = "bot_state_delta"
	CustomTypeSegmentNote    = "bot_segment_note"
	CustomTypeWakeReasons    = "wake_reasons"
	CustomTypeRecallPointers = "bot_recall_pointers"
)

// UserKind classifies a user-role record for segment retention and message indexing.
type UserKind string

const (
	UserKindTyped         UserKind = "typed"
	UserKindQuestionnaire UserKind = "questionnaire"
	UserKindReport        UserKind = "report"
	UserKindSystem        UserKind = "system"
)

// MessageAttachment represents one attachment carried by a user message.
type MessageAttachment struct {
	AssetID  string `json:"asset_id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"` // "image" | "video" | "text" | "file"
	MimeType string `json:"mime_type,omitempty"`
	Path     string `json:"path,omitempty"`
	DataB64  string `json:"data_b64,omitempty"`
}

// MessagePart represents one typed content block in a canonical message.
type MessagePart struct {
	Type        string `json:"type"` // "text" | "thinking" | "tool_call" | "tool_result" | "image" | "video" | "file"
	Text        string `json:"text,omitempty"`
	ToolCallID  string `json:"tool_call_id,omitempty"`
	ToolName    string `json:"tool_name,omitempty"`
	ToolInput   string `json:"tool_input,omitempty"`
	ToolOutput  string `json:"tool_output,omitempty"`
	IsError     bool   `json:"is_error,omitempty"`
	AssetID     string `json:"asset_id,omitempty"`
	Name        string `json:"name,omitempty"`
	MimeType    string `json:"mime_type,omitempty"`
	DataB64     string `json:"data_b64,omitempty"`
	Placeholder bool   `json:"placeholder,omitempty"`
}

// Message is one canonical record in the Bot main conversation.
// Deactivated records (Active == false) remain in the database forever so
// conversation_search and conversation_read can retrieve original text across
// any number of segment compactions or manual resets.
type Message struct {
	ID          string              `json:"id"`
	SessionID   string              `json:"session_id"`
	SegmentID   string              `json:"segment_id"`
	TurnID      string              `json:"turn_id"`
	Seq         int64               `json:"seq"`
	Active      bool                `json:"active"`
	Role        string              `json:"role"`
	CustomType  string              `json:"custom_type,omitempty"`
	UserKind    UserKind            `json:"user_kind,omitempty"`
	Display     bool                `json:"display"`
	Parts       []MessagePart       `json:"parts"`
	Attachments []MessageAttachment `json:"attachments,omitempty"`
	VisibleText string              `json:"visible_text,omitempty"`
	SpaceID     string              `json:"space_id,omitempty"`
	TaskID      string              `json:"task_id,omitempty"`
	CreatedAtMs int64               `json:"created_at_ms"`
	UpdatedAtMs int64               `json:"updated_at_ms"`
}

// TextContent joins all text parts in the message.
func (m Message) TextContent() string {
	var out string
	for _, p := range m.Parts {
		if p.Type == "text" {
			if out != "" {
				out += "\n"
			}
			out += p.Text
		}
	}
	return out
}

// TaskSpace represents a workline ("事项") owned by the Bot coordinator.
type TaskSpace struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Color           string   `json:"color,omitempty"`
	Goal            string   `json:"goal"`
	Projects        []string `json:"projects"`
	ContextRevision string   `json:"context_revision"`
	CreatedAtMs     int64    `json:"created_at_ms"`
	UpdatedAtMs     int64    `json:"updated_at_ms"`
	LastActiveAtMs  int64    `json:"last_active_at_ms"`
}

// TaskStatus represents the lifecycle state of a delegated assignment task.
type TaskStatus string

const (
	TaskStatusQueued          TaskStatus = "queued"
	TaskStatusRunning         TaskStatus = "running"
	TaskStatusWaitingApproval TaskStatus = "waiting_approval"
	TaskStatusWaitingAnswer   TaskStatus = "waiting_answer"
	TaskStatusStopped         TaskStatus = "stopped"
	TaskStatusError           TaskStatus = "error"
	TaskStatusReviewing       TaskStatus = "reviewing"
	TaskStatusCompleted       TaskStatus = "completed"
	TaskStatusCancelled       TaskStatus = "cancelled"
	TaskStatusTakenOver       TaskStatus = "taken_over"
)

// IsOpen reports whether the assignment task is not yet closed.
func (s TaskStatus) IsOpen() bool {
	switch s {
	case TaskStatusCompleted, TaskStatusCancelled, TaskStatusTakenOver:
		return false
	default:
		return true
	}
}

// DoneWhenItem is either a plain-text criterion or a typed file check.
type DoneWhenItem struct {
	Text string   `json:"text,omitempty"`
	Kind string   `json:"kind,omitempty"` // "file_exists" | "contains" | "not_contains" | "heading"
	File string   `json:"file,omitempty"`
	All  []string `json:"all,omitempty"`
	Any  []string `json:"any,omitempty"`
}

// TaskAsset represents a deliverable or evidence artifact produced by a task.
type TaskAsset struct {
	Type string `json:"type"` // "file" | "link"
	Role string `json:"role"` // "deliverable" | "evidence"
	Src  string `json:"src"`
	Name string `json:"name,omitempty"`
}

// PendingStart stores deferred task start payload while waiting for a concurrency slot.
type PendingStart struct {
	Content     string              `json:"content"`
	Attachments []MessageAttachment `json:"attachments,omitempty"`
	QueuedAtMs  int64               `json:"queued_at_ms"`
}

// AssignmentTask is the authoritative record of one task delegated by the Bot coordinator.
type AssignmentTask struct {
	SessionID              string              `json:"session_id"`
	WorkspaceID            string              `json:"workspace_id"`
	WorkspaceDir           string              `json:"workspace_dir"`
	WorktreeDir            string              `json:"worktree_dir,omitempty"`
	WorktreeBranch         string              `json:"worktree_branch,omitempty"`
	SpaceID                string              `json:"space_id"`
	AssignerSessionID      string              `json:"assigner_session_id"`
	Title                  string              `json:"title"`
	Content                string              `json:"content"`
	DoneWhen               []DoneWhenItem      `json:"done_when,omitempty"`
	UserWords              string              `json:"user_words"`
	Attachments            []MessageAttachment `json:"attachments,omitempty"`
	Status                 TaskStatus          `json:"status"`
	StopBy                 string              `json:"stop_by,omitempty"`      // "user" | "coordinator" | ""
	CloseReason            string              `json:"close_reason,omitempty"` // "review_passed" | "re_reviewed" | "user_marked" | "user_round" | "cancelled" | "taken_over" | "stalled"
	CloseBy                string              `json:"close_by,omitempty"`     // "coordinator" | "user" | "system"
	SuccessorSessionID     string              `json:"successor_session_id,omitempty"`
	ReviewOfSessionID      string              `json:"review_of_session_id,omitempty"`
	ReviewTaskSessionID    string              `json:"review_task_session_id,omitempty"`
	VerdictStatus          string              `json:"verdict_status,omitempty"` // "" | "pending" | "ready" | "claimed" | "failed"
	VerdictRevision        int64               `json:"verdict_revision,omitempty"`
	VerdictClaimedRevision int64               `json:"verdict_claimed_revision,omitempty"`
	VerdictSummary         string              `json:"verdict_summary,omitempty"`
	Deliverables           []TaskAsset         `json:"deliverables,omitempty"`
	Evidence               []TaskAsset         `json:"evidence,omitempty"`
	Conclusion             string              `json:"conclusion,omitempty"`
	LastReply              string              `json:"last_reply,omitempty"`
	LastError              string              `json:"last_error,omitempty"`
	LastReportKey          string              `json:"last_report_key,omitempty"`
	PendingStart           *PendingStart       `json:"pending_start,omitempty"`
	StalledReason          string              `json:"stalled_reason,omitempty"`
	UserInitiatedRound     bool                `json:"user_initiated_round,omitempty"`
	ReviewStoppedByUser    bool                `json:"review_stopped_by_user,omitempty"`
	Revision               int64               `json:"revision"`
	CreatedAtMs            int64               `json:"created_at_ms"`
	UpdatedAtMs            int64               `json:"updated_at_ms"`
	ClosedAtMs             int64               `json:"closed_at_ms,omitempty"`
}

// WorkingStateKind is one of Bunny's four ledger entry kinds.
type WorkingStateKind string

const (
	LedgerKindCorrection   WorkingStateKind = "correction"
	LedgerKindConstraint   WorkingStateKind = "constraint"
	LedgerKindOpenQuestion WorkingStateKind = "open_question"
	LedgerKindContextGap   WorkingStateKind = "context_gap"
)

// WorkingStateStatus is the lifecycle state of a ledger entry.
type WorkingStateStatus string

const (
	LedgerStatusActive     WorkingStateStatus = "active"
	LedgerStatusSuperseded WorkingStateStatus = "superseded"
	LedgerStatusDone       WorkingStateStatus = "done"
)

// WorkingStateCloseReason explains why a ledger entry became done.
type WorkingStateCloseReason string

const (
	LedgerCloseDone      WorkingStateCloseReason = "done"
	LedgerCloseAnswered  WorkingStateCloseReason = "answered"
	LedgerCloseWithdrawn WorkingStateCloseReason = "withdrawn"
	LedgerCloseExpired   WorkingStateCloseReason = "expired"
)

// WorkingStateActor identifies who wrote or closed a ledger entry.
type WorkingStateActor string

const (
	LedgerActorFront     WorkingStateActor = "front"
	LedgerActorCompactor WorkingStateActor = "compactor"
	LedgerActorUser      WorkingStateActor = "user"
	LedgerActorSystem    WorkingStateActor = "system"
)

// WorkingStateEntry is one item in Bunny's working-state ledger ("账本" / "近期约定").
type WorkingStateEntry struct {
	ID              string                  `json:"id"`
	Kind            WorkingStateKind        `json:"kind"`
	Scope           string                  `json:"scope"` // "global" or "space:<id>"
	Text            string                  `json:"text"`
	Replaces        string                  `json:"replaces,omitempty"`
	ExpiresAtMs     int64                   `json:"expires_at_ms,omitempty"`
	Supersedes      string                  `json:"supersedes,omitempty"`
	Status          WorkingStateStatus      `json:"status"`
	CloseReason     WorkingStateCloseReason `json:"close_reason,omitempty"`
	CloseNote       string                  `json:"close_note,omitempty"`
	Inferred        bool                    `json:"inferred,omitempty"`
	UpdatedBy       WorkingStateActor       `json:"updated_by"`
	HandoffAtMs     int64                   `json:"handoff_at_ms,omitempty"`
	SourceMessageID string                  `json:"source_message_id,omitempty"`
	SourceAtMs      int64                   `json:"source_at_ms,omitempty"`
	CreatedAtMs     int64                   `json:"created_at_ms"`
	UpdatedAtMs     int64                   `json:"updated_at_ms"`
	ClosedAtMs      int64                   `json:"closed_at_ms,omitempty"`
}

// MediaDescription stores a compaction-generated description for an attachment asset.
type MediaDescription struct {
	SessionID   string `json:"session_id"`
	MessageID   string `json:"message_id"`
	AssetID     string `json:"asset_id"`
	Description string `json:"description"`
	Seen        bool   `json:"seen"`
	CreatedAtMs int64  `json:"created_at_ms"`
}

// Schedule represents a cron routine or one-shot self-reminder owned by the Bot.
type Schedule struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"` // "cron" | "self_reminder"
	Name        string `json:"name"`
	Expr        string `json:"expr,omitempty"` // duration or interval spec (e.g. "5m", "1h", "daily 09:00")
	Prompt      string `json:"prompt"`
	SpaceID     string `json:"space_id,omitempty"`
	Enabled     bool   `json:"enabled"`
	NextRunAtMs int64  `json:"next_run_at_ms"`
	LastRunAtMs int64  `json:"last_run_at_ms,omitempty"`
	CreatedAtMs int64  `json:"created_at_ms"`
	UpdatedAtMs int64  `json:"updated_at_ms"`
}

// ProjectEntry is a registered project workspace directory known to the Bot.
type ProjectEntry struct {
	WorkspaceDir   string `json:"workspace_dir"`
	Name           string `json:"name"`
	LastActiveAtMs int64  `json:"last_active_at_ms"`
}

// InboxDirection distinguishes inbound messages delivered to this Bot from
// outbound messages this Bot sent to peer Bots.
type InboxDirection string

const (
	InboxDirectionInbound  InboxDirection = "inbound"
	InboxDirectionOutbound InboxDirection = "outbound"
)

// InboxSenderKind identifies what kind of actor sent an inbox message.
type InboxSenderKind string

const (
	InboxSenderSystem InboxSenderKind = "system"
	InboxSenderBot    InboxSenderKind = "bot"
	InboxSenderHuman  InboxSenderKind = "human"
)

// InboxPriority ranks urgency of an inbox message.
type InboxPriority string

const (
	InboxPriorityLow    InboxPriority = "low"
	InboxPriorityNormal InboxPriority = "normal"
	InboxPriorityHigh   InboxPriority = "high"
	InboxPriorityUrgent InboxPriority = "urgent"
)

// InboxStatus tracks triage state of an inbox message.
type InboxStatus string

const (
	InboxStatusUnread   InboxStatus = "unread"
	InboxStatusRead     InboxStatus = "read"
	InboxStatusActioned InboxStatus = "actioned"
	InboxStatusArchived InboxStatus = "archived"
)

// InboxTrustStatus records the system-verified authenticity state of an inbox message.
// NOTE: This metadata is strictly for human auditing in CrushDroid/API and must NEVER
// be exposed to the LLM agent context (which only sees the boolean Suspicious flag).
type InboxTrustStatus string

const (
	InboxTrustTrusted   InboxTrustStatus = "trusted"   // inbound verified by an enabled trusted PGP key
	InboxTrustUnsigned  InboxTrustStatus = "unsigned"  // inbound without PGP signature (suspicious)
	InboxTrustUntrusted InboxTrustStatus = "untrusted" // inbound signed by unknown/disabled key (suspicious)
	InboxTrustInvalid   InboxTrustStatus = "invalid"   // inbound signature verification failed (suspicious)
	InboxTrustSigned    InboxTrustStatus = "signed"    // outbound signed by this Bot's own PGP key
)

// InboxMessage represents a persisted inbound or outbound mail item in Bot's inbox.
type InboxMessage struct {
	ID                  string            `json:"id"`
	DedupKey            string            `json:"dedup_key,omitempty"`
	Direction           InboxDirection    `json:"direction"`
	Source              string            `json:"source"`
	Sender              string            `json:"sender"`
	SenderKind          InboxSenderKind   `json:"sender_kind"`
	Recipient           string            `json:"recipient,omitempty"`
	ReplyToURL          string            `json:"reply_to_url,omitempty"`
	ThreadID            string            `json:"thread_id,omitempty"`
	Subject             string            `json:"subject"`
	Body                string            `json:"body"`
	Priority            InboxPriority     `json:"priority"`
	Status              InboxStatus       `json:"status"`
	SpaceID             string            `json:"space_id,omitempty"`
	Metadata            map[string]string `json:"metadata,omitempty"`
	WakeBot             bool              `json:"wake_bot"`
	HandledNote         string            `json:"handled_note,omitempty"`
	Suspicious          bool              `json:"suspicious"`
	TrustStatus         InboxTrustStatus  `json:"trust_status,omitempty"`
	VerifiedKeyLabel    string            `json:"verified_key_label,omitempty"`
	VerifiedFingerprint string            `json:"verified_fingerprint,omitempty"`
	CreatedAtMs         int64             `json:"created_at_ms"`
	ReadAtMs            int64             `json:"read_at_ms,omitempty"`
	UpdatedAtMs         int64             `json:"updated_at_ms"`
}

// PGPTrustedKey is a trusted sender's OpenPGP public key configured for this Bot's inbox.
type PGPTrustedKey struct {
	ID               string   `json:"id"`
	Label            string   `json:"label"`
	Fingerprint      string   `json:"fingerprint"`
	KeyID            string   `json:"key_id"`
	UserIDs          []string `json:"user_ids,omitempty"`
	ArmoredPublicKey string   `json:"armored_public_key"`
	Enabled          bool     `json:"enabled"`
	CreatedAtMs      int64    `json:"created_at_ms"`
	UpdatedAtMs      int64    `json:"updated_at_ms"`
}
