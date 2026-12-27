package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/charmbracelet/crush/internal/bot/store"
)

// BackupManifest describes one consistent Bot backup snapshot under `<botDir>/backups/`.
type BackupManifest struct {
	CreatedAtMs   int64  `json:"created_at_ms"`
	Reason        string `json:"reason"` // "manual" | "initialize" | "restore"
	MainSessionID string `json:"main_session_id"`
	SpacesCount   int    `json:"spaces_count"`
	TasksCount    int    `json:"tasks_count"`
	LedgerCount   int    `json:"ledger_count"`
	BackupDir     string `json:"backup_dir"`
}

// CreateBackup creates an online SQLite copy (`bot-data.sqlite` via VACUUM INTO),
// copies `spaces/` and `memory/`, and writes `manifest.json` + `README.md`.
func CreateBackup(ctx context.Context, st *store.Store, homeDir, mainSessionID, reason string) (*BackupManifest, error) {
	now := time.Now()
	baseName := now.Format("20060102-150405")
	backupsRoot := filepath.Join(homeDir, "backups")
	if err := os.MkdirAll(backupsRoot, 0o700); err != nil {
		return nil, err
	}
	destDir := filepath.Join(backupsRoot, baseName)
	for i := 1; i < 100; i++ {
		if _, err := os.Stat(destDir); os.IsNotExist(err) {
			break
		}
		destDir = filepath.Join(backupsRoot, fmt.Sprintf("%s-%d", baseName, i))
	}
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return nil, err
	}

	if err := st.BackupTo(ctx, filepath.Join(destDir, "bot-data.sqlite")); err != nil {
		return nil, fmt.Errorf("failed to backup bot sqlite: %w", err)
	}
	for _, sub := range []string{"spaces", "memory"} {
		src := filepath.Join(homeDir, sub)
		if _, err := os.Stat(src); err == nil {
			if err := copyDirRecursive(src, filepath.Join(destDir, sub)); err != nil {
				return nil, fmt.Errorf("failed to backup %s: %w", sub, err)
			}
		}
	}

	spaces, _ := st.ListSpaces(ctx)
	tasks, _ := st.ListTasks(ctx, "")
	ledger, _ := st.ListWorkingStateEntries(ctx)

	manifest := &BackupManifest{
		CreatedAtMs:   now.UnixMilli(),
		Reason:        reason,
		MainSessionID: mainSessionID,
		SpacesCount:   len(spaces),
		TasksCount:    len(tasks),
		LedgerCount:   len(ledger),
		BackupDir:     destDir,
	}
	manifestBytes, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(filepath.Join(destDir, "manifest.json"), manifestBytes, 0o600); err != nil {
		return nil, err
	}

	readme := fmt.Sprintf("# Crush Bot Backup (%s)\n\n- Reason: %s\n- Main Session: %s\n- Spaces: %d\n- Tasks: %d\n- Working-State Entries: %d\n",
		now.Format(time.RFC3339), reason, mainSessionID, len(spaces), len(tasks), len(ledger))
	_ = os.WriteFile(filepath.Join(destDir, "README.md"), []byte(readme), 0o600)

	return manifest, nil
}

func copyDirRecursive(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}
