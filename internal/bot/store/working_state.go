package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// AddWorkingStateEntry inserts a new active entry into the working-state ledger
// and logs an append-only event.
func (s *Store) AddWorkingStateEntry(ctx context.Context, entry WorkingStateEntry) (WorkingStateEntry, error) {
	if err := validateWorkingStateEntry(entry); err != nil {
		return WorkingStateEntry{}, err
	}
	now := time.Now().UnixMilli()
	if entry.ID == "" {
		entry.ID = "ws_" + uuid.NewString()[:8]
	}
	if entry.Status == "" {
		entry.Status = LedgerStatusActive
	}
	if entry.CreatedAtMs == 0 {
		entry.CreatedAtMs = now
	}
	entry.UpdatedAtMs = now

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkingStateEntry{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := insertWorkingStateTx(ctx, tx, entry); err != nil {
		return WorkingStateEntry{}, err
	}
	if err := appendWorkingStateEventTx(ctx, tx, entry.ID, "add", string(entry.UpdatedBy), entry, now); err != nil {
		return WorkingStateEntry{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkingStateEntry{}, err
	}
	return entry, nil
}

// UpdateWorkingStateEntry supersedes an existing active entry with a new entry
// carrying the updated text (preserving audit lineage via `supersedes`, matching
// Bunny's working-state update semantics).
func (s *Store) UpdateWorkingStateEntry(ctx context.Context, targetID, newText string, actor WorkingStateActor, sourceMsgID string, sourceAtMs int64) (WorkingStateEntry, error) {
	newText = strings.TrimSpace(newText)
	if newText == "" {
		return WorkingStateEntry{}, errors.New("working state text is required")
	}
	now := time.Now().UnixMilli()

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkingStateEntry{}, err
	}
	defer func() { _ = tx.Rollback() }()

	old, err := getWorkingStateTx(ctx, tx, targetID)
	if err != nil {
		return WorkingStateEntry{}, err
	}
	if old == nil {
		return WorkingStateEntry{}, fmt.Errorf("working state entry %q not found", targetID)
	}
	if old.Status != LedgerStatusActive {
		return WorkingStateEntry{}, fmt.Errorf("working state entry %q is %s, not active", targetID, old.Status)
	}

	if _, err := tx.ExecContext(ctx, `
UPDATE bot_working_state_entries
SET status = ?, updated_by = ?, updated_at_ms = ?, closed_at_ms = ?
WHERE id = ?`, string(LedgerStatusSuperseded), string(actor), now, now, old.ID); err != nil {
		return WorkingStateEntry{}, err
	}

	replacement := WorkingStateEntry{
		ID:              "ws_" + uuid.NewString()[:8],
		Kind:            old.Kind,
		Scope:           old.Scope,
		Text:            newText,
		Replaces:        old.Replaces,
		ExpiresAtMs:     old.ExpiresAtMs,
		Supersedes:      old.ID,
		Status:          LedgerStatusActive,
		Inferred:        old.Inferred && actor == LedgerActorCompactor,
		UpdatedBy:       actor,
		SourceMessageID: sourceMsgID,
		SourceAtMs:      sourceAtMs,
		CreatedAtMs:     now,
		UpdatedAtMs:     now,
	}
	if err := insertWorkingStateTx(ctx, tx, replacement); err != nil {
		return WorkingStateEntry{}, err
	}
	if err := appendWorkingStateEventTx(ctx, tx, replacement.ID, "update", string(actor), replacement, now); err != nil {
		return WorkingStateEntry{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkingStateEntry{}, err
	}
	return replacement, nil
}

// CloseWorkingStateEntry marks an active entry as done with reason and note.
func (s *Store) CloseWorkingStateEntry(ctx context.Context, targetID string, reason WorkingStateCloseReason, note string, actor WorkingStateActor) (WorkingStateEntry, error) {
	if reason == "" {
		reason = LedgerCloseDone
	}
	now := time.Now().UnixMilli()

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkingStateEntry{}, err
	}
	defer func() { _ = tx.Rollback() }()

	entry, err := getWorkingStateTx(ctx, tx, targetID)
	if err != nil {
		return WorkingStateEntry{}, err
	}
	if entry == nil {
		return WorkingStateEntry{}, fmt.Errorf("working state entry %q not found", targetID)
	}
	if entry.Status != LedgerStatusActive {
		return *entry, nil
	}

	entry.Status = LedgerStatusDone
	entry.CloseReason = reason
	entry.CloseNote = strings.TrimSpace(note)
	entry.UpdatedBy = actor
	entry.UpdatedAtMs = now
	entry.ClosedAtMs = now

	if _, err := tx.ExecContext(ctx, `
UPDATE bot_working_state_entries
SET status = ?, close_reason = ?, close_note = ?, updated_by = ?, updated_at_ms = ?, closed_at_ms = ?
WHERE id = ?`,
		string(entry.Status), string(entry.CloseReason), entry.CloseNote,
		string(entry.UpdatedBy), entry.UpdatedAtMs, entry.ClosedAtMs, entry.ID,
	); err != nil {
		return WorkingStateEntry{}, err
	}
	if err := appendWorkingStateEventTx(ctx, tx, entry.ID, "close", string(actor), entry, now); err != nil {
		return WorkingStateEntry{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkingStateEntry{}, err
	}
	return *entry, nil
}

// ExpireWorkingStateEntries sweeps any active entries whose expires_at_ms <= nowMs
// into status=done, close_reason=expired, updated_by=system.
func (s *Store) ExpireWorkingStateEntries(ctx context.Context, nowMs int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx, `
UPDATE bot_working_state_entries
SET status = ?, close_reason = ?, updated_by = ?, updated_at_ms = ?, closed_at_ms = ?
WHERE status = ? AND expires_at_ms > 0 AND expires_at_ms <= ?`,
		string(LedgerStatusDone), string(LedgerCloseExpired), string(LedgerActorSystem),
		nowMs, nowMs, string(LedgerStatusActive), nowMs,
	)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// MarkWorkingStateInHandoff stamps handoff_at_ms on ledger entries that were
// rendered into a committed handoff header.
func (s *Store) MarkWorkingStateInHandoff(ctx context.Context, entryIDs []string, atMs int64) error {
	if len(entryIDs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, id := range entryIDs {
		if _, err := tx.ExecContext(ctx, `
UPDATE bot_working_state_entries SET handoff_at_ms = ? WHERE id = ?`, atMs, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListWorkingStateEntries returns all entries ordered by created_at_ms ASC.
func (s *Store) ListWorkingStateEntries(ctx context.Context) ([]WorkingStateEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, selectWorkingStateCols+` ORDER BY created_at_ms ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkingStateEntry
	for rows.Next() {
		e, err := scanWorkingStateRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ClearWorkingState removes all working-state entries and events (used during full bot reset).
func (s *Store) ClearWorkingState(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM bot_working_state_entries`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM bot_working_state_events`); err != nil {
		return err
	}
	return tx.Commit()
}

// CompactorLedgerOp represents one validated ledger delta operation produced by segment compaction.
type CompactorLedgerOp struct {
	Op              string // "add" | "update" | "close"
	Kind            WorkingStateKind
	Scope           string
	EntryID         string
	Text            string
	Replaces        string
	Reason          WorkingStateCloseReason
	Note            string
	SourceMessageID string
	SourceAtMs      int64
}

// ApplyCompactorDelta applies a batch of compaction-produced ledger operations
// atomically in a single SQLite transaction (Bunny commit order: external ledger
// durability BEFORE history replacement!). Invalid individual operations (such as
// updating a non-existent or already-closed ID) are skipped without aborting valid ones.
func (s *Store) ApplyCompactorDelta(ctx context.Context, ops []CompactorLedgerOp) (applied int, err error) {
	if len(ops) == 0 {
		return 0, nil
	}
	now := time.Now().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	for _, op := range ops {
		switch op.Op {
		case "add":
			entry := WorkingStateEntry{
				ID:              "ws_" + uuid.NewString()[:8],
				Kind:            op.Kind,
				Scope:           op.Scope,
				Text:            strings.TrimSpace(op.Text),
				Replaces:        strings.TrimSpace(op.Replaces),
				Status:          LedgerStatusActive,
				Inferred:        true,
				UpdatedBy:       LedgerActorCompactor,
				SourceMessageID: op.SourceMessageID,
				SourceAtMs:      op.SourceAtMs,
				CreatedAtMs:     now,
				UpdatedAtMs:     now,
			}
			if validateWorkingStateEntry(entry) != nil {
				continue
			}
			if err := insertWorkingStateTx(ctx, tx, entry); err != nil {
				return 0, err
			}
			if err := appendWorkingStateEventTx(ctx, tx, entry.ID, "add", string(LedgerActorCompactor), entry, now); err != nil {
				return 0, err
			}
			applied++

		case "update":
			old, err := getWorkingStateTx(ctx, tx, op.EntryID)
			if err != nil {
				return 0, err
			}
			if old == nil || old.Status != LedgerStatusActive || strings.TrimSpace(op.Text) == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
UPDATE bot_working_state_entries SET status = ?, updated_by = ?, updated_at_ms = ?, closed_at_ms = ? WHERE id = ?`,
				string(LedgerStatusSuperseded), string(LedgerActorCompactor), now, now, old.ID); err != nil {
				return 0, err
			}
			replacement := WorkingStateEntry{
				ID:              "ws_" + uuid.NewString()[:8],
				Kind:            old.Kind,
				Scope:           old.Scope,
				Text:            strings.TrimSpace(op.Text),
				Replaces:        old.Replaces,
				ExpiresAtMs:     old.ExpiresAtMs,
				Supersedes:      old.ID,
				Status:          LedgerStatusActive,
				Inferred:        true,
				UpdatedBy:       LedgerActorCompactor,
				SourceMessageID: op.SourceMessageID,
				SourceAtMs:      op.SourceAtMs,
				CreatedAtMs:     now,
				UpdatedAtMs:     now,
			}
			if err := insertWorkingStateTx(ctx, tx, replacement); err != nil {
				return 0, err
			}
			if err := appendWorkingStateEventTx(ctx, tx, replacement.ID, "update", string(LedgerActorCompactor), replacement, now); err != nil {
				return 0, err
			}
			applied++

		case "close":
			old, err := getWorkingStateTx(ctx, tx, op.EntryID)
			if err != nil {
				return 0, err
			}
			if old == nil || old.Status != LedgerStatusActive {
				continue
			}
			reason := op.Reason
			if reason == "" {
				reason = LedgerCloseDone
			}
			if _, err := tx.ExecContext(ctx, `
UPDATE bot_working_state_entries
SET status = ?, close_reason = ?, close_note = ?, updated_by = ?, updated_at_ms = ?, closed_at_ms = ?
WHERE id = ?`,
				string(LedgerStatusDone), string(reason), strings.TrimSpace(op.Note),
				string(LedgerActorCompactor), now, now, old.ID); err != nil {
				return 0, err
			}
			if err := appendWorkingStateEventTx(ctx, tx, old.ID, "close", string(LedgerActorCompactor), op, now); err != nil {
				return 0, err
			}
			applied++
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return applied, nil
}

func validateWorkingStateEntry(e WorkingStateEntry) error {
	if strings.TrimSpace(e.Text) == "" {
		return errors.New("working state text is required")
	}
	switch e.Kind {
	case LedgerKindCorrection, LedgerKindConstraint, LedgerKindOpenQuestion:
		if e.Scope != "global" {
			return fmt.Errorf("kind %q requires scope \"global\", got %q", e.Kind, e.Scope)
		}
	case LedgerKindContextGap:
		if !strings.HasPrefix(e.Scope, "space:") || len(e.Scope) <= len("space:") {
			return fmt.Errorf("kind %q requires scope \"space:<id>\", got %q", e.Kind, e.Scope)
		}
	default:
		return fmt.Errorf("unknown working state kind %q", e.Kind)
	}
	if e.Replaces != "" && e.Kind != LedgerKindCorrection {
		return errors.New("replaces is only allowed for correction entries")
	}
	return nil
}

const selectWorkingStateCols = `
SELECT id, kind, scope, text, replaces, expires_at_ms, supersedes, status,
       close_reason, close_note, inferred, updated_by, handoff_at_ms,
       source_message_id, source_at_ms, created_at_ms, updated_at_ms, closed_at_ms
FROM bot_working_state_entries`

func getWorkingStateTx(ctx context.Context, tx *sql.Tx, id string) (*WorkingStateEntry, error) {
	row := tx.QueryRowContext(ctx, selectWorkingStateCols+` WHERE id = ?`, id)
	e, err := scanWorkingStateRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

func insertWorkingStateTx(ctx context.Context, tx *sql.Tx, e WorkingStateEntry) error {
	_, err := tx.ExecContext(ctx, `
INSERT INTO bot_working_state_entries (
	id, kind, scope, text, replaces, expires_at_ms, supersedes, status,
	close_reason, close_note, inferred, updated_by, handoff_at_ms,
	source_message_id, source_at_ms, created_at_ms, updated_at_ms, closed_at_ms
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.ID, string(e.Kind), e.Scope, e.Text, e.Replaces, e.ExpiresAtMs, e.Supersedes,
		string(e.Status), string(e.CloseReason), e.CloseNote, boolToInt(e.Inferred),
		string(e.UpdatedBy), e.HandoffAtMs, e.SourceMessageID, e.SourceAtMs,
		e.CreatedAtMs, e.UpdatedAtMs, e.ClosedAtMs,
	)
	return err
}

func appendWorkingStateEventTx(ctx context.Context, tx *sql.Tx, entryID, op, actor string, payload any, atMs int64) error {
	raw, _ := json.Marshal(payload)
	_, err := tx.ExecContext(ctx, `
INSERT INTO bot_working_state_events (entry_id, op, actor, payload_json, created_at_ms)
VALUES (?, ?, ?, ?, ?)`, entryID, op, actor, string(raw), atMs)
	return err
}

func scanWorkingStateRow(row rowScanner) (WorkingStateEntry, error) {
	var e WorkingStateEntry
	var kind, status, closeReason, updatedBy string
	var inferredInt int
	err := row.Scan(
		&e.ID, &kind, &e.Scope, &e.Text, &e.Replaces, &e.ExpiresAtMs, &e.Supersedes,
		&status, &closeReason, &e.CloseNote, &inferredInt, &updatedBy, &e.HandoffAtMs,
		&e.SourceMessageID, &e.SourceAtMs, &e.CreatedAtMs, &e.UpdatedAtMs, &e.ClosedAtMs,
	)
	if err != nil {
		return WorkingStateEntry{}, err
	}
	e.Kind = WorkingStateKind(kind)
	e.Status = WorkingStateStatus(status)
	e.CloseReason = WorkingStateCloseReason(closeReason)
	e.UpdatedBy = WorkingStateActor(updatedBy)
	e.Inferred = inferredInt != 0
	return e, nil
}
