package botctx

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/crush/internal/bot/store"
	"github.com/google/uuid"
)

// EmergencyRebuildLevel selects how aggressively a zero-LLM emergency rebuild
// strips or externalizes content from the active segment.
type EmergencyRebuildLevel string

const (
	LevelStandard EmergencyRebuildLevel = "standard"
	LevelImage    EmergencyRebuildLevel = "image"
	LevelTight    EmergencyRebuildLevel = "tight"
	LevelSafety   EmergencyRebuildLevel = "safety"
)

// FailureClassification categorizes a turn error for emergency rebuild eligibility.
type FailureClassification struct {
	Recoverable bool
	AllowResend bool
	Category    string
	ErrorCode   int
	Excerpt     string
	Level       EmergencyRebuildLevel
}

// ClassifyTurnFailure faithfully mirrors Bunny's turn-failure-classification.ts:
// skips environmental/auth/rate-limit/abort errors and maps recoverable provider
// failures to one of the four rebuild levels (standard, image, tight, safety).
func ClassifyTurnFailure(err error, statusCode int) FailureClassification {
	if err == nil {
		return FailureClassification{}
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	excerpt := singleLine(msg, 200)

	// Non-recoverable environmental errors.
	if statusCode == 401 || statusCode == 403 || statusCode == 404 || statusCode == 429 || statusCode == 529 ||
		strings.Contains(lower, "context canceled") || strings.Contains(lower, "aborted") ||
		strings.Contains(lower, "unauthorized") || strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "quota") || strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "no such host") || strings.Contains(lower, "deadline exceeded") {
		return FailureClassification{Recoverable: false, Excerpt: excerpt, ErrorCode: statusCode}
	}

	switch {
	case strings.Contains(lower, "context length") || strings.Contains(lower, "too many tokens") ||
		strings.Contains(lower, "context_length_exceeded") || strings.Contains(lower, "prompt is too long") ||
		strings.Contains(lower, "maximum context"):
		return FailureClassification{
			Recoverable: true, Category: "context_overflow", ErrorCode: statusCode, Excerpt: excerpt, Level: LevelStandard,
		}
	case statusCode == 413 || strings.Contains(lower, "request too large") || strings.Contains(lower, "payload too large"):
		return FailureClassification{
			Recoverable: true, Category: "request_too_large", ErrorCode: statusCode, Excerpt: excerpt, Level: LevelImage,
		}
	case strings.Contains(lower, "too many images") || strings.Contains(lower, "image limit") || strings.Contains(lower, "invalid image"):
		return FailureClassification{
			Recoverable: true, Category: "image_limit", ErrorCode: statusCode, Excerpt: excerpt, Level: LevelImage,
		}
	case strings.Contains(lower, "safety") || strings.Contains(lower, "content_filter") || strings.Contains(lower, "content policy"):
		return FailureClassification{
			Recoverable: true, Category: "safety", ErrorCode: statusCode, Excerpt: excerpt, Level: LevelSafety,
		}
	case statusCode == 400 || strings.Contains(lower, "bad request") || strings.Contains(lower, "invalid_request"):
		return FailureClassification{
			Recoverable: true, Category: "bad_request", ErrorCode: statusCode, Excerpt: excerpt, Level: LevelTight,
		}
	case statusCode >= 500 || strings.Contains(lower, "internal server error") || strings.Contains(lower, "overloaded"):
		return FailureClassification{
			Recoverable: true, AllowResend: true, Category: "server_error", ErrorCode: statusCode, Excerpt: excerpt, Level: LevelTight,
		}
	case strings.Contains(lower, "empty response") || strings.Contains(lower, "no text"):
		return FailureClassification{
			Recoverable: true, AllowResend: true, Category: "empty_response", ErrorCode: statusCode, Excerpt: excerpt, Level: LevelTight,
		}
	default:
		return FailureClassification{
			Recoverable: true, AllowResend: true, Category: "unknown", ErrorCode: statusCode, Excerpt: excerpt, Level: LevelTight,
		}
	}
}

const EmergencySafetySummaryNote = "（这一段由安全档应急重建开启，没有带上一段的交接摘要；更早的事用 conversation_search 查找。）"

// EmergencyRebuildInput configures BuildEmergencyRebuild.
type EmergencyRebuildInput struct {
	SessionID         string
	TurnID            string
	Classification    FailureClassification
	ActiveRecords     []store.Message
	Material          HandoffMaterial
	Budget            SegmentContextBudget
	SystemPrompt      string
	ToolsSchemaText   string
	MediaDescriptions map[string]string
	TaskConclusions   map[string]string
	EmergencyDir      string // <botDir>/emergency
	NowMs             int64
}

// EmergencyRebuildOutput contains the zero-LLM rebuilt replacements and summary counts.
type EmergencyRebuildOutput struct {
	HeaderSummary string
	Replacements  []store.SegmentReplacement
	Replaced      map[string]int
	AfterTokens   int
	LedgerShown   []string
}

// BuildEmergencyRebuild performs Bunny's zero-LLM emergency rebuild:
//  1. Splits prior records from the current running turn.
//  2. Retains prior records via PlanRetention and carries over the previous summary
//     (except on safety level, which drops previous summary).
//  3. Applies the failure level (`standard`, `image`, `tight`, `safety`):
//     - `image`: replaces images/videos with stored descriptions/placeholders
//     - `tight`: replaces media AND strips thinking blocks
//     - `safety`: drops summary, strips thinking, spills running-turn tool results to files
//  4. Runs FitSoftLine to guarantee the rebuilt request fits <= SoftLine S:
//     - saves newest user message to file if alone > S
//     - turns unreplied user messages oldest-first into head/tail previews
//     - moves running-turn tool results oldest-first to files
//  5. Embeds an `## 异常说明` incident section into `<bot-handoff>`.
func BuildEmergencyRebuild(in EmergencyRebuildInput) (*EmergencyRebuildOutput, error) {
	replaced := make(map[string]int)
	var affectedIDs []string
	affectedSeen := make(map[string]bool)
	recordAffected := func(id string) {
		if id != "" && !affectedSeen[id] {
			affectedSeen[id] = true
			affectedIDs = append(affectedIDs, id)
		}
	}

	// Separate prior turns from running turn records.
	tailStart := len(in.ActiveRecords)
	for i := len(in.ActiveRecords) - 1; i >= 0; i-- {
		if in.ActiveRecords[i].TurnID == in.TurnID && in.TurnID != "" {
			tailStart = i
		} else {
			break
		}
	}
	prior := in.ActiveRecords[:tailStart]
	turnRecs := make([]store.Message, len(in.ActiveRecords[tailStart:]))
	copy(turnRecs, in.ActiveRecords[tailStart:])

	// Plan retention over prior records.
	retention := PlanRetention(RetentionInput{
		Records:           prior,
		RecentTurnsTokens: in.Budget.Shares.RecentTurns,
		UserWordsTokens:   in.Budget.Shares.UserWords,
		MediaDescriptions: in.MediaDescriptions,
		TaskConclusions:   in.TaskConclusions,
		DropThinking:      in.Classification.Level == LevelTight || in.Classification.Level == LevelSafety,
		TimestampMs:       in.NowMs,
	})

	// Apply rebuild level to retained + running-turn messages.
	type entry struct {
		isPrior  bool
		isSource bool
		srcID    string
		msg      store.Message
		filed    bool
	}
	var entries []entry
	for _, it := range retention.Items {
		srcID := ""
		if it.IsSource && it.SourceIndex >= 0 && it.SourceIndex < len(prior) {
			srcID = prior[it.SourceIndex].ID
		}
		entries = append(entries, entry{isPrior: true, isSource: it.IsSource, srcID: srcID, msg: it.Message})
	}
	for _, rec := range turnRecs {
		entries = append(entries, entry{isPrior: false, isSource: true, srcID: rec.ID, msg: rec})
	}

	level := in.Classification.Level
	for i := range entries {
		e := &entries[i]
		modified := false
		if level == LevelImage || level == LevelTight || level == LevelSafety {
			if replaceMediaParts(&e.msg, in.MediaDescriptions, replaced) {
				modified = true
				if e.msg.Role == store.RoleUser {
					recordAffected(e.msg.ID)
				}
			}
		}
		if level == LevelTight || level == LevelSafety {
			if messageHasThinking(e.msg) {
				e.msg.Parts = stripThinkingParts(e.msg.Parts)
				replaced["thinking"]++
				modified = true
			}
		}
		if level == LevelSafety && !e.isPrior && e.msg.Role == store.RoleTool {
			if spillToolResultParts(in.EmergencyDir, in.SessionID, &e.msg, replaced) {
				e.filed = true
				modified = true
			}
		}
		if modified {
			e.isSource = false
			e.msg.ID = "msg-emg-" + uuid.NewString()[:8]
		}
	}

	carried := ExtractCarriedSummary(in.ActiveRecords)
	noSummary := HandoffNoSummary
	if level == LevelSafety {
		carried = nil
		noSummary = EmergencySafetySummaryNote
	}

	renderWith := func(cur []entry) (RenderedHandoffHeader, int) {
		incident := formatIncidentSection(in.NowMs, in.TurnID, in.Classification, replaced, affectedIDs)
		hdr := RenderHandoffHeader(HandoffRenderInput{
			Sections:       carried,
			Material:       in.Material,
			Shares:         in.Budget.Shares,
			NoSummaryNote:  noSummary,
			Incidents:      incident,
			NoteUnreadable: true,
		})
		msgs := make([]store.Message, 0, len(cur)+1)
		msgs = append(msgs, store.Message{
			Role:  store.RoleCompactionSummary,
			Parts: []store.MessagePart{{Type: "text", Text: hdr.Summary}},
		})
		for _, e := range cur {
			msgs = append(msgs, e.msg)
		}
		toks := EstimateRequestFootprint(in.SystemPrompt, in.ToolsSchemaText, msgs)
		return hdr, toks
	}

	// FitSoftLine: ensure rebuilt request <= SoftLine S.
	_, currentToks := renderWith(entries)
	if currentToks > in.Budget.SoftLine {
		// Step 1 & 2: newest user message to file if alone > S, then unreplied user messages oldest-first to previews.
		var userPositions []int
		for i, e := range entries {
			if !e.isPrior && isUserWordsRecord(e.msg) {
				userPositions = append(userPositions, i)
			}
		}
		filedPos := -1
		if len(userPositions) > 0 {
			newest := userPositions[len(userPositions)-1]
			words := ExtractUserWords(entries[newest].msg)
			if EstimateTokens(words) > in.Budget.SoftLine {
				savedPath := saveEmergencyText(in.EmergencyDir, in.SessionID, entries[newest].msg.ID, "user_message", words)
				entries[newest].msg = previewUserMessage(entries[newest].msg, savedPath)
				entries[newest].isSource = false
				entries[newest].msg.ID = "msg-emg-" + uuid.NewString()[:8]
				replaced["user_message"]++
				recordAffected(entries[newest].srcID)
				filedPos = newest
			}
		}
		for _, pos := range userPositions {
			if _, currentToks = renderWith(entries); currentToks <= in.Budget.SoftLine {
				break
			}
			if pos == filedPos {
				continue
			}
			entries[pos].msg = previewUserMessage(entries[pos].msg, "")
			entries[pos].isSource = false
			entries[pos].msg.ID = "msg-emg-" + uuid.NewString()[:8]
			replaced["user_message"]++
			recordAffected(entries[pos].srcID)
		}
		// Step 3: running-turn tool results oldest-first to files.
		for i := range entries {
			if _, currentToks = renderWith(entries); currentToks <= in.Budget.SoftLine {
				break
			}
			if entries[i].isPrior || entries[i].filed || entries[i].msg.Role != store.RoleTool {
				continue
			}
			if spillToolResultParts(in.EmergencyDir, in.SessionID, &entries[i].msg, replaced) {
				entries[i].filed = true
				entries[i].isSource = false
				entries[i].msg.ID = "msg-emg-" + uuid.NewString()[:8]
			}
		}
	}

	hdr, afterToks := renderWith(entries)
	if afterToks > in.Budget.SoftLine {
		return nil, fmt.Errorf("emergency rebuild still exceeds soft line (%d > %d)", afterToks, in.Budget.SoftLine)
	}

	headerMsg := store.Message{
		ID:          "msg-handoff-" + uuid.NewString()[:8],
		Active:      true,
		Role:        store.RoleCompactionSummary,
		Display:     false,
		Parts:       []store.MessagePart{{Type: "text", Text: hdr.Summary}},
		CreatedAtMs: in.NowMs,
		UpdatedAtMs: in.NowMs,
	}
	replacements := make([]store.SegmentReplacement, 0, len(entries)+1)
	replacements = append(replacements, store.SegmentReplacement{Message: headerMsg})
	for _, e := range entries {
		if e.isSource && e.srcID != "" {
			replacements = append(replacements, store.SegmentReplacement{SourceID: e.srcID})
		} else {
			replacements = append(replacements, store.SegmentReplacement{Message: e.msg})
		}
	}

	return &EmergencyRebuildOutput{
		HeaderSummary: hdr.Summary,
		Replacements:  replacements,
		Replaced:      replaced,
		AfterTokens:   afterToks,
		LedgerShown:   hdr.LedgerShownIDs,
	}, nil
}

// BuildManualResetHeader builds the zero-LLM `<bot-handoff>` header for a user's
// manual context reset (`/new-bot`), listing any unreplied user messages by ID and preview.
func BuildManualResetHeader(
	activeRecords []store.Message,
	material HandoffMaterial,
	shares SegmentRebuildShares,
	nowMs int64,
) RenderedHandoffHeader {
	unreplied := findUnrepliedUserMessages(activeRecords)
	var noteLines []string
	noteLines = append(noteLines, fmt.Sprintf(
		"用户在 %s 手动重置了上下文。之前的对话不在上下文里，但仍完整保存：需要时用 conversation_search 按原文检索，或用 conversation_read 读取。",
		FormatHandoffTime(nowMs),
	))
	if len(unreplied) == 0 {
		noteLines = append(noteLines, "还没回复的用户消息：没有。")
	} else {
		noteLines = append(noteLines, "还没回复的用户消息（原文不在上下文里，按消息 ID 用 conversation_read 读取）：")
		for _, m := range unreplied {
			noteLines = append(noteLines, fmt.Sprintf("- 消息 %s：%s", m.ID, singleLine(PreviewBody(ExtractUserWords(m), 60), 140)))
		}
	}

	return RenderHandoffHeader(HandoffRenderInput{
		Sections:       nil,
		Material:       material,
		Shares:         shares,
		NoSummaryNote:  HandoffResetNoSummary,
		ResetNote:      strings.Join(noteLines, "\n"),
		NoteUnreadable: true,
	})
}

func findUnrepliedUserMessages(records []store.Message) []store.Message {
	lastReplyIdx := -1
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Role == store.RoleAssistant && strings.TrimSpace(records[i].VisibleText) != "" {
			lastReplyIdx = i
			break
		}
	}
	var out []store.Message
	for i := lastReplyIdx + 1; i < len(records); i++ {
		if isUserWordsRecord(records[i]) {
			out = append(out, records[i])
		}
	}
	return out
}

func replaceMediaParts(msg *store.Message, descriptions map[string]string, replaced map[string]int) bool {
	changed := false
	for i := range msg.Parts {
		p := &msg.Parts[i]
		if (p.Type == "image" || p.Type == "video") && !p.Placeholder {
			label := "图片"
			if p.Type == "video" {
				label = "视频"
			}
			desc := "没有存过描述"
			if p.AssetID != "" {
				if d, ok := descriptions[p.AssetID]; ok && d != "" {
					desc = d
				}
			}
			if p.AssetID != "" {
				p.Text = fmt.Sprintf("[%s已换成文字说明：资产 ID %s，文件名 %s，描述：%s。原件按资产 ID 读取。]", label, p.AssetID, p.Name, desc)
			} else {
				p.Text = fmt.Sprintf("[%s已换成文字说明：消息 %s 的一个附件，原件用 conversation_read 按消息 ID 读取。]", label, msg.ID)
			}
			p.Type = "text"
			p.DataB64 = ""
			p.Placeholder = true
			replaced[label]++
			changed = true
		}
	}
	return changed
}

func spillToolResultParts(dir, sessionID string, msg *store.Message, replaced map[string]int) bool {
	changed := false
	for i := range msg.Parts {
		p := &msg.Parts[i]
		if p.Type == "tool_result" && !p.Placeholder {
			savedPath := saveEmergencyText(dir, sessionID, p.ToolCallID, "tool_result", p.ToolOutput)
			p.ToolOutput = fmt.Sprintf("工具结果已移出上下文（%s，调用 %s）：全文存为文件 %s，需要时读取。", p.ToolName, p.ToolCallID, savedPath)
			p.Placeholder = true
			replaced["tool_result"]++
			changed = true
		}
	}
	return changed
}

func saveEmergencyText(dir, sessionID, key, kind, content string) string {
	if dir == "" {
		dir = os.TempDir()
	}
	safeKey := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(key)
	if safeKey == "" {
		safeKey = uuid.NewString()[:8]
	}
	targetDir := filepath.Join(dir, sessionID)
	_ = os.MkdirAll(targetDir, 0o700)
	fullPath := filepath.Join(targetDir, fmt.Sprintf("%s_%s.txt", kind, safeKey))
	_ = os.WriteFile(fullPath, []byte(content), 0o600)
	return fullPath
}

func previewUserMessage(msg store.Message, savedPath string) store.Message {
	lines := []string{
		fmt.Sprintf("用户消息过长，这里只保留开头和结尾（消息 ID：%s）。", msg.ID),
		PreviewBody(ExtractUserWords(msg), PreviewStartChars),
		fmt.Sprintf("完整原文用 conversation_read 按消息 ID %s 读取。", msg.ID),
	}
	if savedPath != "" {
		lines = append(lines, fmt.Sprintf("全文另存为文件 %s，需要时读取。", savedPath))
	}
	out := msg
	out.Parts = []store.MessagePart{{Type: "text", Text: strings.Join(lines, "\n")}}
	return out
}

func formatIncidentSection(nowMs int64, turnID string, c FailureClassification, replaced map[string]int, affectedIDs []string) string {
	catLabels := map[string]string{
		"context_overflow":  "超窗",
		"request_too_large": "请求过大",
		"image_limit":       "图片数量超限",
		"safety":            "安全拒绝",
		"bad_request":       "其他 400",
		"server_error":      "服务端错误",
		"incomplete_stream": "流不完整",
		"empty_response":    "报错形式的空回复",
		"unknown":           "未知错误",
	}
	levelLabels := map[EmergencyRebuildLevel]string{
		LevelStandard: "标准",
		LevelImage:    "图片",
		LevelTight:    "收紧",
		LevelSafety:   "安全",
	}
	cat := catLabels[c.Category]
	if cat == "" {
		cat = c.Category
	}
	errCode := "无"
	if c.ErrorCode > 0 {
		errCode = fmt.Sprintf("%d", c.ErrorCode)
	}
	var repParts []string
	for k, v := range replaced {
		if v > 0 {
			repParts = append(repParts, fmt.Sprintf("%s %d 条", k, v))
		}
	}
	repText := "无"
	if len(repParts) > 0 {
		repText = strings.Join(repParts, "、")
	}

	lines := []string{
		fmt.Sprintf("### %s（轮次 %s）", FormatHandoffTime(nowMs), turnID),
		"- 失败类别：" + cat,
		"- 错误码：" + errCode,
		"- 原话摘录：" + c.Excerpt,
		fmt.Sprintf("- 处理：应急重建，%s档；替换或剔除：%s", levelLabels[c.Level], repText),
		"- 这一轮已自动重试。",
	}
	if len(affectedIDs) > 0 {
		lines = append(lines,
			"- 受影响的用户内容：消息 "+strings.Join(affectedIDs, "、")+"。",
			"- 对用户：下一次对用户说话时，用一句话说明上述内容没能完整直接用上、下次可以分开发或换格式再发，说过一次就不再提，不要提重建、错误码这类内部原因。",
		)
	}
	return strings.Join(lines, "\n")
}
