package bot

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	botctx "github.com/charmbracelet/crush/internal/bot/context"
)

const (
	// MemoryInjectionTail matches Bunny's MEMORY_INJECTION_TAIL.
	MemoryInjectionTail = "这里只有已经确认的条目；还没确认的条目、细节和出处在 memory/MEMORY.md 和 memory/daily/YYYY/MM/DD.md，需要时用 grep 和 read 查。"
)

// MemoryService manages Bunny's isolated long-term memory under `<botDir>/memory/`:
//   - MEMORY.md (capped at ~2.5k tokens, rendered into `<bot-memory>` at end of system prompt)
//   - forgotten.md
//   - daily/YYYY/MM/DD.md
type MemoryService struct {
	mu      sync.Mutex
	homeDir string
	enabled bool
}

// NewMemoryService creates an isolated Bot MemoryService.
func NewMemoryService(homeDir string, enabled bool) *MemoryService {
	return &MemoryService{homeDir: homeDir, enabled: enabled}
}

// Enabled reports whether Bot long-term memory is active.
func (m *MemoryService) Enabled() bool {
	return m.enabled
}

// MemoryFilePath returns `<homeDir>/memory/MEMORY.md`.
func (m *MemoryService) MemoryFilePath() string {
	return filepath.Join(m.homeDir, "memory", "MEMORY.md")
}

// DailyFilePath returns `<homeDir>/memory/daily/YYYY/MM/DD.md`.
func (m *MemoryService) DailyFilePath(t time.Time) string {
	return filepath.Join(m.homeDir, "memory", "daily", t.Format("2006"), t.Format("01"), t.Format("02")+".md")
}

// RenderPromptBlock returns the `<bot-memory>...</bot-memory>` block appended at
// the end of the coordinator system prompt (capped at SegmentMemoryLayerTokens = 2,500).
// Returns ("", nil) when memory is disabled or empty.
func (m *MemoryService) RenderPromptBlock() (string, error) {
	if !m.enabled {
		return "", nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	raw, err := os.ReadFile(m.MemoryFilePath())
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	body := strings.TrimSpace(string(raw))
	if body == "" {
		return "", nil
	}

	// Cap to SegmentMemoryLayerTokens (2,500).
	lines := strings.Split(body, "\n")
	var kept []string
	budget := botctx.SegmentMemoryLayerTokens - botctx.EstimateTokens(MemoryInjectionTail) - 20
	used := 0
	for _, line := range lines {
		cost := botctx.EstimateTokens(line + "\n")
		if used+cost > budget {
			break
		}
		kept = append(kept, line)
		used += cost
	}
	if len(kept) == 0 {
		return "", nil
	}
	return fmt.Sprintf("<bot-memory>\n%s\n\n%s\n</bot-memory>", strings.Join(kept, "\n"), MemoryInjectionTail), nil
}

// Remember appends a confirmed long-term memory entry to MEMORY.md and the daily log.
// Note: per Bunny's prefix-freeze spec, the coordinator's own `remember` calls do
// NOT bust FrozenTurnPrefixes mid-segment; they take effect on the next segment rebuild.
func (m *MemoryService) Remember(category, content, example string) error {
	if !m.enabled {
		return errors.New("bot memory is disabled")
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return errors.New("memory content is required")
	}
	if strings.TrimSpace(category) == "" {
		category = "工作习惯与偏好"
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	memDir := filepath.Join(m.homeDir, "memory")
	if err := os.MkdirAll(memDir, 0o700); err != nil {
		return err
	}

	line := fmt.Sprintf("- %s", content)
	if strings.TrimSpace(example) != "" {
		line += fmt.Sprintf(" 例：%s", strings.TrimSpace(example))
	}
	line += fmt.Sprintf("（%s，%s）", category, now.Format("2006-01-02"))

	existing, _ := os.ReadFile(m.MemoryFilePath())
	next := strings.TrimSpace(string(existing))
	if next == "" {
		next = line + "\n"
	} else {
		next = next + "\n" + line + "\n"
	}
	if err := os.WriteFile(m.MemoryFilePath(), []byte(next), 0o600); err != nil {
		return err
	}

	dailyPath := m.DailyFilePath(now)
	if err := os.MkdirAll(filepath.Dir(dailyPath), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(dailyPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "%s %s\n", now.Format("15:04"), line)
	return err
}

// WriteRaw overwrites MEMORY.md (used for user edits in Settings, which DO call
// FrozenTurnPrefixes.MemoryEdited() for immediate next-turn prompt refresh).
func (m *MemoryService) WriteRaw(content string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := os.MkdirAll(filepath.Join(m.homeDir, "memory"), 0o700); err != nil {
		return err
	}
	return os.WriteFile(m.MemoryFilePath(), []byte(content), 0o600)
}
