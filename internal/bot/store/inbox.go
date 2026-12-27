package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// InboxListOptions filters Bot inbox queries.
type InboxListOptions struct {
	Direction string // "inbound" | "outbound" | ""
	Source    string
	Status    string // "unread" | "read" | "actioned" | "archived" | ""
	ThreadID  string
	Limit     int
}

// CreateInboxMessage inserts a new inbox message. If dedup_key is non-empty and
// an entry with the same (source, dedup_key) already exists, it returns the
// existing record with created=false (idempotent webhook delivery).
func (s *Store) CreateInboxMessage(ctx context.Context, msg InboxMessage) (InboxMessage, bool, error) {
	now := time.Now().UnixMilli()
	if msg.Direction == "" {
		msg.Direction = InboxDirectionInbound
	}
	if msg.SenderKind == "" {
		msg.SenderKind = InboxSenderSystem
	}
	if msg.Priority == "" {
		msg.Priority = InboxPriorityNormal
	}
	if msg.Status == "" {
		if msg.Direction == InboxDirectionOutbound {
			msg.Status = InboxStatusActioned
		} else {
			msg.Status = InboxStatusUnread
		}
	}
	if msg.CreatedAtMs == 0 {
		msg.CreatedAtMs = now
	}
	msg.UpdatedAtMs = now

	metaBytes := []byte("{}")
	if len(msg.Metadata) > 0 {
		if b, err := json.Marshal(msg.Metadata); err == nil {
			metaBytes = b
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if msg.DedupKey != "" {
		row := s.db.QueryRowContext(ctx, `
SELECT id, dedup_key, direction, source, sender, sender_kind, recipient,
       reply_to_url, thread_id, subject, body, priority, status, space_id,
       metadata_json, wake_bot, handled_note, suspicious, trust_status,
       verified_key_label, verified_fingerprint, created_at_ms, read_at_ms, updated_at_ms
FROM bot_inbox_messages
WHERE source = ? AND dedup_key = ?`, msg.Source, msg.DedupKey)
		existing, err := scanInboxRow(row)
		if err == nil {
			return existing, false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return InboxMessage{}, false, err
		}
	}

	_, err := s.db.ExecContext(ctx, `
INSERT INTO bot_inbox_messages (
	id, dedup_key, direction, source, sender, sender_kind, recipient,
	reply_to_url, thread_id, subject, body, priority, status, space_id,
	metadata_json, wake_bot, handled_note, suspicious, trust_status,
	verified_key_label, verified_fingerprint, created_at_ms, read_at_ms, updated_at_ms
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.DedupKey, string(msg.Direction), msg.Source, msg.Sender,
		string(msg.SenderKind), msg.Recipient, msg.ReplyToURL, msg.ThreadID,
		msg.Subject, msg.Body, string(msg.Priority), string(msg.Status),
		msg.SpaceID, string(metaBytes), boolToInt(msg.WakeBot),
		msg.HandledNote, boolToInt(msg.Suspicious), string(msg.TrustStatus),
		msg.VerifiedKeyLabel, msg.VerifiedFingerprint,
		msg.CreatedAtMs, msg.ReadAtMs, msg.UpdatedAtMs,
	)
	if err != nil {
		return InboxMessage{}, false, err
	}
	return msg, true, nil
}

// GetInboxMessage returns one inbox message by ID, or (nil, nil) if not found.
func (s *Store) GetInboxMessage(ctx context.Context, id string) (*InboxMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRowContext(ctx, `
SELECT id, dedup_key, direction, source, sender, sender_kind, recipient,
       reply_to_url, thread_id, subject, body, priority, status, space_id,
       metadata_json, wake_bot, handled_note, suspicious, trust_status,
       verified_key_label, verified_fingerprint, created_at_ms, read_at_ms, updated_at_ms
FROM bot_inbox_messages
WHERE id = ?`, id)
	msg, err := scanInboxRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &msg, nil
}

// ListInboxMessages returns inbox messages matching opts ordered newest first.
func (s *Store) ListInboxMessages(ctx context.Context, opts InboxListOptions) ([]InboxMessage, error) {
	if opts.Limit <= 0 {
		opts.Limit = 100
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var conds []string
	var args []any
	if opts.Direction != "" {
		conds = append(conds, "direction = ?")
		args = append(args, opts.Direction)
	}
	if opts.Source != "" {
		conds = append(conds, "source = ?")
		args = append(args, opts.Source)
	}
	if opts.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, opts.Status)
	}
	if opts.ThreadID != "" {
		conds = append(conds, "thread_id = ?")
		args = append(args, opts.ThreadID)
	}

	query := `
SELECT id, dedup_key, direction, source, sender, sender_kind, recipient,
       reply_to_url, thread_id, subject, body, priority, status, space_id,
       metadata_json, wake_bot, handled_note, suspicious, trust_status,
       verified_key_label, verified_fingerprint, created_at_ms, read_at_ms, updated_at_ms
FROM bot_inbox_messages`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY created_at_ms DESC LIMIT ?"
	args = append(args, opts.Limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []InboxMessage
	for rows.Next() {
		msg, err := scanInboxRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, rows.Err()
}

// UpdateInboxMessage updates status, handled_note, and/or space_id on an inbox item.
func (s *Store) UpdateInboxMessage(ctx context.Context, id string, status InboxStatus, handledNote *string, spaceID *string) (InboxMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	row := s.db.QueryRowContext(ctx, `
SELECT id, dedup_key, direction, source, sender, sender_kind, recipient,
       reply_to_url, thread_id, subject, body, priority, status, space_id,
       metadata_json, wake_bot, handled_note, suspicious, trust_status,
       verified_key_label, verified_fingerprint, created_at_ms, read_at_ms, updated_at_ms
FROM bot_inbox_messages
WHERE id = ?`, id)
	msg, err := scanInboxRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return InboxMessage{}, sql.ErrNoRows
	}
	if err != nil {
		return InboxMessage{}, err
	}

	now := time.Now().UnixMilli()
	if status != "" {
		msg.Status = status
		if status != InboxStatusUnread && msg.ReadAtMs == 0 {
			msg.ReadAtMs = now
		}
		if status == InboxStatusUnread {
			msg.ReadAtMs = 0
		}
	}
	if handledNote != nil {
		msg.HandledNote = strings.TrimSpace(*handledNote)
	}
	if spaceID != nil {
		msg.SpaceID = strings.TrimSpace(*spaceID)
	}
	msg.UpdatedAtMs = now

	_, err = s.db.ExecContext(ctx, `
UPDATE bot_inbox_messages
SET status = ?, handled_note = ?, space_id = ?, read_at_ms = ?, updated_at_ms = ?
WHERE id = ?`,
		string(msg.Status), msg.HandledNote, msg.SpaceID, msg.ReadAtMs, msg.UpdatedAtMs, msg.ID,
	)
	if err != nil {
		return InboxMessage{}, err
	}
	return msg, nil
}

// DeleteInboxMessage permanently removes an inbox message by ID.
func (s *Store) DeleteInboxMessage(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.ExecContext(ctx, `DELETE FROM bot_inbox_messages WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// CountUnreadInbox returns the number of unread inbound inbox messages.
func (s *Store) CountUnreadInbox(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	err := s.db.QueryRowContext(
		ctx,
		`SELECT COUNT(1) FROM bot_inbox_messages WHERE direction = 'inbound' AND status = 'unread'`,
	).Scan(&n)
	return n, err
}

func scanInboxRow(row rowScanner) (InboxMessage, error) {
	var msg InboxMessage
	var direction, senderKind, priority, status, metaJSON, trustStatus string
	var wakeInt, suspiciousInt int
	err := row.Scan(
		&msg.ID, &msg.DedupKey, &direction, &msg.Source, &msg.Sender,
		&senderKind, &msg.Recipient, &msg.ReplyToURL, &msg.ThreadID,
		&msg.Subject, &msg.Body, &priority, &status, &msg.SpaceID,
		&metaJSON, &wakeInt, &msg.HandledNote, &suspiciousInt, &trustStatus,
		&msg.VerifiedKeyLabel, &msg.VerifiedFingerprint, &msg.CreatedAtMs,
		&msg.ReadAtMs, &msg.UpdatedAtMs,
	)
	if err != nil {
		return InboxMessage{}, err
	}
	msg.Direction = InboxDirection(direction)
	msg.SenderKind = InboxSenderKind(senderKind)
	msg.Priority = InboxPriority(priority)
	msg.Status = InboxStatus(status)
	msg.WakeBot = wakeInt != 0
	msg.Suspicious = suspiciousInt != 0
	msg.TrustStatus = InboxTrustStatus(trustStatus)
	if metaJSON != "" && metaJSON != "{}" {
		_ = json.Unmarshal([]byte(metaJSON), &msg.Metadata)
	}
	return msg, nil
}
