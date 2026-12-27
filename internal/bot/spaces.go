package bot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	botctx "github.com/charmbracelet/crush/internal/bot/context"
	"github.com/charmbracelet/crush/internal/bot/store"
	"github.com/google/uuid"
)

const (
	// SpaceContextSummaryMax matches Bunny's SPACE_CONTEXT_SUMMARY_MAX.
	SpaceContextSummaryMax = 32_000
	// SpaceContextNoticeHint reminds the coordinator to notify open tasks when context.md changes.
	SpaceContextNoticeHint = "该事项下有未结束的任务，如有新决定影响它们，请用 assignment_send(reason: \"decision\") 通知。"
)

// ErrSpaceContextConflict indicates a stale revision on context.md write.
var ErrSpaceContextConflict = errors.New("SPACE_CONTEXT_CONFLICT: context.md revision is stale; call bot_task_space_context_read first")

// SpaceSectionPatch updates or appends one `## Heading` section in context.md.
type SpaceSectionPatch struct {
	Heading string `json:"heading"`
	Content string `json:"content"`
}

// SpaceContextDocument is the parsed representation of `<botDir>/spaces/<id>/context.md`.
type SpaceContextDocument struct {
	SpaceID  string
	Goal     string
	Summary  string
	Revision string
	SpaceDir string
}

// SpaceService manages task spaces ("事项") and their disk-backed `context.md` briefs.
type SpaceService struct {
	mu      sync.Mutex
	store   *store.Store
	homeDir string
}

// NewSpaceService constructs a SpaceService backed by st and homeDir/spaces/.
func NewSpaceService(st *store.Store, homeDir string) *SpaceService {
	return &SpaceService{store: st, homeDir: homeDir}
}

// SpaceDir returns `<homeDir>/spaces/<spaceID>`.
func (s *SpaceService) SpaceDir(spaceID string) string {
	return filepath.Join(s.homeDir, "spaces", spaceID)
}

// Create creates a new task space in SQLite and initializes its disk directory
// (`context.md`, `meta.json`, `artifacts/`).
func (s *SpaceService) Create(ctx context.Context, name, goal, color string, projects []string, coordinatorSessionID string) (store.TaskSpace, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return store.TaskSpace{}, errors.New("space name is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UnixMilli()
	id := "spc_" + uuid.NewString()[:8]
	rev := hashRevision("")
	sp := store.TaskSpace{
		ID:              id,
		Name:            name,
		Color:           color,
		Goal:            strings.TrimSpace(goal),
		Projects:        projects,
		ContextRevision: rev,
		CreatedAtMs:     now,
		UpdatedAtMs:     now,
		LastActiveAtMs:  now,
	}
	sp, err := s.store.CreateSpace(ctx, sp)
	if err != nil {
		return store.TaskSpace{}, err
	}
	if err := s.writeSpaceFilesLocked(sp, ""); err != nil {
		return store.TaskSpace{}, err
	}
	if coordinatorSessionID != "" {
		_ = s.store.LateAbsorb(ctx, coordinatorSessionID, "space:"+sp.ID,
			botctx.SpaceBaselineKey(rev, botctx.HashContextSections(""), sp.Goal))
	}
	return sp, nil
}

// Update updates a space's name, goal, color, or linked projects.
// If byCoordinator is true, absorbs the change into the delivery baseline.
func (s *SpaceService) Update(ctx context.Context, id string, name, goal, color *string, projects []string, setProjects bool, coordinatorSessionID string, byCoordinator bool) (store.TaskSpace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sp, err := s.store.GetSpace(ctx, id)
	if err != nil {
		return store.TaskSpace{}, err
	}
	if sp == nil {
		return store.TaskSpace{}, fmt.Errorf("space %q not found", id)
	}
	if name != nil && strings.TrimSpace(*name) != "" {
		sp.Name = strings.TrimSpace(*name)
	}
	if goal != nil {
		sp.Goal = strings.TrimSpace(*goal)
	}
	if color != nil {
		sp.Color = strings.TrimSpace(*color)
	}
	if setProjects {
		sp.Projects = projects
	}

	doc, _ := s.readContextLocked(*sp)
	updated, err := s.store.UpdateSpace(ctx, *sp)
	if err != nil {
		return store.TaskSpace{}, err
	}
	if err := s.writeSpaceFilesLocked(updated, doc.Summary); err != nil {
		return store.TaskSpace{}, err
	}
	if byCoordinator && coordinatorSessionID != "" {
		_ = s.store.LateAbsorb(ctx, coordinatorSessionID, "space:"+updated.ID,
			botctx.SpaceBaselineKey(doc.Revision, botctx.HashContextSections(doc.Summary), updated.Goal))
	}
	return updated, nil
}

// ReadContext reads `<spaceDir>/context.md` and returns its parsed goal, summary, and revision.
func (s *SpaceService) ReadContext(ctx context.Context, spaceID string) (*SpaceContextDocument, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sp, err := s.store.GetSpace(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if sp == nil {
		return nil, fmt.Errorf("space %q not found", spaceID)
	}
	return s.readContextLocked(*sp)
}

// WriteContext updates `context.md` with optimistic revision locking.
// Accepts either a full `summary` replacement or section-level patches (`sections`).
// If byCoordinator is true, absorbs the new revision into bot_delivery_baseline.
func (s *SpaceService) WriteContext(
	ctx context.Context,
	spaceID string,
	expectedRevision string,
	summary *string,
	sections []SpaceSectionPatch,
	coordinatorSessionID string,
	byCoordinator bool,
) (*SpaceContextDocument, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sp, err := s.store.GetSpace(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if sp == nil {
		return nil, fmt.Errorf("space %q not found", spaceID)
	}
	cur, err := s.readContextLocked(*sp)
	if err != nil {
		return nil, err
	}
	if expectedRevision != "" && expectedRevision != cur.Revision {
		return nil, ErrSpaceContextConflict
	}

	nextSummary := cur.Summary
	if summary != nil {
		nextSummary = strings.TrimSpace(*summary)
	} else if len(sections) > 0 {
		nextSummary = applySectionPatches(cur.Summary, sections)
	}
	if len([]rune(nextSummary)) > SpaceContextSummaryMax {
		return nil, fmt.Errorf("context.md summary exceeds %d characters", SpaceContextSummaryMax)
	}

	newRev := hashRevision(nextSummary)
	sp.ContextRevision = newRev
	updated, err := s.store.UpdateSpace(ctx, *sp)
	if err != nil {
		return nil, err
	}
	if err := s.writeSpaceFilesLocked(updated, nextSummary); err != nil {
		return nil, err
	}
	if byCoordinator && coordinatorSessionID != "" {
		_ = s.store.LateAbsorb(ctx, coordinatorSessionID, "space:"+updated.ID,
			botctx.SpaceBaselineKey(newRev, botctx.HashContextSections(nextSummary), updated.Goal))
	}
	return &SpaceContextDocument{
		SpaceID:  updated.ID,
		Goal:     updated.Goal,
		Summary:  nextSummary,
		Revision: newRev,
		SpaceDir: s.SpaceDir(updated.ID),
	}, nil
}

// Snapshots reads all spaces and their current on-disk context.md state for delta computation.
func (s *SpaceService) Snapshots(ctx context.Context) ([]botctx.SpaceContextSnapshot, error) {
	spaces, err := s.store.ListSpaces(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]botctx.SpaceContextSnapshot, 0, len(spaces))
	for _, sp := range spaces {
		doc, err := s.readContextLocked(sp)
		if err != nil {
			out = append(out, botctx.SpaceContextSnapshot{
				Space:    sp,
				Revision: sp.ContextRevision,
				Sections: map[string]string{},
			})
			continue
		}
		out = append(out, botctx.SpaceContextSnapshot{
			Space:    sp,
			Revision: doc.Revision,
			Sections: botctx.HashContextSections(doc.Summary),
		})
	}
	return out, nil
}

// Highlights builds SpaceHighlightView entries for handoff headers.
func (s *SpaceService) Highlights(ctx context.Context, tasks []store.AssignmentTask) ([]botctx.SpaceHighlightView, error) {
	spaces, err := s.store.ListSpaces(ctx)
	if err != nil {
		return nil, err
	}
	hasOpen := make(map[string]bool)
	for _, t := range tasks {
		if t.Status.IsOpen() && t.SpaceID != "" {
			hasOpen[t.SpaceID] = true
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]botctx.SpaceHighlightView, 0, len(spaces))
	for _, sp := range spaces {
		doc, _ := s.readContextLocked(sp)
		summary := ""
		rev := sp.ContextRevision
		if doc != nil {
			summary = doc.Summary
			rev = doc.Revision
		}
		sumCopy := summary
		out = append(out, botctx.SpaceHighlightView{
			SpaceID:        sp.ID,
			Name:           sp.Name,
			HasOpenTasks:   hasOpen[sp.ID],
			LastActiveAtMs: sp.LastActiveAtMs,
			Goal:           sp.Goal,
			Revision:       rev,
			Excerpt: func(maxChars int) string {
				return SectionCutExcerpt(sumCopy, maxChars)
			},
		})
	}
	return out, nil
}

// SectionCutExcerpt truncates a context.md summary cleanly on `## ` section boundaries.
func SectionCutExcerpt(summary string, maxChars int) string {
	summary = strings.TrimSpace(summary)
	if summary == "" || maxChars <= 0 {
		return ""
	}
	if len([]rune(summary)) <= maxChars {
		return summary
	}
	blocks := splitMarkdownSections(summary)
	var kept []string
	used := 0
	for _, b := range blocks {
		n := len([]rune(b))
		sep := 0
		if len(kept) > 0 {
			sep = 2
		}
		if used+sep+n > maxChars {
			if len(kept) == 0 && maxChars > 20 {
				runes := []rune(b)
				return string(runes[:maxChars-1]) + "…"
			}
			break
		}
		kept = append(kept, b)
		used += sep + n
	}
	return strings.Join(kept, "\n\n")
}

func splitMarkdownSections(summary string) []string {
	lines := strings.Split(strings.ReplaceAll(summary, "\r\n", "\n"), "\n")
	var sections []string
	var cur []string
	flush := func() {
		if t := strings.TrimSpace(strings.Join(cur, "\n")); t != "" {
			sections = append(sections, t)
		}
		cur = nil
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "## ") && len(cur) > 0 {
			flush()
		}
		cur = append(cur, l)
	}
	flush()
	return sections
}

func (s *SpaceService) readContextLocked(sp store.TaskSpace) (*SpaceContextDocument, error) {
	dir := s.SpaceDir(sp.ID)
	raw, err := os.ReadFile(filepath.Join(dir, "context.md"))
	if errors.Is(err, os.ErrNotExist) {
		rev := hashRevision("")
		return &SpaceContextDocument{
			SpaceID:  sp.ID,
			Goal:     sp.Goal,
			Summary:  "",
			Revision: rev,
			SpaceDir: dir,
		}, nil
	}
	if err != nil {
		return nil, err
	}
	goal, summary := parseContextMD(string(raw))
	if goal == "" {
		goal = sp.Goal
	}
	return &SpaceContextDocument{
		SpaceID:  sp.ID,
		Goal:     goal,
		Summary:  summary,
		Revision: hashRevision(summary),
		SpaceDir: dir,
	}, nil
}

func (s *SpaceService) writeSpaceFilesLocked(sp store.TaskSpace, summary string) error {
	dir := s.SpaceDir(sp.ID)
	if err := os.MkdirAll(filepath.Join(dir, "artifacts"), 0o700); err != nil {
		return err
	}
	metaRaw, err := json.MarshalIndent(sp, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), metaRaw, 0o600); err != nil {
		return err
	}
	content := renderContextMD(sp.Goal, summary)
	return os.WriteFile(filepath.Join(dir, "context.md"), []byte(content), 0o600)
}

func renderContextMD(goal, summary string) string {
	return fmt.Sprintf("<goal>\n%s\n</goal>\n\n<summary>\n%s\n</summary>\n", strings.TrimSpace(goal), strings.TrimSpace(summary))
}

func parseContextMD(raw string) (goal, summary string) {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	if s, e := strings.Index(raw, "<goal>"), strings.Index(raw, "</goal>"); s >= 0 && e > s {
		goal = strings.TrimSpace(raw[s+len("<goal>") : e])
	}
	if s, e := strings.Index(raw, "<summary>"), strings.Index(raw, "</summary>"); s >= 0 && e > s {
		summary = strings.TrimSpace(raw[s+len("<summary>") : e])
	} else if goal == "" {
		summary = strings.TrimSpace(raw)
	}
	return goal, summary
}

func applySectionPatches(existing string, patches []SpaceSectionPatch) string {
	type sec struct {
		heading string
		body    string
	}
	var preamble []string
	var ordered []sec
	indexByHeading := make(map[string]int)

	for _, line := range strings.Split(strings.ReplaceAll(existing, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "## ") {
			h := strings.TrimSpace(strings.TrimPrefix(line, "## "))
			indexByHeading[h] = len(ordered)
			ordered = append(ordered, sec{heading: h})
			continue
		}
		if len(ordered) == 0 {
			preamble = append(preamble, line)
		} else {
			if ordered[len(ordered)-1].body != "" {
				ordered[len(ordered)-1].body += "\n"
			}
			ordered[len(ordered)-1].body += line
		}
	}
	for i := range ordered {
		ordered[i].body = strings.TrimSpace(ordered[i].body)
	}

	for _, p := range patches {
		h := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(p.Heading), "## "))
		if h == "" {
			continue
		}
		if idx, ok := indexByHeading[h]; ok {
			ordered[idx].body = strings.TrimSpace(p.Content)
		} else {
			indexByHeading[h] = len(ordered)
			ordered = append(ordered, sec{heading: h, body: strings.TrimSpace(p.Content)})
		}
	}

	var parts []string
	if pre := strings.TrimSpace(strings.Join(preamble, "\n")); pre != "" {
		parts = append(parts, pre)
	}
	for _, s := range ordered {
		if s.body == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("## %s\n%s", s.heading, s.body))
	}
	return strings.Join(parts, "\n\n")
}

func hashRevision(summary string) string {
	h := sha256.Sum256([]byte(strings.TrimSpace(summary)))
	return hex.EncodeToString(h[:])
}
