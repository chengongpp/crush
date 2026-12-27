package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/charmbracelet/crush/internal/db"
)

const (
	dbRelativePath = "data/bot.sqlite"
	schemaVersion  = 1
)

// Store wraps the Bot coordinator's isolated SQLite database (`bot.sqlite`),
// replicating Bunny's dedicated BunnyStore with integrity verification,
// corruption recovery (rename to `.corrupt-<ms>` and rebuild), and online backup.
type Store struct {
	mu      sync.Mutex
	homeDir string
	dbPath  string
	db      *sql.DB
}

// Open opens or creates the Bot SQLite database under homeDir/data/bot.sqlite.
// If an existing database fails SQLite integrity checks, it is moved aside to
// `bot.sqlite.corrupt-<ms>` and rebuilt cleanly, mirroring Bunny's store open.
func Open(ctx context.Context, homeDir string) (*Store, error) {
	if homeDir == "" {
		return nil, errors.New("bot home directory is required")
	}
	dbPath := filepath.Join(homeDir, dbRelativePath)
	conn, err := openAndVerify(ctx, dbPath)
	if err != nil {
		if isCorruptErr(err) {
			if moveErr := quarantineCorruptDB(dbPath); moveErr != nil {
				return nil, fmt.Errorf("failed to quarantine corrupt bot db: %w", moveErr)
			}
			slog.Warn("Quarantined corrupt bot database and rebuilding", "path", dbPath, "error", err)
			conn, err = openAndVerify(ctx, dbPath)
		}
		if err != nil {
			return nil, err
		}
	}
	s := &Store{
		homeDir: homeDir,
		dbPath:  dbPath,
		db:      conn,
	}
	if err := s.migrate(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to migrate bot database: %w", err)
	}
	return s, nil
}

func openAndVerify(ctx context.Context, dbPath string) (*sql.DB, error) {
	conn, err := db.OpenSQLite(dbPath)
	if err != nil {
		return nil, err
	}
	if err := conn.PingContext(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	var check string
	if err := conn.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&check); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("integrity check failed: %w", err)
	}
	if check != "ok" {
		_ = conn.Close()
		return nil, fmt.Errorf("database disk image is malformed: %s", check)
	}
	return conn, nil
}

func isCorruptErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, needle := range []string{"malformed", "not a database", "corrupt", "integrity check failed"} {
		if containsFold(msg, needle) {
			return true
		}
	}
	return false
}

func containsFold(s, sub string) bool {
	if len(sub) > len(s) {
		return false
	}
	for i := 0; i <= len(s)-len(sub); i++ {
		match := true
		for j := range len(sub) {
			a, b := s[i+j], sub[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func quarantineCorruptDB(dbPath string) error {
	suffix := fmt.Sprintf(".corrupt-%d", time.Now().UnixMilli())
	for _, ext := range []string{"", "-wal", "-shm"} {
		src := dbPath + ext
		if _, err := os.Stat(src); err == nil {
			if err := os.Rename(src, src+suffix); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

// HomeDir returns the root directory of the Bot store.
func (s *Store) HomeDir() string {
	return s.homeDir
}

// DBPath returns the path to the SQLite database file.
func (s *Store) DBPath() string {
	return s.dbPath
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

// BackupTo creates a consistent online copy of bot.sqlite at destPath using
// SQLite VACUUM INTO so the live connection never moves.
func (s *Store) BackupTo(ctx context.Context, destPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return err
	}
	_ = os.Remove(destPath)
	_, err := s.db.ExecContext(ctx, "VACUUM INTO ?", destPath)
	return err
}

func (s *Store) migrate(ctx context.Context) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS bot_schema_migrations (
	version INTEGER PRIMARY KEY,
	applied_at_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS bot_settings (
	key TEXT PRIMARY KEY,
	value_json TEXT NOT NULL,
	updated_at_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS bot_messages (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	segment_id TEXT NOT NULL,
	turn_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	active INTEGER NOT NULL DEFAULT 1,
	role TEXT NOT NULL,
	custom_type TEXT NOT NULL DEFAULT '',
	user_kind TEXT NOT NULL DEFAULT '',
	display INTEGER NOT NULL DEFAULT 0,
	parts_json TEXT NOT NULL DEFAULT '[]',
	attachments_json TEXT NOT NULL DEFAULT '[]',
	visible_text TEXT NOT NULL DEFAULT '',
	space_id TEXT NOT NULL DEFAULT '',
	task_id TEXT NOT NULL DEFAULT '',
	created_at_ms INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_bot_messages_session_active_seq
	ON bot_messages(session_id, active, seq);
CREATE INDEX IF NOT EXISTS idx_bot_messages_session_seq
	ON bot_messages(session_id, seq);

CREATE TABLE IF NOT EXISTS bot_search_terms (
	session_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	term TEXT NOT NULL,
	created_at_ms INTEGER NOT NULL,
	PRIMARY KEY (session_id, term, message_id)
);
CREATE INDEX IF NOT EXISTS idx_bot_search_terms_lookup
	ON bot_search_terms(session_id, term, created_at_ms DESC);

CREATE TABLE IF NOT EXISTS bot_task_spaces (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	color TEXT NOT NULL DEFAULT '',
	goal TEXT NOT NULL DEFAULT '',
	projects_json TEXT NOT NULL DEFAULT '[]',
	context_revision TEXT NOT NULL DEFAULT '',
	created_at_ms INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL,
	last_active_at_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS bot_assignment_tasks (
	session_id TEXT PRIMARY KEY,
	workspace_id TEXT NOT NULL DEFAULT '',
	workspace_dir TEXT NOT NULL DEFAULT '',
	worktree_dir TEXT NOT NULL DEFAULT '',
	worktree_branch TEXT NOT NULL DEFAULT '',
	space_id TEXT NOT NULL DEFAULT '',
	assigner_session_id TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL,
	content TEXT NOT NULL,
	done_when_json TEXT NOT NULL DEFAULT '[]',
	user_words TEXT NOT NULL DEFAULT '',
	attachments_json TEXT NOT NULL DEFAULT '[]',
	status TEXT NOT NULL,
	stop_by TEXT NOT NULL DEFAULT '',
	close_reason TEXT NOT NULL DEFAULT '',
	close_by TEXT NOT NULL DEFAULT '',
	successor_session_id TEXT NOT NULL DEFAULT '',
	review_of_session_id TEXT NOT NULL DEFAULT '',
	review_task_session_id TEXT NOT NULL DEFAULT '',
	verdict_status TEXT NOT NULL DEFAULT '',
	verdict_revision INTEGER NOT NULL DEFAULT 0,
	verdict_claimed_revision INTEGER NOT NULL DEFAULT 0,
	verdict_summary TEXT NOT NULL DEFAULT '',
	deliverables_json TEXT NOT NULL DEFAULT '[]',
	evidence_json TEXT NOT NULL DEFAULT '[]',
	conclusion TEXT NOT NULL DEFAULT '',
	last_reply TEXT NOT NULL DEFAULT '',
	last_error TEXT NOT NULL DEFAULT '',
	last_report_key TEXT NOT NULL DEFAULT '',
	pending_start_json TEXT NOT NULL DEFAULT '',
	stalled_reason TEXT NOT NULL DEFAULT '',
	user_initiated_round INTEGER NOT NULL DEFAULT 0,
	review_stopped_by_user INTEGER NOT NULL DEFAULT 0,
	revision INTEGER NOT NULL DEFAULT 1,
	created_at_ms INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL,
	closed_at_ms INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_bot_tasks_space
	ON bot_assignment_tasks(space_id, updated_at_ms DESC);
CREATE INDEX IF NOT EXISTS idx_bot_tasks_status
	ON bot_assignment_tasks(status, updated_at_ms DESC);

CREATE TABLE IF NOT EXISTS bot_working_state_entries (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	scope TEXT NOT NULL,
	text TEXT NOT NULL,
	replaces TEXT NOT NULL DEFAULT '',
	expires_at_ms INTEGER NOT NULL DEFAULT 0,
	supersedes TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	close_reason TEXT NOT NULL DEFAULT '',
	close_note TEXT NOT NULL DEFAULT '',
	inferred INTEGER NOT NULL DEFAULT 0,
	updated_by TEXT NOT NULL,
	handoff_at_ms INTEGER NOT NULL DEFAULT 0,
	source_message_id TEXT NOT NULL DEFAULT '',
	source_at_ms INTEGER NOT NULL DEFAULT 0,
	created_at_ms INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL,
	closed_at_ms INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_bot_working_state_status
	ON bot_working_state_entries(status, created_at_ms ASC);

CREATE TABLE IF NOT EXISTS bot_working_state_events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	entry_id TEXT NOT NULL,
	op TEXT NOT NULL,
	actor TEXT NOT NULL,
	payload_json TEXT NOT NULL DEFAULT '{}',
	created_at_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS bot_delivery_baseline (
	session_id TEXT NOT NULL,
	entry_key TEXT NOT NULL,
	delivered_state TEXT NOT NULL,
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (session_id, entry_key)
);

CREATE TABLE IF NOT EXISTS bot_media_descriptions (
	session_id TEXT NOT NULL,
	message_id TEXT NOT NULL,
	asset_id TEXT NOT NULL,
	description TEXT NOT NULL,
	seen INTEGER NOT NULL DEFAULT 0,
	created_at_ms INTEGER NOT NULL,
	PRIMARY KEY (session_id, message_id, asset_id)
);

CREATE TABLE IF NOT EXISTS bot_schedules (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	name TEXT NOT NULL,
	expr TEXT NOT NULL DEFAULT '',
	prompt TEXT NOT NULL,
	space_id TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	next_run_at_ms INTEGER NOT NULL DEFAULT 0,
	last_run_at_ms INTEGER NOT NULL DEFAULT 0,
	created_at_ms INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS bot_projects (
	workspace_dir TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	last_active_at_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS bot_inbox_messages (
	id TEXT PRIMARY KEY,
	dedup_key TEXT NOT NULL DEFAULT '',
	direction TEXT NOT NULL DEFAULT 'inbound',
	source TEXT NOT NULL DEFAULT '',
	sender TEXT NOT NULL DEFAULT '',
	sender_kind TEXT NOT NULL DEFAULT 'system',
	recipient TEXT NOT NULL DEFAULT '',
	reply_to_url TEXT NOT NULL DEFAULT '',
	thread_id TEXT NOT NULL DEFAULT '',
	subject TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL DEFAULT '',
	priority TEXT NOT NULL DEFAULT 'normal',
	status TEXT NOT NULL DEFAULT 'unread',
	space_id TEXT NOT NULL DEFAULT '',
	metadata_json TEXT NOT NULL DEFAULT '{}',
	wake_bot INTEGER NOT NULL DEFAULT 1,
	handled_note TEXT NOT NULL DEFAULT '',
	suspicious INTEGER NOT NULL DEFAULT 0,
	trust_status TEXT NOT NULL DEFAULT '',
	verified_key_label TEXT NOT NULL DEFAULT '',
	verified_fingerprint TEXT NOT NULL DEFAULT '',
	created_at_ms INTEGER NOT NULL,
	read_at_ms INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_bot_inbox_status_created
	ON bot_inbox_messages(status, created_at_ms DESC);
CREATE INDEX IF NOT EXISTS idx_bot_inbox_source_created
	ON bot_inbox_messages(source, created_at_ms DESC);
CREATE UNIQUE INDEX IF NOT EXISTS idx_bot_inbox_dedup
	ON bot_inbox_messages(source, dedup_key)
	WHERE dedup_key != '';

CREATE TABLE IF NOT EXISTS bot_pgp_trusted_keys (
	id TEXT PRIMARY KEY,
	label TEXT NOT NULL DEFAULT '',
	fingerprint TEXT NOT NULL UNIQUE,
	key_id TEXT NOT NULL DEFAULT '',
	user_ids_json TEXT NOT NULL DEFAULT '[]',
	armored_public_key TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at_ms INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL
);
`
	if _, err := s.db.ExecContext(ctx, ddl); err != nil {
		return err
	}
	// Idempotent column upgrades for existing bot.sqlite databases created prior to PGP inbox verification.
	for _, alter := range []string{
		`ALTER TABLE bot_inbox_messages ADD COLUMN suspicious INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE bot_inbox_messages ADD COLUMN trust_status TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE bot_inbox_messages ADD COLUMN verified_key_label TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE bot_inbox_messages ADD COLUMN verified_fingerprint TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := s.db.ExecContext(ctx, alter); err != nil {
			if !containsFold(err.Error(), "duplicate column") {
				return err
			}
		}
	}
	_, err := s.db.ExecContext(
		ctx,
		`INSERT OR IGNORE INTO bot_schema_migrations (version, applied_at_ms) VALUES (?, ?)`,
		schemaVersion, time.Now().UnixMilli(),
	)
	return err
}

// GetSetting reads a JSON-encoded setting value into dst. Returns (false, nil) if missing.
func (s *Store) GetSetting(ctx context.Context, key string, dst any) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value_json FROM bot_settings WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal([]byte(raw), dst); err != nil {
		return false, err
	}
	return true, nil
}

// SetSetting writes a JSON-encoded setting value.
func (s *Store) SetSetting(ctx context.Context, key string, val any) error {
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.ExecContext(
		ctx,
		`INSERT INTO bot_settings (key, value_json, updated_at_ms)
		 VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at_ms = excluded.updated_at_ms`,
		key, string(raw), time.Now().UnixMilli(),
	)
	return err
}

// DeleteSetting removes a setting key.
func (s *Store) DeleteSetting(ctx context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM bot_settings WHERE key = ?`, key)
	return err
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
