package botctx

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/crush/internal/bot/store"
)

// WakeReason identifies why a Bot main conversation turn started.
// Ordered strictly matching Bunny's WAKE_REASON_ORDER.
type WakeReason string

const (
	WakeUser           WakeReason = "user"
	WakeUserAnswer     WakeReason = "user_answer"
	WakeTaskReport     WakeReason = "task_report"
	WakeCron           WakeReason = "cron"
	WakeSelfReminder   WakeReason = "self_reminder"
	WakeBackgroundTask WakeReason = "background_task"
	WakeInbox          WakeReason = "inbox"
	WakePeer           WakeReason = "peer"
)

var wakeReasonOrder = []WakeReason{
	WakeUser,
	WakeUserAnswer,
	WakeTaskReport,
	WakeCron,
	WakeSelfReminder,
	WakeBackgroundTask,
	WakeInbox,
	WakePeer,
}

// RenderWakeLine renders `<wake reasons="..." />` with canonical ordering and deduplication.
func RenderWakeLine(reasons []WakeReason) string {
	present := make(map[WakeReason]bool, len(reasons))
	for _, r := range reasons {
		present[r] = true
	}
	var ordered []string
	for _, r := range wakeReasonOrder {
		if present[r] {
			ordered = append(ordered, string(r))
		}
	}
	if len(ordered) == 0 {
		ordered = []string{string(WakeUser)}
	}
	return fmt.Sprintf(`<wake reasons="%s" />`, strings.Join(ordered, ","))
}

// IsSilenceableOnly reports whether all wake reasons are system-originated and
// eligible for a silent turn completion when no send_to_user delivery occurred.
func IsSilenceableOnly(reasons []WakeReason) bool {
	if len(reasons) == 0 {
		return false
	}
	for _, r := range reasons {
		if r == WakeUser || r == WakeUserAnswer {
			return false
		}
	}
	return true
}

const (
	// MaxTaskRows caps how many task rows a single `<mcode-state>` block lists.
	MaxTaskRows = 10
	// MaxRecentProjects caps how many recent projects appear in a full state block.
	MaxRecentProjects = 8

	taskKeyPrefix    = "task:"
	spaceKeyPrefix   = "space:"
	ledgerKeyPrefix  = "ledger:"
	undeliveredValue = "pending"
)

// SpaceContextSnapshot holds the current on-disk context.md state of a space
// for delta comparison against bot_delivery_baseline.
type SpaceContextSnapshot struct {
	Space    store.TaskSpace
	Revision string
	Sections map[string]string // heading -> sha256 hash of section content
}

// StateBlockInput gathers everything needed to render one turn's hidden
// `<wake>` + `<mcode-state mode="full|delta">` block.
type StateBlockInput struct {
	SessionID           string
	NowMs               int64
	PreviousTurnStartMs int64
	WakeReasons         []WakeReason
	HasBaseline         bool
	Baseline            map[string]string
	Tasks               []store.AssignmentTask
	TasksErr            error
	ReportedTaskIDs     map[string]struct{} // tasks already explained in this turn's <task-report>
	Spaces              []SpaceContextSnapshot
	SpacesErr           error
	Projects            []store.ProjectEntry
	Ledger              []store.WorkingStateEntry
	LedgerErr           error
	RecallPointers      []PrecheckPointer
	RecallErr           error
	OnboardingReminder  string
	MemoryUnreadable    bool
}

// StateBlockOutput holds the rendered hidden delta block and the transactional
// baseline updates to commit once the turn's messages are persisted.
type StateBlockOutput struct {
	Mode            string // "full" | "delta"
	Text            string
	BaselineUpdates map[string]string
	BaselineDeletes []string
}

// RenderStateDeltaBlock faithfully builds Bunny's per-turn hidden canonical
// `<wake>` + `<mcode-state mode="full|delta">` block and computes the exact
// baseline updates to commit on history persistence.
func RenderStateDeltaBlock(in StateBlockInput) StateBlockOutput {
	mode := "delta"
	if !in.HasBaseline {
		mode = "full"
	}
	full := mode == "full"

	updates := make(map[string]string)
	var deletes []string
	var sections []string

	// 1. Time line.
	sections = append(sections, formatStateTimeLine(in.NowMs, in.PreviousTurnStartMs))

	// 2. Spaces & recent projects overview (full mode only).
	if full {
		if in.SpacesErr != nil {
			sections = append(sections, "事项和近期项目：这一轮读不出，读得出后补上")
		} else {
			sections = append(sections, renderSpacesOverview(in.Spaces, in.Tasks, in.TasksErr))
			sections = append(sections, renderRecentProjects(in.Projects, in.NowMs))
		}
	}

	// 3. Tasks section.
	if in.TasksErr != nil {
		sections = append(sections, "任务：这一轮读不出，读得出后补上")
	} else {
		taskLines, taskUpdates, taskDeletes := renderTaskDelta(in, full)
		for k, v := range taskUpdates {
			updates[taskKeyPrefix+k] = v
		}
		for _, k := range taskDeletes {
			deletes = append(deletes, taskKeyPrefix+k)
		}
		if len(taskLines) > 0 {
			sections = append(sections, "任务：\n"+strings.Join(taskLines, "\n"))
		} else if full {
			sections = append(sections, "任务：\n无")
		}
	}

	// 4. Working-state ledger section.
	if in.LedgerErr != nil {
		sections = append(sections, "近期约定：账本暂时读不出，读得出后补上；需要时用 working_state list 读现行条目")
	} else {
		var delivered map[string]string
		if !full {
			delivered = make(map[string]string)
			for k, v := range in.Baseline {
				if strings.HasPrefix(k, ledgerKeyPrefix) {
					delivered[strings.TrimPrefix(k, ledgerKeyPrefix)] = v
				}
			}
		}
		res := RenderWorkingStateDelta(in.Ledger, in.NowMs, delivered, FullBlockLedgerTokens)
		for id, fp := range res.Delivered {
			updates[ledgerKeyPrefix+id] = fp
		}
		if len(res.Lines) > 0 {
			sections = append(sections, "近期约定：\n"+strings.Join(res.Lines, "\n"))
		} else if full {
			sections = append(sections, "近期约定：\n无")
		}
	}

	// 5. Space context.md external edits.
	if in.SpacesErr != nil {
		sections = append(sections, "事项简报 context.md：这一轮读不出，读得出后补上")
	} else {
		ctxLines, ctxUpdates := renderContextDelta(in.Spaces, in.Baseline, full)
		for id, fp := range ctxUpdates {
			updates[spaceKeyPrefix+id] = fp
		}
		if len(ctxLines) > 0 {
			sections = append(sections, "事项简报 context.md：\n"+strings.Join(ctxLines, "\n"))
		}
	}

	// 6. Zero-LLM recall precheck pointers.
	if in.RecallErr != nil {
		sections = append(sections, "可能相关的早前对话：这一轮读不出，需要时用 conversation_search 查")
	} else if len(in.RecallPointers) > 0 {
		sections = append(sections, RenderPrecheckPointers(in.RecallPointers))
	}

	// 7. Memory readability notice.
	if in.MemoryUnreadable {
		sections = append(sections, "记忆：这一轮读不出，读得出后补上")
	}

	var sb strings.Builder
	sb.WriteString(RenderWakeLine(in.WakeReasons))
	sb.WriteString("\n\n")
	fmt.Fprintf(&sb, "<mcode-state mode=\"%s\">\n", mode)
	sb.WriteString(strings.Join(sections, "\n\n"))
	sb.WriteString("\n</mcode-state>")
	if strings.TrimSpace(in.OnboardingReminder) != "" {
		sb.WriteString("\n\n<system-reminder>\n")
		sb.WriteString(strings.TrimSpace(in.OnboardingReminder))
		sb.WriteString("\n</system-reminder>")
	}

	return StateBlockOutput{
		Mode:            mode,
		Text:            sb.String(),
		BaselineUpdates: updates,
		BaselineDeletes: deletes,
	}
}

// --- Task Delta & Snapshot Rendering ---

type taskRowCandidate struct {
	sessionID   string
	priority    int // 0=attention, 1=error, 2=ended, 3=running
	category    string
	updatedAtMs int64
	line        string
	fingerprint string
}

// TaskFingerprint produces the deterministic state string stored in bot_delivery_baseline.
func TaskFingerprint(t store.AssignmentTask) string {
	switch t.Status {
	case store.TaskStatusRunning:
		if t.StalledReason != "" {
			return "running:stalled:" + t.StalledReason
		}
		return "running"
	case store.TaskStatusQueued:
		return "queued"
	case store.TaskStatusWaitingApproval:
		return "attention:waiting_approval"
	case store.TaskStatusWaitingAnswer:
		return "attention:waiting_answer"
	case store.TaskStatusReviewing:
		return "reviewing"
	case store.TaskStatusStopped:
		return "stopped:" + t.StopBy
	case store.TaskStatusError:
		return "error:" + t.LastError
	default:
		return fmt.Sprintf("ended:%s:%s:%s", t.Status, t.CloseBy, t.CloseReason)
	}
}

func renderTaskDelta(in StateBlockInput, full bool) (lines []string, updates map[string]string, deletes []string) {
	updates = make(map[string]string)
	spaceNames := make(map[string]string, len(in.Spaces))
	for _, s := range in.Spaces {
		spaceNames[s.Space.ID] = s.Space.Name
	}

	var candidates []taskRowCandidate
	seenIDs := make(map[string]struct{}, len(in.Tasks))

	for _, t := range in.Tasks {
		seenIDs[t.SessionID] = struct{}{}
		fp := TaskFingerprint(t)
		prev, hadPrev := in.Baseline[taskKeyPrefix+t.SessionID]

		if !full && hadPrev && prev == fp {
			continue
		}

		// Silent absorption rules matching Bunny's task-delta.ts:
		// 1. Tasks already explained in this turn's <task-report> absorb silently.
		if _, reported := in.ReportedTaskIDs[t.SessionID]; reported {
			updates[t.SessionID] = fp
			continue
		}
		// 2. Full mode skips tasks closed before the previous turn started.
		if full && !t.Status.IsOpen() && in.PreviousTurnStartMs > 0 && t.ClosedAtMs > 0 && t.ClosedAtMs < in.PreviousTurnStartMs {
			updates[t.SessionID] = fp
			continue
		}
		// 3. In delta mode, Bunny's own newly dispatched running/queued tasks and
		//    its own cancellations/takeovers absorb silently.
		if !full && !hadPrev && t.AssignerSessionID == in.SessionID &&
			(t.Status == store.TaskStatusRunning || t.Status == store.TaskStatusQueued) {
			updates[t.SessionID] = fp
			continue
		}
		if !full && t.CloseBy == "coordinator" &&
			(t.Status == store.TaskStatusCancelled || t.Status == store.TaskStatusTakenOver) {
			updates[t.SessionID] = fp
			continue
		}

		prio, cat, line := formatTaskDeltaRow(t, spaceNames[t.SpaceID], prev, hadPrev)
		candidates = append(candidates, taskRowCandidate{
			sessionID:   t.SessionID,
			priority:    prio,
			category:    cat,
			updatedAtMs: t.UpdatedAtMs,
			line:        line,
			fingerprint: fp,
		})
	}

	// Detect archived/deleted tasks that were previously in baseline.
	if !full {
		for k := range in.Baseline {
			if !strings.HasPrefix(k, taskKeyPrefix) {
				continue
			}
			sid := strings.TrimPrefix(k, taskKeyPrefix)
			if _, ok := seenIDs[sid]; !ok {
				deletes = append(deletes, sid)
				candidates = append(candidates, taskRowCandidate{
					sessionID: sid,
					priority:  2,
					category:  "刚结束",
					line:      fmt.Sprintf("- [已关闭] %s（任务已归档或删除）", sid),
				})
			}
		}
	}

	// Sort by priority (attention > error > ended > running), then most recently updated.
	slices.SortFunc(candidates, func(a, b taskRowCandidate) int {
		if a.priority != b.priority {
			return a.priority - b.priority
		}
		if a.updatedAtMs > b.updatedAtMs {
			return -1
		}
		if a.updatedAtMs < b.updatedAtMs {
			return 1
		}
		return strings.Compare(a.sessionID, b.sessionID)
	})

	if len(candidates) <= MaxTaskRows {
		for _, c := range candidates {
			lines = append(lines, c.line)
			if c.fingerprint != "" {
				updates[c.sessionID] = c.fingerprint
			}
		}
		return lines, updates, deletes
	}

	// Cap at MaxTaskRows and mark overflow tasks as `pending` so subsequent turns deliver them.
	for _, c := range candidates[:MaxTaskRows] {
		lines = append(lines, c.line)
		if c.fingerprint != "" {
			updates[c.sessionID] = c.fingerprint
		}
	}
	overflow := candidates[MaxTaskRows:]
	counts := make(map[string]int)
	var catOrder []string
	for _, c := range overflow {
		if c.fingerprint != "" {
			updates[c.sessionID] = undeliveredValue
		}
		if counts[c.category] == 0 {
			catOrder = append(catOrder, c.category)
		}
		counts[c.category]++
	}
	parts := make([]string, 0, len(catOrder))
	for _, cat := range catOrder {
		parts = append(parts, fmt.Sprintf("%s %d 个", cat, counts[cat]))
	}
	lines = append(lines, fmt.Sprintf("另有 %d 个任务变化未列出（%s），之后几轮补上", len(overflow), strings.Join(parts, "，")))
	return lines, updates, deletes
}

func formatTaskDeltaRow(t store.AssignmentTask, spaceName, prevFP string, hadPrev bool) (priority int, category, line string) {
	label := ""
	detail := ""
	switch t.Status {
	case store.TaskStatusWaitingApproval:
		priority, category, label = 0, "等你处理", "等你批准"
	case store.TaskStatusWaitingAnswer:
		priority, category, label = 0, "等你处理", "等你处理"
	case store.TaskStatusError:
		priority, category, label = 1, "出错", "出错"
		if t.LastError != "" {
			detail = singleLine(t.LastError, 120)
		}
	case store.TaskStatusStopped:
		priority, category, label = 2, "刚结束", "已中止"
		if t.StopBy == "user" {
			detail = "已停止（用户手动停止，等用户说继续再派）"
		} else {
			detail = "已停止"
		}
	case store.TaskStatusCompleted, store.TaskStatusCancelled, store.TaskStatusTakenOver:
		priority, category = 2, "刚结束"
		switch t.CloseReason {
		case "review_passed":
			label = "已关闭（核对后结案）"
		case "re_reviewed":
			label = "已关闭（Bot 重新核对后结案）"
		case "user_marked":
			label = "已关闭（用户标记完成）"
		case "user_round":
			label = "已关闭（用户完成）"
		case "cancelled":
			label = "已取消"
		case "taken_over":
			label = "已关闭（被接手）"
			if t.SuccessorSessionID != "" {
				detail = "由任务 " + t.SuccessorSessionID + " 接手"
			}
		case "stalled":
			label = "执行中断（长时间无进展，等用户重试、标记完成或取消）"
		default:
			label = "已关闭"
		}
	case store.TaskStatusQueued:
		priority, category, label = 3, "进行中", "排队中"
	case store.TaskStatusReviewing:
		priority, category, label = 3, "进行中", "核对中"
	default: // running
		priority, category = 3, "进行中"
		if t.StalledReason != "" {
			label = "进行中 · 停滞"
			detail = t.StalledReason
		} else if hadPrev && strings.HasPrefix(prevFP, "attention:") {
			label = "已处理，恢复进行中"
		} else if hadPrev && strings.HasPrefix(prevFP, "running:stalled:") {
			label = "有新进展，不再停滞"
		} else {
			label = "进行中"
		}
	}

	parts := []string{fmt.Sprintf("%s（%s）", t.Title, t.SessionID)}
	if spaceName != "" {
		parts = append(parts, "事项："+spaceName)
	}
	if detail != "" {
		parts = append(parts, detail)
	}
	return priority, category, fmt.Sprintf("- [%s] %s", label, strings.Join(parts, " · "))
}

// RenderTaskSnapshot renders the open-task snapshot lines used inside a handoff header.
func RenderTaskSnapshot(tasks []store.AssignmentTask, spaces []store.TaskSpace) []string {
	spaceNames := make(map[string]string, len(spaces))
	for _, s := range spaces {
		spaceNames[s.ID] = s.Name
	}
	var open []taskRowCandidate
	for _, t := range tasks {
		if !t.Status.IsOpen() {
			continue
		}
		prio, cat, line := formatTaskDeltaRow(t, spaceNames[t.SpaceID], "", false)
		open = append(open, taskRowCandidate{
			sessionID:   t.SessionID,
			priority:    prio,
			category:    cat,
			updatedAtMs: t.UpdatedAtMs,
			line:        line,
		})
	}
	slices.SortFunc(open, func(a, b taskRowCandidate) int {
		if a.priority != b.priority {
			return a.priority - b.priority
		}
		if a.updatedAtMs > b.updatedAtMs {
			return -1
		}
		if a.updatedAtMs < b.updatedAtMs {
			return 1
		}
		return strings.Compare(a.sessionID, b.sessionID)
	})
	lines := make([]string, 0, len(open))
	for _, c := range open {
		lines = append(lines, c.line)
	}
	return lines
}

// --- Space Context Delta Rendering ---

type spaceBaselineState struct {
	R string            `json:"r"`
	S map[string]string `json:"s"`
	G string            `json:"g"`
}

// SpaceBaselineKey serializes `{r, s, g}` for bot_delivery_baseline (also used by LateAbsorb).
func SpaceBaselineKey(revision string, sections map[string]string, goal string) string {
	raw, _ := json.Marshal(spaceBaselineState{R: revision, S: sections, G: goal})
	return string(raw)
}

// HashContextSections hashes each `## Heading` section (plus preamble `"开头"`)
// of a space's context.md summary for fine-grained section diffing.
func HashContextSections(summary string) map[string]string {
	sections := make(map[string]string)
	currentHeading := "开头"
	var buf []string
	flush := func() {
		body := strings.TrimSpace(strings.Join(buf, "\n"))
		if body != "" || currentHeading != "开头" {
			h := sha256.Sum256([]byte(body))
			sections[currentHeading] = hex.EncodeToString(h[:8])
		}
	}
	for _, line := range strings.Split(strings.ReplaceAll(summary, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "## ") {
			flush()
			currentHeading = strings.TrimSpace(strings.TrimPrefix(line, "## "))
			buf = nil
			continue
		}
		buf = append(buf, line)
	}
	flush()
	return sections
}

func renderContextDelta(spaces []SpaceContextSnapshot, baseline map[string]string, full bool) ([]string, map[string]string) {
	updates := make(map[string]string)
	var lines []string
	for _, snap := range spaces {
		key := SpaceBaselineKey(snap.Revision, snap.Sections, snap.Space.Goal)
		prevRaw, hadPrev := baseline[spaceKeyPrefix+snap.Space.ID]
		if !full && hadPrev && prevRaw == key {
			continue
		}
		updates[snap.Space.ID] = key
		if full || !hadPrev {
			continue
		}
		var prev spaceBaselineState
		if err := json.Unmarshal([]byte(prevRaw), &prev); err != nil {
			continue
		}
		if prev.G != snap.Space.Goal {
			goal := snap.Space.Goal
			if goal == "" {
				goal = "无"
			}
			lines = append(lines, fmt.Sprintf("- 事项 %s（%s）的目标改为：%s", snap.Space.Name, snap.Space.ID, goal))
		}
		if prev.R != snap.Revision && snap.Revision != "" {
			var changed []string
			for heading, hash := range snap.Sections {
				if prev.S[heading] != hash {
					changed = append(changed, heading)
				}
			}
			for heading := range prev.S {
				if _, ok := snap.Sections[heading]; !ok {
					changed = append(changed, heading)
				}
			}
			slices.Sort(changed)
			revPrefix := snap.Revision
			if len(revPrefix) > 8 {
				revPrefix = revPrefix[:8]
			}
			line := fmt.Sprintf("- 事项 %s（%s）的 context.md 被改过（新版本前缀 %s，不是可写的 revision；写前先 bot_task_space_context_read）",
				snap.Space.Name, snap.Space.ID, revPrefix)
			if len(changed) > 0 {
				line += "，改了：" + strings.Join(changed, "、")
			}
			lines = append(lines, line)
		}
	}
	return lines, updates
}

func renderSpacesOverview(spaces []SpaceContextSnapshot, tasks []store.AssignmentTask, tasksErr error) string {
	if len(spaces) == 0 {
		return "事项：\n无"
	}
	openCount := make(map[string]int)
	if tasksErr == nil {
		for _, t := range tasks {
			if t.Status.IsOpen() {
				openCount[t.SpaceID]++
			}
		}
	}
	lines := []string{"事项："}
	for _, s := range spaces {
		goal := "没有目标。"
		if strings.TrimSpace(s.Space.Goal) != "" {
			goal = fmt.Sprintf("目标是%s。", singleLine(s.Space.Goal, 200))
		}
		projs := "无"
		if len(s.Space.Projects) > 0 {
			projs = strings.Join(s.Space.Projects, "、")
		}
		openStr := ""
		if tasksErr == nil {
			openStr = fmt.Sprintf("未结束的任务 %d 个", openCount[s.Space.ID])
		}
		lines = append(lines, fmt.Sprintf("- %s（%s）：%s关联项目：%s。%s", s.Space.Name, s.Space.ID, goal, projs, openStr))
	}
	return strings.Join(lines, "\n")
}

func renderRecentProjects(projects []store.ProjectEntry, nowMs int64) string {
	if len(projects) == 0 {
		return "近期项目：\n无"
	}
	limit := min(len(projects), MaxRecentProjects)
	lines := []string{"近期项目："}
	for _, p := range projects[:limit] {
		lines = append(lines, fmt.Sprintf("- %s  %s  %s前", p.Name, p.WorkspaceDir, formatStateAge(nowMs-p.LastActiveAtMs)))
	}
	return strings.Join(lines, "\n")
}

var chineseWeekdays = [...]string{"日", "一", "二", "三", "四", "五", "六"}

func formatStateTimeLine(nowMs, previousStartMs int64) string {
	t := time.UnixMilli(nowMs)
	nowStr := fmt.Sprintf("%04d-%02d-%02d 周%s %02d:%02d",
		t.Year(), t.Month(), t.Day(), chineseWeekdays[t.Weekday()], t.Hour(), t.Minute())
	if previousStartMs > 0 && nowMs >= previousStartMs {
		return fmt.Sprintf("现在：%s，距上一轮 %s", nowStr, formatStateAge(nowMs-previousStartMs))
	}
	return fmt.Sprintf("现在：%s", nowStr)
}

func formatStateAge(ms int64) string {
	mins := max(int64(0), ms/60_000)
	if mins < 60 {
		return fmt.Sprintf("%d 分钟", mins)
	}
	if mins < 1440 {
		return fmt.Sprintf("%d 小时", mins/60)
	}
	return fmt.Sprintf("%d 天", mins/1440)
}

func singleLine(s string, maxChars int) string {
	flat := strings.TrimSpace(reWhitespace.ReplaceAllString(s, " "))
	runes := []rune(flat)
	if len(runes) <= maxChars {
		return flat
	}
	return string(runes[:maxChars-1]) + "…"
}
