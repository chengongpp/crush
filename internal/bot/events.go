package bot

import (
	"github.com/charmbracelet/crush/internal/bot/store"
)

// EventType identifies a Bot coordinator lifecycle event delivered over SSE.
type EventType string

const (
	EventTurnStart        EventType = "turn_start"
	EventTurnFinish       EventType = "turn_finish"
	EventUserBubble       EventType = "user_bubble"
	EventStepUpdate       EventType = "step_update"
	EventTaskUpdate       EventType = "task_update"
	EventAskUser          EventType = "ask_user"
	EventCompaction       EventType = "compaction"
	EventEmergencyRebuild EventType = "emergency_rebuild"
	EventContextReset     EventType = "context_reset"
	EventSpaceUpdate      EventType = "space_update"
	EventLedgerUpdate     EventType = "ledger_update"
	EventInboxUpdate      EventType = "inbox_update"
)

// Event is emitted on the Bot service event broker for SSE clients and UIs.
type Event struct {
	Type        EventType `json:"type"`
	SessionID   string    `json:"session_id,omitempty"`
	TurnID      string    `json:"turn_id,omitempty"`
	MessageID   string    `json:"message_id,omitempty"`
	TimestampMs int64     `json:"timestamp_ms"`

	// EventUserBubble fields (from send_to_user).
	Bubbles       []string `json:"bubbles,omitempty"`
	QuoteQuestion string   `json:"quote_question,omitempty"`
	EndTurn       bool     `json:"end_turn,omitempty"`

	// EventStepUpdate fields (assistant thinking, tool calls, and tool results).
	Parts []store.MessagePart `json:"parts,omitempty"`

	// EventTurnStart / EventTurnFinish fields.
	WakeReasons []string `json:"wake_reasons,omitempty"`
	Silent      bool     `json:"silent,omitempty"`
	Status      string   `json:"status,omitempty"` // "completed" | "error" | "cancelled"
	Error       string   `json:"error,omitempty"`

	// EventTaskUpdate fields.
	Task *store.AssignmentTask `json:"task,omitempty"`

	// EventAskUser fields.
	Question *PendingQuestion `json:"question,omitempty"`

	// EventInboxUpdate fields.
	Inbox *store.InboxMessage `json:"inbox,omitempty"`

	// EventCompaction / EventEmergencyRebuild / EventContextReset fields.
	SegmentID    string `json:"segment_id,omitempty"`
	TokensBefore int    `json:"tokens_before,omitempty"`
	TokensAfter  int    `json:"tokens_after,omitempty"`
	Level        string `json:"level,omitempty"`
	Detail       string `json:"detail,omitempty"`
}

// PendingQuestion represents a blocking `ask_user` prompt awaiting user response.
type PendingQuestion struct {
	ID        string   `json:"id"`
	SessionID string   `json:"session_id"`
	TaskID    string   `json:"task_id,omitempty"`
	Question  string   `json:"question"`
	Options   []string `json:"options,omitempty"`
	CreatedMs int64    `json:"created_at_ms"`
}
