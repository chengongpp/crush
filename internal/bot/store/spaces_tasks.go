package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// ErrConflict indicates an optimistic locking mismatch.
var ErrConflict = errors.New("revision conflict")

// CreateSpace inserts a new TaskSpace ("事项").
func (s *Store) CreateSpace(ctx context.Context, sp TaskSpace) (TaskSpace, error) {
	now := time.Now().UnixMilli()
	if sp.CreatedAtMs == 0 {
		sp.CreatedAtMs = now
	}
	if sp.UpdatedAtMs == 0 {
		sp.UpdatedAtMs = now
	}
	if sp.LastActiveAtMs == 0 {
		sp.LastActiveAtMs = now
	}
	if sp.Projects == nil {
		sp.Projects = []string{}
	}
	projJSON, err := json.Marshal(sp.Projects)
	if err != nil {
		return TaskSpace{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.ExecContext(ctx, `
INSERT INTO bot_task_spaces (id, name, color, goal, projects_json, context_revision, created_at_ms, updated_at_ms, last_active_at_ms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sp.ID, sp.Name, sp.Color, sp.Goal, string(projJSON), sp.ContextRevision,
		sp.CreatedAtMs, sp.UpdatedAtMs, sp.LastActiveAtMs,
	)
	return sp, err
}

// GetSpace returns a space by ID or nil if not found.
func (s *Store) GetSpace(ctx context.Context, id string) (*TaskSpace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRowContext(ctx, `
SELECT id, name, color, goal, projects_json, context_revision, created_at_ms, updated_at_ms, last_active_at_ms
FROM bot_task_spaces WHERE id = ?`, id)
	sp, err := scanSpaceRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sp, nil
}

// ListSpaces returns all spaces ordered by most recently active first.
func (s *Store) ListSpaces(ctx context.Context) ([]TaskSpace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
SELECT id, name, color, goal, projects_json, context_revision, created_at_ms, updated_at_ms, last_active_at_ms
FROM bot_task_spaces ORDER BY last_active_at_ms DESC, created_at_ms DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskSpace
	for rows.Next() {
		sp, err := scanSpaceRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	return out, rows.Err()
}

// UpdateSpace saves updated fields of a TaskSpace.
func (s *Store) UpdateSpace(ctx context.Context, sp TaskSpace) (TaskSpace, error) {
	sp.UpdatedAtMs = time.Now().UnixMilli()
	if sp.LastActiveAtMs < sp.UpdatedAtMs {
		sp.LastActiveAtMs = sp.UpdatedAtMs
	}
	if sp.Projects == nil {
		sp.Projects = []string{}
	}
	projJSON, err := json.Marshal(sp.Projects)
	if err != nil {
		return TaskSpace{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.ExecContext(ctx, `
UPDATE bot_task_spaces
SET name = ?, color = ?, goal = ?, projects_json = ?, context_revision = ?, updated_at_ms = ?, last_active_at_ms = ?
WHERE id = ?`,
		sp.Name, sp.Color, sp.Goal, string(projJSON), sp.ContextRevision,
		sp.UpdatedAtMs, sp.LastActiveAtMs, sp.ID,
	)
	return sp, err
}

// TouchSpaceActivity updates last_active_at_ms on a space.
func (s *Store) TouchSpaceActivity(ctx context.Context, spaceID string) error {
	if spaceID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE bot_task_spaces SET last_active_at_ms = ? WHERE id = ?`, time.Now().UnixMilli(), spaceID)
	return err
}

func scanSpaceRow(row rowScanner) (TaskSpace, error) {
	var sp TaskSpace
	var projJSON string
	err := row.Scan(
		&sp.ID, &sp.Name, &sp.Color, &sp.Goal, &projJSON, &sp.ContextRevision,
		&sp.CreatedAtMs, &sp.UpdatedAtMs, &sp.LastActiveAtMs,
	)
	if err != nil {
		return TaskSpace{}, err
	}
	sp.Projects = []string{}
	if projJSON != "" {
		_ = json.Unmarshal([]byte(projJSON), &sp.Projects)
	}
	return sp, nil
}

// UpsertTask inserts or replaces an AssignmentTask record.
func (s *Store) UpsertTask(ctx context.Context, t AssignmentTask) (AssignmentTask, error) {
	now := time.Now().UnixMilli()
	if t.CreatedAtMs == 0 {
		t.CreatedAtMs = now
	}
	t.UpdatedAtMs = now
	if t.Revision == 0 {
		t.Revision = 1
	} else {
		t.Revision++
	}
	doneWhenJSON, _ := json.Marshal(t.DoneWhen)
	attachJSON, _ := json.Marshal(t.Attachments)
	delivJSON, _ := json.Marshal(t.Deliverables)
	evidJSON, _ := json.Marshal(t.Evidence)
	pendingJSON := ""
	if t.PendingStart != nil {
		raw, _ := json.Marshal(t.PendingStart)
		pendingJSON = string(raw)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO bot_assignment_tasks (
	session_id, workspace_id, workspace_dir, worktree_dir, worktree_branch,
	space_id, assigner_session_id, title, content, done_when_json, user_words,
	attachments_json, status, stop_by, close_reason, close_by,
	successor_session_id, review_of_session_id, review_task_session_id,
	verdict_status, verdict_revision, verdict_claimed_revision, verdict_summary,
	deliverables_json, evidence_json, conclusion, last_reply, last_error,
	last_report_key, pending_start_json, stalled_reason, user_initiated_round,
	review_stopped_by_user, revision, created_at_ms, updated_at_ms, closed_at_ms
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(session_id) DO UPDATE SET
	workspace_id = excluded.workspace_id,
	workspace_dir = excluded.workspace_dir,
	worktree_dir = excluded.worktree_dir,
	worktree_branch = excluded.worktree_branch,
	space_id = excluded.space_id,
	assigner_session_id = excluded.assigner_session_id,
	title = excluded.title,
	content = excluded.content,
	done_when_json = excluded.done_when_json,
	user_words = excluded.user_words,
	attachments_json = excluded.attachments_json,
	status = excluded.status,
	stop_by = excluded.stop_by,
	close_reason = excluded.close_reason,
	close_by = excluded.close_by,
	successor_session_id = excluded.successor_session_id,
	review_of_session_id = excluded.review_of_session_id,
	review_task_session_id = excluded.review_task_session_id,
	verdict_status = excluded.verdict_status,
	verdict_revision = excluded.verdict_revision,
	verdict_claimed_revision = excluded.verdict_claimed_revision,
	verdict_summary = excluded.verdict_summary,
	deliverables_json = excluded.deliverables_json,
	evidence_json = excluded.evidence_json,
	conclusion = excluded.conclusion,
	last_reply = excluded.last_reply,
	last_error = excluded.last_error,
	last_report_key = excluded.last_report_key,
	pending_start_json = excluded.pending_start_json,
	stalled_reason = excluded.stalled_reason,
	user_initiated_round = excluded.user_initiated_round,
	review_stopped_by_user = excluded.review_stopped_by_user,
	revision = excluded.revision,
	updated_at_ms = excluded.updated_at_ms,
	closed_at_ms = excluded.closed_at_ms`,
		t.SessionID, t.WorkspaceID, t.WorkspaceDir, t.WorktreeDir, t.WorktreeBranch,
		t.SpaceID, t.AssignerSessionID, t.Title, t.Content, string(doneWhenJSON), t.UserWords,
		string(attachJSON), string(t.Status), t.StopBy, t.CloseReason, t.CloseBy,
		t.SuccessorSessionID, t.ReviewOfSessionID, t.ReviewTaskSessionID,
		t.VerdictStatus, t.VerdictRevision, t.VerdictClaimedRevision, t.VerdictSummary,
		string(delivJSON), string(evidJSON), t.Conclusion, t.LastReply, t.LastError,
		t.LastReportKey, pendingJSON, t.StalledReason, boolToInt(t.UserInitiatedRound),
		boolToInt(t.ReviewStoppedByUser), t.Revision, t.CreatedAtMs, t.UpdatedAtMs, t.ClosedAtMs,
	)
	return t, err
}

// GetTask fetches one assignment task by session ID.
func (s *Store) GetTask(ctx context.Context, sessionID string) (*AssignmentTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRowContext(ctx, selectTaskCols+` WHERE session_id = ?`, sessionID)
	t, err := scanTaskRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// ListTasks returns all assignment tasks ordered by updated_at_ms DESC.
// If spaceID is non-empty, only tasks in that space are returned.
func (s *Store) ListTasks(ctx context.Context, spaceID string) ([]AssignmentTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows *sql.Rows
	var err error
	if spaceID != "" {
		rows, err = s.db.QueryContext(ctx, selectTaskCols+` WHERE space_id = ? ORDER BY updated_at_ms DESC`, spaceID)
	} else {
		rows, err = s.db.QueryContext(ctx, selectTaskCols+` ORDER BY updated_at_ms DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AssignmentTask
	for rows.Next() {
		t, err := scanTaskRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CountRunningTasks returns the number of tasks currently occupying active execution slots.
func (s *Store) CountRunningTasks(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM bot_assignment_tasks WHERE status = ?`, string(TaskStatusRunning)).Scan(&n)
	return n, err
}

// NextQueuedTask returns the oldest queued task waiting for an execution slot (FIFO).
func (s *Store) NextQueuedTask(ctx context.Context) (*AssignmentTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRowContext(ctx, selectTaskCols+` WHERE status = ? ORDER BY created_at_ms ASC LIMIT 1`, string(TaskStatusQueued))
	t, err := scanTaskRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

const selectTaskCols = `
SELECT session_id, workspace_id, workspace_dir, worktree_dir, worktree_branch,
       space_id, assigner_session_id, title, content, done_when_json, user_words,
       attachments_json, status, stop_by, close_reason, close_by,
       successor_session_id, review_of_session_id, review_task_session_id,
       verdict_status, verdict_revision, verdict_claimed_revision, verdict_summary,
       deliverables_json, evidence_json, conclusion, last_reply, last_error,
       last_report_key, pending_start_json, stalled_reason, user_initiated_round,
       review_stopped_by_user, revision, created_at_ms, updated_at_ms, closed_at_ms
FROM bot_assignment_tasks`

func scanTaskRow(row rowScanner) (AssignmentTask, error) {
	var t AssignmentTask
	var statusStr, doneWhenJSON, attachJSON, delivJSON, evidJSON, pendingJSON string
	var userRoundInt, revStoppedInt int
	err := row.Scan(
		&t.SessionID, &t.WorkspaceID, &t.WorkspaceDir, &t.WorktreeDir, &t.WorktreeBranch,
		&t.SpaceID, &t.AssignerSessionID, &t.Title, &t.Content, &doneWhenJSON, &t.UserWords,
		&attachJSON, &statusStr, &t.StopBy, &t.CloseReason, &t.CloseBy,
		&t.SuccessorSessionID, &t.ReviewOfSessionID, &t.ReviewTaskSessionID,
		&t.VerdictStatus, &t.VerdictRevision, &t.VerdictClaimedRevision, &t.VerdictSummary,
		&delivJSON, &evidJSON, &t.Conclusion, &t.LastReply, &t.LastError,
		&t.LastReportKey, &pendingJSON, &t.StalledReason, &userRoundInt,
		&revStoppedInt, &t.Revision, &t.CreatedAtMs, &t.UpdatedAtMs, &t.ClosedAtMs,
	)
	if err != nil {
		return AssignmentTask{}, err
	}
	t.Status = TaskStatus(statusStr)
	t.UserInitiatedRound = userRoundInt != 0
	t.ReviewStoppedByUser = revStoppedInt != 0
	if doneWhenJSON != "" {
		_ = json.Unmarshal([]byte(doneWhenJSON), &t.DoneWhen)
	}
	if attachJSON != "" {
		_ = json.Unmarshal([]byte(attachJSON), &t.Attachments)
	}
	if delivJSON != "" {
		_ = json.Unmarshal([]byte(delivJSON), &t.Deliverables)
	}
	if evidJSON != "" {
		_ = json.Unmarshal([]byte(evidJSON), &t.Evidence)
	}
	if pendingJSON != "" {
		var ps PendingStart
		if json.Unmarshal([]byte(pendingJSON), &ps) == nil {
			t.PendingStart = &ps
		}
	}
	return t, nil
}

// UpsertProject records a registered project workspace directory.
func (s *Store) UpsertProject(ctx context.Context, p ProjectEntry) error {
	if p.LastActiveAtMs == 0 {
		p.LastActiveAtMs = time.Now().UnixMilli()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO bot_projects (workspace_dir, name, last_active_at_ms)
VALUES (?, ?, ?)
ON CONFLICT(workspace_dir) DO UPDATE SET
	name = excluded.name,
	last_active_at_ms = CASE
		WHEN excluded.last_active_at_ms > bot_projects.last_active_at_ms THEN excluded.last_active_at_ms
		ELSE bot_projects.last_active_at_ms
	END`, p.WorkspaceDir, p.Name, p.LastActiveAtMs)
	return err
}

// ListProjects returns registered projects ordered by last_active_at_ms DESC.
func (s *Store) ListProjects(ctx context.Context, limit int) ([]ProjectEntry, error) {
	if limit <= 0 {
		limit = 50
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `
SELECT workspace_dir, name, last_active_at_ms FROM bot_projects
ORDER BY last_active_at_ms DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProjectEntry
	for rows.Next() {
		var p ProjectEntry
		if err := rows.Scan(&p.WorkspaceDir, &p.Name, &p.LastActiveAtMs); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
