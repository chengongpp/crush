package botctx

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/crush/internal/bot/store"
)

const (
	MaxDetailedHandoffSpaces = 4
	LastSectionReserveRatio  = 0.25

	HandoffPreamble       = "这是主对话分段后的交接头，写给接着工作的 Bot。压缩不结束任何任务：不要从头开始，不要重新确认已经定下的事。"
	HandoffRetrievalHint  = "更早的原话和细节没有放进这里，用 conversation_search 查找，需要整段原文时用 conversation_read 读取。"
	HandoffSummaryCutNote = "（交接摘要超出份额，这里的内容已截断；细节用 conversation_search 查找。）"
	HandoffStatusCutNote  = "（状态超出份额，已截断。）"
	HandoffNoOpenTasks    = "（没有未结任务）"
	HandoffNoOpenSpaces   = "（没有有未结任务的事项）"
	HandoffNoSummary      = "（没有交接摘要）"
	HandoffResetNoSummary = "（上下文已由用户重置，没有交接摘要）"
	HandoffLedgerUnread   = "（这次没读到账本，用 working_state list 读现行条目。）"
	HandoffStatusUnread   = "## 任务状态快照\n（这次没读到任务状态，下一轮的状态更新会列出全部任务。）"
	HandoffSpacesUnread   = "（这次没读到事项要点，需要时用 bot_task_space_context_read 读对应事项。）"
	HandoffTimeUnread     = "（这次没读到时间线索。）"
)

// SpaceHighlightView provides one space's open-task metadata and section-cut excerpt helper.
type SpaceHighlightView struct {
	SpaceID        string
	Name           string
	HasOpenTasks   bool
	LastActiveAtMs int64
	Goal           string
	Revision       string
	Excerpt        func(maxChars int) string
}

// HandoffMaterial holds the non-summary data rendered into a segment handoff header.
type HandoffMaterial struct {
	LedgerSection      WorkingStateHeaderSection
	StatusLines        []string
	StatusCutoffAtMs   int64
	Spaces             []SpaceHighlightView
	SegmentStartedAtMs int64
	LastTurnAtMs       int64
	Unread             map[string]bool // "ledger" | "status" | "spaces"
}

// HandoffRenderInput configures RenderHandoffHeader.
type HandoffRenderInput struct {
	Sections       []SummarySection
	Material       HandoffMaterial
	Shares         SegmentRebuildShares
	NoSummaryNote  string
	ResetNote      string
	Incidents      string
	NoteUnreadable bool
}

// RenderedHandoffHeader contains the formatted `<bot-handoff>` text and metrics.
type RenderedHandoffHeader struct {
	Summary         string
	SummaryTokens   int
	LedgerTokens    int
	StatusTokens    int
	SpacesTokens    int
	LedgerTruncated int
	LedgerShownIDs  []string
}

// RenderHandoffHeader faithfully renders Bunny's `<bot-handoff>` header:
//   - Summary fitted to Shares.Summary (reserving up to 25% for `检索线索`)
//   - Ledger section (already fitted to Shares.Ledger)
//   - Task status snapshot fitted to Shares.Status
//   - Top 4 open spaces with section-cut context.md excerpts + others named (Shares.Spaces)
//   - Retrieval hint, time clues, and optional ResetNote / Incidents sections.
func RenderHandoffHeader(in HandoffRenderInput) RenderedHandoffHeader {
	unread := func(key string) bool {
		return in.NoteUnreadable && in.Material.Unread[key]
	}

	ledgerSec := in.Material.LedgerSection
	if unread("ledger") {
		ledgerSec.Text = HandoffLedgerUnread
	}

	var statusText string
	var statusTokens int
	if unread("status") {
		statusText = HandoffStatusUnread
		statusTokens = EstimateTokens(statusText)
	} else {
		statusText, statusTokens = renderHandoffStatus(in.Material, in.Shares.Status)
	}

	var spacesText string
	var spacesTokens int
	if unread("spaces") {
		spacesText = HandoffSpacesUnread
		spacesTokens = EstimateTokens(spacesText)
	} else {
		spacesText, spacesTokens = renderHandoffSpaces(in.Material.Spaces, in.Shares.Spaces)
	}

	timeLine := fmt.Sprintf("本段开始：%s", FormatHandoffTime(in.Material.SegmentStartedAtMs))
	if in.Material.LastTurnAtMs > 0 {
		timeLine += fmt.Sprintf("；上一轮：%s", FormatHandoffTime(in.Material.LastTurnAtMs))
	}

	compose := func(summaryBody string, includeSections bool) string {
		parts := []string{
			"<bot-handoff>",
			HandoffPreamble,
			"",
			"## 交接摘要",
			summaryBody,
		}
		if includeSections {
			parts = append(parts,
				"",
				"## 账本现行条目",
				ledgerSec.Text,
				"",
				statusText,
				"",
				"## 事项要点",
				spacesText,
				"",
				"## 检索提示",
				HandoffRetrievalHint,
				"",
				"## 时间线索",
				timeLine,
			)
			if strings.TrimSpace(in.ResetNote) != "" {
				parts = append(parts, "", "## 重置说明", strings.TrimSpace(in.ResetNote))
			}
			if strings.TrimSpace(in.Incidents) != "" {
				parts = append(parts, "", "## 异常说明", strings.TrimSpace(in.Incidents))
			}
		}
		parts = append(parts, "</bot-handoff>")
		return strings.Join(parts, "\n")
	}

	scaffold := EstimateTokens(compose("", false))
	noSummary := in.NoSummaryNote
	if noSummary == "" {
		noSummary = HandoffNoSummary
	}
	var summaryText string
	var summaryTokens int
	if len(in.Sections) == 0 {
		summaryText = noSummary
		summaryTokens = EstimateTokens(summaryText)
	} else {
		summaryText, summaryTokens = fitHandoffSummary(in.Sections, max(0, in.Shares.Summary-scaffold))
	}

	return RenderedHandoffHeader{
		Summary:         compose(summaryText, true),
		SummaryTokens:   summaryTokens,
		LedgerTokens:    EstimateTokens(ledgerSec.Text),
		StatusTokens:    statusTokens,
		SpacesTokens:    spacesTokens,
		LedgerTruncated: ledgerSec.Truncated,
		LedgerShownIDs:  ledgerSec.EntryIDs,
	}
}

func renderHandoffStatus(mat HandoffMaterial, share int) (string, int) {
	cutoff := mat.StatusCutoffAtMs
	if cutoff == 0 {
		cutoff = mat.SegmentStartedAtMs
	}
	lines := []string{fmt.Sprintf("## 任务状态快照（截至 %s）", FormatHandoffTime(cutoff))}
	if len(mat.StatusLines) > 0 {
		lines = append(lines, mat.StatusLines...)
	} else {
		lines = append(lines, HandoffNoOpenTasks)
	}
	return fitLinesWithin(lines, share, HandoffStatusCutNote)
}

func renderHandoffSpaces(spaces []SpaceHighlightView, share int) (string, int) {
	var open []SpaceHighlightView
	for _, s := range spaces {
		if s.HasOpenTasks {
			open = append(open, s)
		}
	}
	if len(open) == 0 {
		return HandoffNoOpenSpaces, EstimateTokens(HandoffNoOpenSpaces)
	}
	slices.SortFunc(open, func(a, b SpaceHighlightView) int {
		if a.LastActiveAtMs > b.LastActiveAtMs {
			return -1
		}
		if a.LastActiveAtMs < b.LastActiveAtMs {
			return 1
		}
		return strings.Compare(a.SpaceID, b.SpaceID)
	})

	detailed := open
	var others []SpaceHighlightView
	if len(open) > MaxDetailedHandoffSpaces {
		detailed = open[:MaxDetailedHandoffSpaces]
		others = open[MaxDetailedHandoffSpaces:]
	}

	othersLine := ""
	if len(others) > 0 {
		names := make([]string, len(others))
		for i, o := range others {
			names[i] = o.Name
		}
		othersLine = "其他事项：" + strings.Join(names, "、")
	}

	avail := share
	if othersLine != "" {
		avail -= EstimateTokens(othersLine)
	}
	perSpace := max(1, avail/len(detailed))

	blocks := make([]string, 0, len(detailed)+1)
	for _, sp := range detailed {
		goal := "没有目标"
		if strings.TrimSpace(sp.Goal) != "" {
			goal = singleLine(sp.Goal, 200)
		}
		headLines := []string{
			fmt.Sprintf("### %s（%s）", sp.Name, sp.SpaceID),
			"目标：" + goal,
		}
		if sp.Revision != "" {
			rev := sp.Revision
			if len(rev) > 8 {
				rev = rev[:8]
			}
			headLines = append(headLines, "context.md 版本："+rev)
		}
		head := strings.Join(headLines, "\n")
		excerptBudget := perSpace - EstimateTokens(head+"\n")
		excerpt := fitSpaceExcerpt(sp, excerptBudget)
		if excerpt != "" {
			blocks = append(blocks, head+"\n"+excerpt)
		} else {
			blocks = append(blocks, head)
		}
	}
	if othersLine != "" {
		blocks = append(blocks, othersLine)
	}
	text := strings.Join(blocks, "\n")
	return text, EstimateTokens(text)
}

func fitSpaceExcerpt(sp SpaceHighlightView, budget int) string {
	if budget <= 0 || sp.Excerpt == nil {
		return ""
	}
	for limit := budget * 4; limit >= 40; limit = limit * 7 / 10 {
		ex := sp.Excerpt(limit)
		if ex == "" || EstimateTokens(ex) <= budget {
			return ex
		}
	}
	return ""
}

// fitHandoffSummary reserves up to 25% of the summary share for the final
// `检索线索` section so search clues survive truncation when the body overflows.
func fitHandoffSummary(sections []SummarySection, share int) (string, int) {
	renderSec := func(s SummarySection) []string {
		return []string{"### " + s.Heading, s.Body}
	}
	var all []string
	for _, s := range sections {
		all = append(all, renderSec(s)...)
	}
	full := strings.Join(all, "\n")
	if len(sections) < 2 || EstimateTokens(full) <= share {
		return fitLinesWithin(all, share, HandoffSummaryCutNote)
	}

	hintsLines := renderSec(sections[len(sections)-1])
	hintsToks := EstimateTokens(strings.Join(hintsLines, "\n"))
	reserve := min(hintsToks, int(float64(share)*LastSectionReserveRatio))

	var headLines []string
	for _, s := range sections[:len(sections)-1] {
		headLines = append(headLines, renderSec(s)...)
	}
	headText, _ := fitLinesWithin(headLines, max(0, share-reserve), HandoffSummaryCutNote)
	tailText, _ := fitLinesWithin(hintsLines, reserve, HandoffSummaryCutNote)
	combined := headText + "\n" + tailText
	return combined, EstimateTokens(combined)
}

func fitLinesWithin(lines []string, share int, cutNote string) (string, int) {
	full := strings.Join(lines, "\n")
	if EstimateTokens(full) <= share {
		return full, EstimateTokens(full)
	}
	var kept []string
	for _, line := range lines {
		cand := append(slices.Clone(kept), line, cutNote)
		if EstimateTokens(strings.Join(cand, "\n")) > share {
			base := append(slices.Clone(kept), cutNote)
			room := share - EstimateTokens(strings.Join(base, "\n"))
			if partial := fitPartialLine(line, room); partial != "" {
				kept = append(kept, partial)
			}
			break
		}
		kept = append(kept, line)
	}
	kept = append(kept, cutNote)
	text := strings.Join(kept, "\n")
	return text, EstimateTokens(text)
}

func fitPartialLine(text string, budget int) string {
	if text == "" || budget <= 0 {
		return ""
	}
	if EstimateTokens(text) <= budget {
		return text
	}
	runes := []rune(text)
	for n := len(runes) / 2; n > 8; n /= 2 {
		cand := string(runes[:n]) + "…"
		if EstimateTokens(cand) <= budget {
			return cand
		}
	}
	return ""
}

// FormatHandoffTime formats unix ms as YYYY-MM-DD HH:MM.
func FormatHandoffTime(ms int64) string {
	return time.UnixMilli(ms).Format("2006-01-02 15:04")
}

// ExtractCarriedSummary extracts the previous `## 交接摘要` body from an existing
// compaction_summary header at index 0 (used by emergency rebuilds when no LLM runs).
func ExtractCarriedSummary(records []store.Message) []SummarySection {
	if len(records) == 0 || records[0].Role != store.RoleCompactionSummary {
		return nil
	}
	text := records[0].TextContent()
	startIdx := strings.Index(text, "## 交接摘要\n")
	if startIdx < 0 {
		return nil
	}
	rest := text[startIdx+len("## 交接摘要\n"):]
	endIdx := len(rest)
	for _, marker := range []string{
		"\n## 账本现行条目",
		"\n## 任务状态快照",
		"\n## 事项要点",
		"\n## 检索提示",
		"\n## 时间线索",
		"\n## 重置说明",
		"\n## 异常说明",
		"\n</bot-handoff>",
	} {
		if idx := strings.Index(rest, marker); idx >= 0 && idx < endIdx {
			endIdx = idx
		}
	}
	body := strings.TrimSpace(rest[:endIdx])
	if body == "" || body == HandoffNoSummary || body == HandoffResetNoSummary {
		return nil
	}
	// Parse `### Heading` subsections if present.
	var secs []SummarySection
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "### ") {
			secs = append(secs, SummarySection{Heading: strings.TrimSpace(strings.TrimPrefix(line, "### "))})
			continue
		}
		if len(secs) > 0 {
			if secs[len(secs)-1].Body != "" {
				secs[len(secs)-1].Body += "\n"
			}
			secs[len(secs)-1].Body += line
		}
	}
	if len(secs) > 0 {
		for i := range secs {
			secs[i].Body = strings.TrimSpace(secs[i].Body)
		}
		return secs
	}
	return []SummarySection{{Heading: "上一段摘要", Body: body}}
}
