package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// AppendMessage inserts a canonical message into bot_messages and indexes its
// visible text for conversation_search and recall precheck.
func (s *Store) AppendMessage(ctx context.Context, msg Message) (Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if msg.Seq == 0 {
		var maxSeq sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(seq) FROM bot_messages WHERE session_id = ?`, msg.SessionID).Scan(&maxSeq); err != nil {
			return Message{}, err
		}
		msg.Seq = maxSeq.Int64 + 1
	}
	if err := insertMessageTx(ctx, tx, msg); err != nil {
		return Message{}, err
	}
	if err := indexMessageTx(ctx, tx, msg); err != nil {
		return Message{}, err
	}
	if err := tx.Commit(); err != nil {
		return Message{}, err
	}
	return msg, nil
}

func insertMessageTx(ctx context.Context, tx *sql.Tx, msg Message) error {
	partsJSON, err := json.Marshal(msg.Parts)
	if err != nil {
		return err
	}
	attachJSON, err := json.Marshal(msg.Attachments)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO bot_messages (
	id, session_id, segment_id, turn_id, seq, active, role, custom_type,
	user_kind, display, parts_json, attachments_json, visible_text,
	space_id, task_id, created_at_ms, updated_at_ms
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.SessionID, msg.SegmentID, msg.TurnID, msg.Seq,
		boolToInt(msg.Active), msg.Role, msg.CustomType, string(msg.UserKind),
		boolToInt(msg.Display), string(partsJSON), string(attachJSON),
		msg.VisibleText, msg.SpaceID, msg.TaskID, msg.CreatedAtMs, msg.UpdatedAtMs,
	)
	return err
}

// ReplaceActiveSegment atomically deactivates all currently active records in
// sessionID (preserving them forever in bot_messages for conversation_search
// and conversation_read) and writes the rebuilt replacement records as active
// under newSegmentID.
//
// For records referencing a source record that is kept verbatim (SourceID != ""),
// the original record is reactivated with the new segment_id and sequence so its
// message ID and identity stay preserved; new host records (handoff header,
// segment notes, previews) are inserted fresh.
func (s *Store) ReplaceActiveSegment(ctx context.Context, sessionID, newSegmentID string, replacement []SegmentReplacement) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `UPDATE bot_messages SET active = 0 WHERE session_id = ? AND active = 1`, sessionID); err != nil {
		return err
	}

	var maxSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(seq) FROM bot_messages WHERE session_id = ?`, sessionID).Scan(&maxSeq); err != nil {
		return err
	}
	nextSeq := maxSeq.Int64

	for _, item := range replacement {
		nextSeq++
		if item.SourceID != "" {
			res, err := tx.ExecContext(
				ctx,
				`UPDATE bot_messages SET active = 1, segment_id = ?, seq = ? WHERE id = ? AND session_id = ?`,
				newSegmentID, nextSeq, item.SourceID, sessionID,
			)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			if n > 0 {
				continue
			}
		}
		msg := item.Message
		msg.SessionID = sessionID
		msg.SegmentID = newSegmentID
		msg.Seq = nextSeq
		msg.Active = true
		if err := insertMessageTx(ctx, tx, msg); err != nil {
			return err
		}
		if err := indexMessageTx(ctx, tx, msg); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// SegmentReplacement describes one entry in a rebuilt active segment.
type SegmentReplacement struct {
	// SourceID is non-empty when an existing canonical record is retained verbatim.
	SourceID string
	// Message is used when inserting a newly created record (handoff header, note, preview).
	Message Message
}

// ListActiveSegment returns all active records for sessionID ordered by seq ASC.
func (s *Store) ListActiveSegment(ctx context.Context, sessionID string) ([]Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
SELECT id, session_id, segment_id, turn_id, seq, active, role, custom_type,
       user_kind, display, parts_json, attachments_json, visible_text,
       space_id, task_id, created_at_ms, updated_at_ms
FROM bot_messages
WHERE session_id = ? AND active = 1
ORDER BY seq ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// ListDisplayMessages returns all user-visible messages across all segments
// (including archived segments) ordered chronologically.
func (s *Store) ListDisplayMessages(ctx context.Context, sessionID string, limit int) ([]Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, session_id, segment_id, turn_id, seq, active, role, custom_type,
       user_kind, display, parts_json, attachments_json, visible_text,
       space_id, task_id, created_at_ms, updated_at_ms
FROM bot_messages
WHERE session_id = ? AND display = 1
ORDER BY created_at_ms ASC, seq ASC
LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// ListConversationMessages returns the most recent user-visible messages along
// with assistant thinking/tool_call steps and tool_result records across all
// segments in chronological order (excluding internal state/handoff records).
func (s *Store) ListConversationMessages(ctx context.Context, sessionID string, limit int) ([]Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		limit = 300
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, session_id, segment_id, turn_id, seq, active, role, custom_type,
       user_kind, display, parts_json, attachments_json, visible_text,
       space_id, task_id, created_at_ms, updated_at_ms
FROM bot_messages
WHERE session_id = ?
  AND (
    display = 1
    OR role IN ('assistant', 'tool')
  )
ORDER BY created_at_ms DESC, seq DESC
LIMIT ?`, sessionID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	msgs, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, nil
}

// GetMessage returns a single message by ID across all segments.
func (s *Store) GetMessage(ctx context.Context, sessionID, messageID string) (*Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRowContext(ctx, `
SELECT id, session_id, segment_id, turn_id, seq, active, role, custom_type,
       user_kind, display, parts_json, attachments_json, visible_text,
       space_id, task_id, created_at_ms, updated_at_ms
FROM bot_messages
WHERE session_id = ? AND id = ?`, sessionID, messageID)
	msg, err := scanMessageRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &msg, nil
}

// ReadMessagesAround fetches messageID plus up to `around` (0..3) neighboring
// display messages before and after it in chronological order.
func (s *Store) ReadMessagesAround(ctx context.Context, sessionID, messageID string, around int) ([]Message, error) {
	if around < 0 {
		around = 0
	}
	if around > 3 {
		around = 3
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var targetCreated int64
	var targetSeq int64
	err := s.db.QueryRowContext(
		ctx,
		`SELECT created_at_ms, seq FROM bot_messages WHERE session_id = ? AND id = ?`,
		sessionID, messageID,
	).Scan(&targetCreated, &targetSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var before []Message
	if around > 0 {
		rows, err := s.db.QueryContext(ctx, `
SELECT id, session_id, segment_id, turn_id, seq, active, role, custom_type,
       user_kind, display, parts_json, attachments_json, visible_text,
       space_id, task_id, created_at_ms, updated_at_ms
FROM bot_messages
WHERE session_id = ? AND display = 1 AND (created_at_ms < ? OR (created_at_ms = ? AND seq < ?))
ORDER BY created_at_ms DESC, seq DESC
LIMIT ?`, sessionID, targetCreated, targetCreated, targetSeq, around)
		if err != nil {
			return nil, err
		}
		before, err = scanMessages(rows)
		rows.Close()
		if err != nil {
			return nil, err
		}
		// Reverse before so it's chronological.
		for i, j := 0, len(before)-1; i < j; i, j = i+1, j-1 {
			before[i], before[j] = before[j], before[i]
		}
	}

	row := s.db.QueryRowContext(ctx, `
SELECT id, session_id, segment_id, turn_id, seq, active, role, custom_type,
       user_kind, display, parts_json, attachments_json, visible_text,
       space_id, task_id, created_at_ms, updated_at_ms
FROM bot_messages
WHERE session_id = ? AND id = ?`, sessionID, messageID)
	target, err := scanMessageRow(row)
	if err != nil {
		return nil, err
	}

	var after []Message
	if around > 0 {
		rows, err := s.db.QueryContext(ctx, `
SELECT id, session_id, segment_id, turn_id, seq, active, role, custom_type,
       user_kind, display, parts_json, attachments_json, visible_text,
       space_id, task_id, created_at_ms, updated_at_ms
FROM bot_messages
WHERE session_id = ? AND display = 1 AND (created_at_ms > ? OR (created_at_ms = ? AND seq > ?))
ORDER BY created_at_ms ASC, seq ASC
LIMIT ?`, sessionID, targetCreated, targetCreated, targetSeq, around)
		if err != nil {
			return nil, err
		}
		after, err = scanMessages(rows)
		rows.Close()
		if err != nil {
			return nil, err
		}
	}

	out := make([]Message, 0, len(before)+1+len(after))
	out = append(out, before...)
	out = append(out, target)
	out = append(out, after...)
	return out, nil
}

// TermMatch is a single indexed message matched by a search term.
type TermMatch struct {
	MessageID   string
	Body        string
	Role        string
	SpaceID     string
	TaskID      string
	CreatedAtMs int64
}

// FindTermMessages finds messages containing a normalized search term
// (case-insensitive ASCII word or CJK bigram), optionally restricted to
// messages strictly older than beforeMs.
func (s *Store) FindTermMessages(ctx context.Context, sessionID, term string, beforeMs int64, limit int) ([]TermMatch, error) {
	if limit <= 0 {
		limit = 20
	}
	norm := strings.ToLower(strings.TrimSpace(term))
	if norm == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var rows *sql.Rows
	var err error
	if beforeMs > 0 {
		rows, err = s.db.QueryContext(ctx, `
SELECT m.id, m.visible_text, m.role, m.space_id, m.task_id, m.created_at_ms
FROM bot_search_terms t
JOIN bot_messages m ON m.id = t.message_id AND m.session_id = t.session_id
WHERE t.session_id = ? AND t.term = ? AND t.created_at_ms < ?
ORDER BY t.created_at_ms DESC
LIMIT ?`, sessionID, norm, beforeMs, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
SELECT m.id, m.visible_text, m.role, m.space_id, m.task_id, m.created_at_ms
FROM bot_search_terms t
JOIN bot_messages m ON m.id = t.message_id AND m.session_id = t.session_id
WHERE t.session_id = ? AND t.term = ?
ORDER BY t.created_at_ms DESC
LIMIT ?`, sessionID, norm, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []TermMatch
	for rows.Next() {
		var m TermMatch
		if err := rows.Scan(&m.MessageID, &m.Body, &m.Role, &m.SpaceID, &m.TaskID, &m.CreatedAtMs); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// EarliestMessageTime returns the minimum created_at_ms among messageIDs (0 if none found).
func (s *Store) EarliestMessageTime(ctx context.Context, sessionID string, messageIDs []string) (int64, error) {
	if len(messageIDs) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var minTs int64
	for _, id := range messageIDs {
		var ts int64
		err := s.db.QueryRowContext(ctx, `SELECT created_at_ms FROM bot_messages WHERE session_id = ? AND id = ?`, sessionID, id).Scan(&ts)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if minTs == 0 || ts < minTs {
			minTs = ts
		}
	}
	return minTs, nil
}

// SearchOptions filters full-text search across a Bot main conversation.
type SearchOptions struct {
	SessionID         string
	Query             string
	SinceMs           int64
	UntilMs           int64
	SpaceID           string
	TaskID            string
	Role              string // "user" | "assistant" | "report" | ""
	ExcludeMessageIDs map[string]struct{}
	Limit             int
	Offset            int
}

// SearchMessages searches indexed visible messages across all segments.
// Supports space-separated AND terms and "OR" disjunctions, with relaxed
// fallback if strict AND returns 0 results.
func (s *Store) SearchMessages(ctx context.Context, opts SearchOptions) ([]TermMatch, error) {
	if opts.Limit <= 0 {
		opts.Limit = 20
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var conds []string
	var args []any
	conds = append(conds, "session_id = ?", "display = 1", "visible_text != ''")
	args = append(args, opts.SessionID)
	if opts.SinceMs > 0 {
		conds = append(conds, "created_at_ms >= ?")
		args = append(args, opts.SinceMs)
	}
	if opts.UntilMs > 0 {
		conds = append(conds, "created_at_ms <= ?")
		args = append(args, opts.UntilMs)
	}
	if opts.SpaceID != "" {
		conds = append(conds, "space_id = ?")
		args = append(args, opts.SpaceID)
	}
	if opts.TaskID != "" {
		conds = append(conds, "task_id = ?")
		args = append(args, opts.TaskID)
	}
	if opts.Role != "" {
		switch opts.Role {
		case "report":
			conds = append(conds, "user_kind = 'report'")
		default:
			conds = append(conds, "role = ?")
			args = append(args, opts.Role)
		}
	}

	query := fmt.Sprintf(`
SELECT id, visible_text, role, space_id, task_id, created_at_ms
FROM bot_messages
WHERE %s
ORDER BY created_at_ms DESC, seq DESC`, strings.Join(conds, " AND "))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	all, err := scanTermMatches(rows)
	if err != nil {
		return nil, err
	}

	// Filter excluded IDs.
	filtered := make([]TermMatch, 0, len(all))
	for _, m := range all {
		if _, skip := opts.ExcludeMessageIDs[m.MessageID]; skip {
			continue
		}
		filtered = append(filtered, m)
	}

	q := strings.TrimSpace(opts.Query)
	if q == "" {
		return paginateMatches(filtered, opts.Offset, opts.Limit), nil
	}

	groups := splitORGroups(q)
	strict := matchGroups(filtered, groups, true)
	if len(strict) == 0 && len(groups) == 1 && len(groups[0]) > 1 {
		// Relaxed fallback: match any term when strict AND returns nothing.
		strict = matchGroups(filtered, groups, false)
	}
	return paginateMatches(strict, opts.Offset, opts.Limit), nil
}

func splitORGroups(q string) [][]string {
	rawGroups := strings.Split(q, " OR ")
	var groups [][]string
	for _, g := range rawGroups {
		fields := strings.Fields(strings.ToLower(strings.TrimSpace(g)))
		if len(fields) > 0 {
			groups = append(groups, fields)
		}
	}
	return groups
}

func matchGroups(items []TermMatch, groups [][]string, requireAll bool) []TermMatch {
	var out []TermMatch
	for _, item := range items {
		lower := strings.ToLower(item.Body)
		matched := false
		for _, terms := range groups {
			if requireAll {
				allOK := true
				for _, t := range terms {
					if !strings.Contains(lower, t) {
						allOK = false
						break
					}
				}
				if allOK {
					matched = true
					break
				}
			} else {
				for _, t := range terms {
					if strings.Contains(lower, t) {
						matched = true
						break
					}
				}
				if matched {
					break
				}
			}
		}
		if matched {
			out = append(out, item)
		}
	}
	return out
}

func paginateMatches(items []TermMatch, offset, limit int) []TermMatch {
	if offset >= len(items) {
		return nil
	}
	end := min(offset+limit, len(items))
	return items[offset:end]
}

// SaveMediaDescriptions persists compaction-generated media descriptions and
// indexes them into bot_search_terms under their originating message.
func (s *Store) SaveMediaDescriptions(ctx context.Context, items []MediaDescription) error {
	if len(items) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, item := range items {
		_, err := tx.ExecContext(ctx, `
INSERT INTO bot_media_descriptions (session_id, message_id, asset_id, description, seen, created_at_ms)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(session_id, message_id, asset_id) DO UPDATE SET
	description = excluded.description,
	seen = excluded.seen`,
			item.SessionID, item.MessageID, item.AssetID, item.Description, boolToInt(item.Seen), item.CreatedAtMs,
		)
		if err != nil {
			return err
		}
		for _, term := range ExtractIndexTerms(item.Description) {
			_, _ = tx.ExecContext(
				ctx,
				`INSERT OR IGNORE INTO bot_search_terms (session_id, message_id, term, created_at_ms) VALUES (?, ?, ?, ?)`,
				item.SessionID, item.MessageID, term, item.CreatedAtMs,
			)
		}
	}
	return tx.Commit()
}

// ListMediaDescriptions returns assetID -> description for a session.
func (s *Store) ListMediaDescriptions(ctx context.Context, sessionID string) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
SELECT asset_id, description FROM bot_media_descriptions WHERE session_id = ?`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var id, desc string
		if err := rows.Scan(&id, &desc); err != nil {
			return nil, err
		}
		out[id] = desc
	}
	return out, rows.Err()
}

func indexMessageTx(ctx context.Context, tx *sql.Tx, msg Message) error {
	if !msg.Display || strings.TrimSpace(msg.VisibleText) == "" {
		return nil
	}
	var sb strings.Builder
	sb.WriteString(msg.VisibleText)
	for _, a := range msg.Attachments {
		if a.Name != "" {
			sb.WriteByte(' ')
			sb.WriteString(a.Name)
		}
	}
	terms := ExtractIndexTerms(sb.String())
	for _, term := range terms {
		if _, err := tx.ExecContext(
			ctx,
			`INSERT OR IGNORE INTO bot_search_terms (session_id, message_id, term, created_at_ms) VALUES (?, ?, ?, ?)`,
			msg.SessionID, msg.ID, term, msg.CreatedAtMs,
		); err != nil {
			return err
		}
	}
	return nil
}

// ExtractIndexTerms tokenizes text into lowercase ASCII tokens/identifiers and
// CJK bigrams so recall precheck works without external FTS extensions.
func ExtractIndexTerms(text string) []string {
	seen := make(map[string]struct{})
	add := func(t string) {
		t = strings.ToLower(strings.TrimSpace(t))
		if len(t) < 2 {
			return
		}
		seen[t] = struct{}{}
	}

	var asciiBuf strings.Builder
	var hanRun []rune
	flushASCII := func() {
		if asciiBuf.Len() > 0 {
			tok := asciiBuf.String()
			add(tok)
			// Also index sub-parts split on / \ : for paths.
			if strings.ContainsAny(tok, `/\`) {
				for _, part := range strings.FieldsFunc(tok, func(r rune) bool { return r == '/' || r == '\\' }) {
					add(part)
				}
			}
			asciiBuf.Reset()
		}
	}
	flushHan := func() {
		if len(hanRun) >= 2 {
			for i := 0; i < len(hanRun)-1; i++ {
				add(string(hanRun[i : i+2]))
			}
		}
		hanRun = hanRun[:0]
	}

	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flushASCII()
			hanRun = append(hanRun, r)
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '_' || r == '-' || r == '.' || r == '/' || r == '\\':
			flushHan()
			asciiBuf.WriteRune(r)
		default:
			flushASCII()
			flushHan()
		}
	}
	flushASCII()
	flushHan()

	out := make([]string, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	return out
}

func scanMessages(rows *sql.Rows) ([]Message, error) {
	var out []Message
	for rows.Next() {
		msg, err := scanMessageRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, msg)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMessageRow(row rowScanner) (Message, error) {
	var msg Message
	var activeInt, displayInt int
	var userKind, partsJSON, attachJSON string
	err := row.Scan(
		&msg.ID, &msg.SessionID, &msg.SegmentID, &msg.TurnID, &msg.Seq,
		&activeInt, &msg.Role, &msg.CustomType, &userKind, &displayInt,
		&partsJSON, &attachJSON, &msg.VisibleText, &msg.SpaceID, &msg.TaskID,
		&msg.CreatedAtMs, &msg.UpdatedAtMs,
	)
	if err != nil {
		return Message{}, err
	}
	msg.Active = activeInt != 0
	msg.Display = displayInt != 0
	msg.UserKind = UserKind(userKind)
	if partsJSON != "" {
		_ = json.Unmarshal([]byte(partsJSON), &msg.Parts)
	}
	if attachJSON != "" {
		_ = json.Unmarshal([]byte(attachJSON), &msg.Attachments)
	}
	return msg, nil
}

func scanTermMatches(rows *sql.Rows) ([]TermMatch, error) {
	var out []TermMatch
	for rows.Next() {
		var m TermMatch
		if err := rows.Scan(&m.MessageID, &m.Body, &m.Role, &m.SpaceID, &m.TaskID, &m.CreatedAtMs); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
