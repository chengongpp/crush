package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// BaselineMarkerKey is the reserved row key indicating a session has an
// initialized delivery baseline (matches Bunny's `entry_key = 'baseline'`).
// Absence of this row causes the next turn to emit a full `<mcode-state mode="full">` block.
const BaselineMarkerKey = "baseline"

// BaselineEntry represents one delivered-state fingerprint in bot_delivery_baseline.
type BaselineEntry struct {
	Key            string
	DeliveredState string
	UpdatedAtMs    int64
}

// LoadBaseline returns whether the session has an active delivery baseline and
// the map of entry_key -> delivered_state.
func (s *Store) LoadBaseline(ctx context.Context, sessionID string) (bool, map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.QueryContext(ctx, `
SELECT entry_key, delivered_state FROM bot_delivery_baseline WHERE session_id = ?`, sessionID)
	if err != nil {
		return false, nil, err
	}
	defer rows.Close()

	entries := make(map[string]string)
	hasBaseline := false
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return false, nil, err
		}
		if k == BaselineMarkerKey {
			hasBaseline = true
		}
		entries[k] = v
	}
	if err := rows.Err(); err != nil {
		return false, nil, err
	}
	return hasBaseline, entries, nil
}

// AdvanceBaseline commits delta-block baseline updates transactionally after
// the turn's delta message and user/event message have been persisted.
//
// Uses Bunny's `updated_at_ms <= preparedAtMs` conflict guard so concurrent
// self-absorbs (e.g., LateAbsorb from bot's own space context write) are never
// overwritten by an older prepared snapshot.
func (s *Store) AdvanceBaseline(ctx context.Context, sessionID string, preparedAtMs int64, updates map[string]string, deletes []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO bot_delivery_baseline (session_id, entry_key, delivered_state, updated_at_ms)
VALUES (?, ?, '1', ?)
ON CONFLICT(session_id, entry_key) DO UPDATE SET
	delivered_state = excluded.delivered_state,
	updated_at_ms = CASE
		WHEN bot_delivery_baseline.updated_at_ms <= excluded.updated_at_ms THEN excluded.updated_at_ms
		ELSE bot_delivery_baseline.updated_at_ms
	END`, sessionID, BaselineMarkerKey, preparedAtMs); err != nil {
		return err
	}

	for key, val := range updates {
		if key == BaselineMarkerKey {
			continue
		}
		_, err := tx.ExecContext(ctx, `
INSERT INTO bot_delivery_baseline (session_id, entry_key, delivered_state, updated_at_ms)
VALUES (?, ?, ?, ?)
ON CONFLICT(session_id, entry_key) DO UPDATE SET
	delivered_state = excluded.delivered_state,
	updated_at_ms = excluded.updated_at_ms
WHERE bot_delivery_baseline.updated_at_ms <= ?`,
			sessionID, key, val, preparedAtMs, preparedAtMs,
		)
		if err != nil {
			return err
		}
	}

	for _, key := range deletes {
		if key == BaselineMarkerKey {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
DELETE FROM bot_delivery_baseline
WHERE session_id = ? AND entry_key = ? AND updated_at_ms <= ?`,
			sessionID, key, preparedAtMs,
		); err != nil {
			return err
		}
	}

	return tx.Commit()
}

// LateAbsorb records a state change made by the Bot itself (e.g. writing
// context.md or updating a space goal) directly into the baseline if the
// session already has an established baseline, so the next delta block won't
// report the Bot's own action back to it as external news.
func (s *Store) LateAbsorb(ctx context.Context, sessionID, entryKey, deliveredState string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var marker string
	err := s.db.QueryRowContext(ctx, `
SELECT delivered_state FROM bot_delivery_baseline WHERE session_id = ? AND entry_key = ?`,
		sessionID, BaselineMarkerKey,
	).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	nowMs := time.Now().UnixMilli()
	_, err = s.db.ExecContext(ctx, `
INSERT INTO bot_delivery_baseline (session_id, entry_key, delivered_state, updated_at_ms)
VALUES (?, ?, ?, ?)
ON CONFLICT(session_id, entry_key) DO UPDATE SET
	delivered_state = excluded.delivered_state,
	updated_at_ms = excluded.updated_at_ms`,
		sessionID, entryKey, deliveredState, nowMs,
	)
	return err
}

// ClearBaseline wipes the delivery baseline for sessionID (or all sessions if
// empty). Called after segment compaction, manual context reset, and reset/init
// so the next turn automatically emits a full `<mcode-state mode="full">` block.
func (s *Store) ClearBaseline(ctx context.Context, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sessionID == "" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM bot_delivery_baseline`)
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM bot_delivery_baseline WHERE session_id = ?`, sessionID)
	return err
}
