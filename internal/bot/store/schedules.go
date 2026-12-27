package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// UpsertSchedule inserts or updates a cron or self_reminder schedule.
func (s *Store) UpsertSchedule(ctx context.Context, sc Schedule) (Schedule, error) {
	now := time.Now().UnixMilli()
	if sc.CreatedAtMs == 0 {
		sc.CreatedAtMs = now
	}
	sc.UpdatedAtMs = now
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO bot_schedules (id, kind, name, expr, prompt, space_id, enabled, next_run_at_ms, last_run_at_ms, created_at_ms, updated_at_ms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	kind = excluded.kind,
	name = excluded.name,
	expr = excluded.expr,
	prompt = excluded.prompt,
	space_id = excluded.space_id,
	enabled = excluded.enabled,
	next_run_at_ms = excluded.next_run_at_ms,
	last_run_at_ms = excluded.last_run_at_ms,
	updated_at_ms = excluded.updated_at_ms`,
		sc.ID, sc.Kind, sc.Name, sc.Expr, sc.Prompt, sc.SpaceID,
		boolToInt(sc.Enabled), sc.NextRunAtMs, sc.LastRunAtMs, sc.CreatedAtMs, sc.UpdatedAtMs,
	)
	return sc, err
}

// GetSchedule returns a schedule by ID or nil if not found.
func (s *Store) GetSchedule(ctx context.Context, id string) (*Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRowContext(ctx, `
SELECT id, kind, name, expr, prompt, space_id, enabled, next_run_at_ms, last_run_at_ms, created_at_ms, updated_at_ms
FROM bot_schedules WHERE id = ?`, id)
	sc, err := scanScheduleRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sc, nil
}

// ListSchedules returns all schedules ordered by created_at_ms ASC.
func (s *Store) ListSchedules(ctx context.Context) ([]Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
SELECT id, kind, name, expr, prompt, space_id, enabled, next_run_at_ms, last_run_at_ms, created_at_ms, updated_at_ms
FROM bot_schedules ORDER BY created_at_ms ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Schedule
	for rows.Next() {
		sc, err := scanScheduleRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// ListDueSchedules returns enabled schedules whose next_run_at_ms <= nowMs.
func (s *Store) ListDueSchedules(ctx context.Context, nowMs int64) ([]Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
SELECT id, kind, name, expr, prompt, space_id, enabled, next_run_at_ms, last_run_at_ms, created_at_ms, updated_at_ms
FROM bot_schedules
WHERE enabled = 1 AND next_run_at_ms > 0 AND next_run_at_ms <= ?
ORDER BY next_run_at_ms ASC`, nowMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Schedule
	for rows.Next() {
		sc, err := scanScheduleRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// DeleteSchedule removes a schedule by ID.
func (s *Store) DeleteSchedule(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM bot_schedules WHERE id = ?`, id)
	return err
}

// ClearSchedules removes all schedules (used on full bot reset).
func (s *Store) ClearSchedules(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM bot_schedules`)
	return err
}

func scanScheduleRow(row rowScanner) (Schedule, error) {
	var sc Schedule
	var enabledInt int
	err := row.Scan(
		&sc.ID, &sc.Kind, &sc.Name, &sc.Expr, &sc.Prompt, &sc.SpaceID,
		&enabledInt, &sc.NextRunAtMs, &sc.LastRunAtMs, &sc.CreatedAtMs, &sc.UpdatedAtMs,
	)
	if err != nil {
		return Schedule{}, err
	}
	sc.Enabled = enabledInt != 0
	return sc, nil
}
