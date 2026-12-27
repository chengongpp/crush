package botctx

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/crush/internal/bot/store"
)

// Working-state ledger injection constants matching Bunny's working-state/contracts.ts.
const (
	// ClosedEntryInjectionMs keeps closed entries visible for 7 days.
	ClosedEntryInjectionMs = 7 * 24 * 60 * 60 * 1000
	// FullBlockLedgerTokens caps the ledger inside a full <mcode-state> block.
	FullBlockLedgerTokens = 2_500
	// GlobalConstraintExcerptTokens caps active global constraints injected into task reminders.
	GlobalConstraintExcerptTokens = 500
	// GlobalConstraintsTitle heads the global constraints list in task execution reminders.
	GlobalConstraintsTitle = "用户的现行约束（Bot 的近期约定）："
)

// WorkingStateHeaderSection is the rendered ledger section for a handoff header.
type WorkingStateHeaderSection struct {
	Text      string
	EntryIDs  []string
	Truncated int
	Tokens    int
}

// WorkingStateDeltaLines is the rendered ledger delta for `<mcode-state>`.
type WorkingStateDeltaLines struct {
	Lines     []string
	Delivered map[string]string
}

// IsInjectedWorkingStateEntry returns true for active entries and entries closed
// within the last 7 days. Superseded entries are represented by their replacement.
func IsInjectedWorkingStateEntry(entry store.WorkingStateEntry, nowMs int64) bool {
	if entry.Status == store.LedgerStatusActive {
		return true
	}
	if entry.Status != store.LedgerStatusDone {
		return false
	}
	closedAt := entry.ClosedAtMs
	if closedAt == 0 {
		closedAt = entry.UpdatedAtMs
	}
	return nowMs-closedAt < ClosedEntryInjectionMs
}

func sortEntriesByAge(entries []store.WorkingStateEntry) []store.WorkingStateEntry {
	out := slices.Clone(entries)
	slices.SortFunc(out, func(a, b store.WorkingStateEntry) int {
		if a.CreatedAtMs != b.CreatedAtMs {
			if a.CreatedAtMs < b.CreatedAtMs {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// Truncation tiers cut first-to-last (oldest first within each tier):
// 1. closed entries
// 2. open_question
// 3. context_gap
// 4. correction & constraint
var ledgerTruncationTiers = []func(store.WorkingStateEntry) bool{
	func(e store.WorkingStateEntry) bool { return e.Status != store.LedgerStatusActive },
	func(e store.WorkingStateEntry) bool { return e.Kind == store.LedgerKindOpenQuestion },
	func(e store.WorkingStateEntry) bool { return e.Kind == store.LedgerKindContextGap },
	func(e store.WorkingStateEntry) bool { return true },
}

func truncateLedgerByTiers(
	entries []store.WorkingStateEntry,
	fits func(kept []store.WorkingStateEntry, truncated int) bool,
) ([]store.WorkingStateEntry, int) {
	kept := slices.Clone(entries)
	truncated := 0
	for _, tier := range ledgerTruncationTiers {
		for {
			if fits(kept, truncated) {
				return kept, truncated
			}
			victimIdx := -1
			for i, e := range kept {
				if tier(e) {
					victimIdx = i
					break
				}
			}
			if victimIdx < 0 {
				break
			}
			kept = slices.Delete(kept, victimIdx, victimIdx+1)
			truncated++
		}
	}
	return kept, truncated
}

// RenderWorkingStateHeader renders the ledger section of a handoff header within
// budgetTokens using Bunny's tiered truncation rules.
func RenderWorkingStateHeader(entries []store.WorkingStateEntry, nowMs int64, budgetTokens int) WorkingStateHeaderSection {
	var injected []store.WorkingStateEntry
	for _, e := range entries {
		if IsInjectedWorkingStateEntry(e, nowMs) {
			injected = append(injected, e)
		}
	}
	injected = sortEntriesByAge(injected)

	kept, truncated := truncateLedgerByTiers(injected, func(candidates []store.WorkingStateEntry, cut int) bool {
		return EstimateTokens(LedgerHeaderText(candidates, cut)) <= budgetTokens
	})
	text := LedgerHeaderText(kept, truncated)
	ids := make([]string, len(kept))
	for i, e := range kept {
		ids[i] = e.ID
	}
	return WorkingStateHeaderSection{
		Text:      text,
		EntryIDs:  ids,
		Truncated: truncated,
		Tokens:    EstimateTokens(text),
	}
}

// WorkingStateDeliveryKey computes the stable fingerprint compared against
// bot_delivery_baseline. Confirming an inferred entry does not alter this key.
func WorkingStateDeliveryKey(entry store.WorkingStateEntry) string {
	raw, _ := json.Marshal([]any{
		string(entry.Status),
		string(entry.CloseReason),
		entry.CloseNote,
		string(entry.Kind),
		entry.Scope,
		entry.Text,
		entry.Replaces,
		entry.ExpiresAtMs,
	})
	return string(raw)
}

// RenderWorkingStateDelta renders ledger lines for `<mcode-state>`.
//   - If delivered == nil (full mode): lists all injected entries up to fullBudgetTokens
//     (default FullBlockLedgerTokens = 2500), recording all entries in Delivered.
//   - If delivered != nil (delta mode): emits only changes the Bot did not make itself
//     (user edits/closures, expiries, compactor entries not yet in a handoff header).
//     Bot's own writes (`updated_by == "front"`) advance the baseline silently.
func RenderWorkingStateDelta(
	entries []store.WorkingStateEntry,
	nowMs int64,
	delivered map[string]string,
	fullBudgetTokens int,
) WorkingStateDeltaLines {
	if fullBudgetTokens <= 0 {
		fullBudgetTokens = FullBlockLedgerTokens
	}
	if delivered == nil {
		return renderFullLedger(entries, nowMs, fullBudgetTokens)
	}
	nextDelivered := make(map[string]string)
	var lines []string
	for _, entry := range sortEntriesByAge(entries) {
		key := WorkingStateDeliveryKey(entry)
		if delivered[entry.ID] == key {
			continue
		}
		nextDelivered[entry.ID] = key
		if !IsInjectedWorkingStateEntry(entry, nowMs) {
			continue
		}
		silent := entry.UpdatedBy == store.LedgerActorFront ||
			(entry.UpdatedBy == store.LedgerActorCompactor && entry.HandoffAtMs > 0)
		if silent {
			continue
		}
		if line := LedgerDeltaLine(entry, false); line != "" {
			lines = append(lines, line)
		}
	}
	return WorkingStateDeltaLines{Lines: lines, Delivered: nextDelivered}
}

func renderFullLedger(entries []store.WorkingStateEntry, nowMs int64, budgetTokens int) WorkingStateDeltaLines {
	delivered := make(map[string]string, len(entries))
	var listed []store.WorkingStateEntry
	for _, e := range entries {
		delivered[e.ID] = WorkingStateDeliveryKey(e)
		if IsInjectedWorkingStateEntry(e, nowMs) {
			listed = append(listed, e)
		}
	}
	listed = sortEntriesByAge(listed)

	linesOf := func(kept []store.WorkingStateEntry, cut int) []string {
		out := make([]string, 0, len(kept)+1)
		for _, e := range kept {
			if line := LedgerDeltaLine(e, true); line != "" {
				out = append(out, line)
			}
		}
		if cut > 0 {
			out = append(out, LedgerOmittedLine(cut))
		}
		return out
	}

	kept, truncated := truncateLedgerByTiers(listed, func(candidates []store.WorkingStateEntry, cut int) bool {
		return EstimateTokens(strings.Join(linesOf(candidates, cut), "\n")) <= budgetTokens
	})
	return WorkingStateDeltaLines{
		Lines:     linesOf(kept, truncated),
		Delivered: delivered,
	}
}

// RenderGlobalConstraintExcerpt renders active global `constraint` entries
// newest-first up to maxTokens (default 500) for delegated tasks' execution reminders.
// Corrections, open_questions, and space-scoped entries stay with the coordinator.
func RenderGlobalConstraintExcerpt(entries []store.WorkingStateEntry, maxTokens int) []string {
	if maxTokens <= 0 {
		maxTokens = GlobalConstraintExcerptTokens
	}
	var candidates []store.WorkingStateEntry
	for _, e := range entries {
		if e.Status == store.LedgerStatusActive && e.Scope == "global" && e.Kind == store.LedgerKindConstraint {
			candidates = append(candidates, e)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	// Newest first.
	slices.SortFunc(candidates, func(a, b store.WorkingStateEntry) int {
		if a.CreatedAtMs != b.CreatedAtMs {
			if a.CreatedAtMs > b.CreatedAtMs {
				return -1
			}
			return 1
		}
		return strings.Compare(b.ID, a.ID)
	})

	tokens := EstimateTokens(GlobalConstraintsTitle)
	var lines []string
	for _, e := range candidates {
		line := GlobalConstraintLine(e)
		cost := EstimateTokens("\n" + line)
		if tokens+cost > maxTokens {
			continue
		}
		tokens += cost
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return nil
	}
	return append([]string{GlobalConstraintsTitle}, lines...)
}

// --- Text formatting helpers matching coordinator-text/state-block.ts ---

var ledgerKindLabel = map[store.WorkingStateKind]string{
	store.LedgerKindCorrection:   "纠正",
	store.LedgerKindConstraint:   "约束",
	store.LedgerKindOpenQuestion: "待答问题",
	store.LedgerKindContextGap:   "待写进 context.md 的决定",
}

var ledgerCloseLabel = map[store.WorkingStateCloseReason]string{
	store.LedgerCloseDone:      "已完成",
	store.LedgerCloseAnswered:  "已回答",
	store.LedgerCloseWithdrawn: "已撤回",
	store.LedgerCloseExpired:   "已到期",
}

var ledgerNoteLabel = map[store.WorkingStateCloseReason]string{
	store.LedgerCloseDone:      "说明",
	store.LedgerCloseAnswered:  "回答",
	store.LedgerCloseWithdrawn: "撤回原因",
	store.LedgerCloseExpired:   "说明",
}

var ledgerClosedByLabel = map[store.WorkingStateActor]string{
	store.LedgerActorUser:      "用户关闭",
	store.LedgerActorSystem:    "到期自动关闭",
	store.LedgerActorCompactor: "整理对话时关闭",
	store.LedgerActorFront:     "你关闭",
}

// FormatLedgerLocalTime formats unix ms as YYYY-MM-DD HH:MM local time.
func FormatLedgerLocalTime(ms int64) string {
	return time.UnixMilli(ms).Format("2006-01-02 15:04")
}

// GlobalConstraintLine formats a global constraint entry for a task execution reminder.
func GlobalConstraintLine(e store.WorkingStateEntry) string {
	if e.ExpiresAtMs > 0 {
		return fmt.Sprintf("- %s（到期 %s）", e.Text, FormatLedgerLocalTime(e.ExpiresAtMs))
	}
	return fmt.Sprintf("- %s", e.Text)
}

// LedgerOmittedLine formats the overflow count note.
func LedgerOmittedLine(count int) string {
	return fmt.Sprintf("另有 %d 条因篇幅没有列出，用 working_state list 读全。", count)
}

// FormatLedgerEntry formats one working-state entry as the model reads it.
func FormatLedgerEntry(e store.WorkingStateEntry) string {
	var details []string
	if e.Status == store.LedgerStatusDone && e.CloseNote != "" {
		reason := e.CloseReason
		if reason == "" {
			reason = store.LedgerCloseDone
		}
		details = append(details, fmt.Sprintf("%s：%s", ledgerNoteLabel[reason], e.CloseNote))
	}
	if strings.HasPrefix(e.Scope, "space:") {
		details = append(details, "事项 "+strings.TrimPrefix(e.Scope, "space:"))
	}
	if e.Replaces != "" {
		details = append(details, "不要再："+e.Replaces)
	}
	if e.ExpiresAtMs > 0 {
		details = append(details, "到期 "+FormatLedgerLocalTime(e.ExpiresAtMs))
	}
	if e.Inferred {
		details = append(details, "推断")
	}
	closedMark := ""
	if e.Status == store.LedgerStatusDone {
		reason := e.CloseReason
		if reason == "" {
			reason = store.LedgerCloseDone
		}
		closedMark = fmt.Sprintf("【已关闭：%s】", ledgerCloseLabel[reason])
	}
	suffix := ""
	if len(details) > 0 {
		suffix = "（" + strings.Join(details, "；") + "）"
	}
	return fmt.Sprintf("[%s] %s%s：%s%s", e.ID, closedMark, ledgerKindLabel[e.Kind], e.Text, suffix)
}

// LedgerHeaderText formats the handoff header ledger section in canonical order.
func LedgerHeaderText(entries []store.WorkingStateEntry, truncated int) string {
	if len(entries) == 0 && truncated == 0 {
		return "近期约定：无。"
	}
	sections := []struct {
		title string
		kinds []store.WorkingStateKind
	}{
		{"纠正与约束", []store.WorkingStateKind{store.LedgerKindCorrection, store.LedgerKindConstraint}},
		{"待答问题", []store.WorkingStateKind{store.LedgerKindOpenQuestion}},
		{"待写进 context.md 的决定", []store.WorkingStateKind{store.LedgerKindContextGap}},
	}
	lines := []string{"近期约定（工作状态账本，按现行版本执行）："}
	for _, sec := range sections {
		var items []store.WorkingStateEntry
		for _, e := range entries {
			if slices.Contains(sec.kinds, e.Kind) {
				items = append(items, e)
			}
		}
		if len(items) == 0 {
			continue
		}
		lines = append(lines, sec.title+"：")
		for _, e := range items {
			lines = append(lines, "- "+FormatLedgerEntry(e))
		}
	}
	if truncated > 0 {
		lines = append(lines, LedgerOmittedLine(truncated))
	}
	return strings.Join(lines, "\n")
}

// LedgerDeltaLine renders one entry line for `<mcode-state>`.
func LedgerDeltaLine(e store.WorkingStateEntry, full bool) string {
	if e.Status == store.LedgerStatusSuperseded {
		return ""
	}
	if full {
		return "- " + FormatLedgerEntry(e)
	}
	if e.Status == store.LedgerStatusDone {
		reason := e.CloseReason
		if reason == "" {
			reason = store.LedgerCloseDone
		}
		note := ""
		if e.CloseNote != "" {
			note = fmt.Sprintf("（%s：%s）", ledgerNoteLabel[reason], e.CloseNote)
		}
		return fmt.Sprintf("- [%s] %s（%s）：%s%s", e.ID, ledgerClosedByLabel[e.UpdatedBy], ledgerCloseLabel[reason], e.Text, note)
	}
	if e.UpdatedBy == store.LedgerActorCompactor {
		return "- 整理对话时写入 " + FormatLedgerEntry(e)
	}
	verb := "用户新增"
	if e.Supersedes != "" {
		verb = fmt.Sprintf("用户修改（替代 %s）", e.Supersedes)
	}
	return fmt.Sprintf("- %s %s", verb, FormatLedgerEntry(e))
}
