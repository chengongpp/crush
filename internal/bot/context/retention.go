package botctx

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/charmbracelet/crush/internal/bot/store"
	"github.com/google/uuid"
)

const (
	PreviewStartChars = 600
	PreviewMinChars   = 24
)

// RetainedItem is either a verbatim source record (kept by source index/ID) or a
// newly synthesized hidden `bot_segment_note` record (reduced report, preview, or
// older user words with media replaced by descriptions).
type RetainedItem struct {
	IsSource    bool
	SourceIndex int
	Message     store.Message
}

// RetentionInput configures PlanRetention.
type RetentionInput struct {
	Records           []store.Message
	RecentTurnsTokens int
	UserWordsTokens   int
	MediaDescriptions map[string]string
	TaskConclusions   map[string]string // taskSessionID -> conclusion
	DropThinking      bool
	TimestampMs       int64
}

// RetentionPlan is the deterministic result of PlanRetention.
type RetentionPlan struct {
	Items              []RetainedItem
	RecentTurnCount    int
	OlderUserWordCount int
	LastTurnReduced    string // "none" | "final_text" | "preview"
	RecentTokens       int
	UserWordsTokens    int
}

type turnGroup struct {
	turnID  string
	indexes []int
}

// PlanRetention faithfully implements Bunny's segment retention algorithm:
//  1. Recent complete turns newest-first within RecentTurnsTokens (22% of B):
//     - tool calls and results stay together
//     - hidden `bot_state_delta` blocks are stripped
//     - `<task-report>` records shrink to a one-line `ReportDigestLine`
//     - `thinking` blocks are dropped when DropThinking is true
//  2. At least the last turn is retained: if it alone exceeds RecentTurnsTokens,
//     reduces to user message + final visible `send_to_user` reply (`final_text`),
//     or head-and-tail previews (`preview`, 600 down to 24 chars) with display message ID.
//  3. Older user words newest-first within UserWordsTokens (20% of B):
//     kept verbatim if pure text, or rewritten as a `bot_segment_note` with display ID
//     and `[附件 assetId（name）：description]`.
func PlanRetention(in RetentionInput) RetentionPlan {
	turns := groupRecordsByTurn(in.Records)
	var recentGroups [][]RetainedItem
	recentTokens := 0
	lastTurnReduced := "none"

	for pos := len(turns) - 1; pos >= 0; pos-- {
		items := buildTurnRetainedItems(in, turns[pos])
		cost := countRetainedTokens(items)
		if recentTokens+cost <= in.RecentTurnsTokens {
			recentGroups = append([][]RetainedItem{items}, recentGroups...)
			recentTokens += cost
			continue
		}
		if len(recentGroups) == 0 {
			reducedItems, mode := reduceLastTurn(in, turns[pos])
			recentGroups = append([][]RetainedItem{reducedItems}, recentGroups...)
			recentTokens += countRetainedTokens(reducedItems)
			lastTurnReduced = mode
		}
		break
	}

	firstRecentTurn := len(turns) - len(recentGroups)
	recentIndexes := make(map[int]bool)
	for _, t := range turns[firstRecentTurn:] {
		for _, idx := range t.indexes {
			recentIndexes[idx] = true
		}
	}

	olderItems, olderToks := planOlderUserWords(in, recentIndexes)

	var all []RetainedItem
	all = append(all, olderItems...)
	for _, grp := range recentGroups {
		all = append(all, grp...)
	}

	return RetentionPlan{
		Items:              all,
		RecentTurnCount:    len(recentGroups),
		OlderUserWordCount: len(olderItems),
		LastTurnReduced:    lastTurnReduced,
		RecentTokens:       recentTokens,
		UserWordsTokens:    olderToks,
	}
}

func groupRecordsByTurn(records []store.Message) []turnGroup {
	var groups []turnGroup
	for i, rec := range records {
		if i == 0 && rec.Role == store.RoleCompactionSummary {
			continue
		}
		if len(groups) > 0 && groups[len(groups)-1].turnID == rec.TurnID && rec.TurnID != "" {
			groups[len(groups)-1].indexes = append(groups[len(groups)-1].indexes, i)
		} else {
			groups = append(groups, turnGroup{turnID: rec.TurnID, indexes: []int{i}})
		}
	}
	return groups
}

func buildTurnRetainedItems(in RetentionInput, turn turnGroup) []RetainedItem {
	var items []RetainedItem
	for _, idx := range turn.indexes {
		rec := in.Records[idx]
		if IsDeltaBlock(rec) {
			continue
		}
		if rec.Role == store.RoleUser && rec.UserKind == store.UserKindReport {
			digest := ReportDigestLine(rec, in.TaskConclusions)
			items = append(items, RetainedItem{
				IsSource:    false,
				SourceIndex: idx,
				Message:     segmentNoteMessage(digest, msgTimestamp(rec, in.TimestampMs)),
			})
			continue
		}
		if in.DropThinking && rec.Role == store.RoleAssistant && messageHasThinking(rec) {
			stripped := rec
			stripped.Parts = stripThinkingParts(rec.Parts)
			stripped.ID = "msg-note-" + uuid.NewString()[:8]
			items = append(items, RetainedItem{
				IsSource:    false,
				SourceIndex: idx,
				Message:     stripped,
			})
			continue
		}
		items = append(items, RetainedItem{
			IsSource:    true,
			SourceIndex: idx,
			Message:     rec,
		})
	}
	return items
}

func reduceLastTurn(in RetentionInput, turn turnGroup) ([]RetainedItem, string) {
	userIdx := -1
	for _, idx := range turn.indexes {
		if isUserWordsRecord(in.Records[idx]) {
			userIdx = idx
			break
		}
	}
	if userIdx < 0 {
		for _, idx := range turn.indexes {
			if in.Records[idx].Role == store.RoleUser {
				userIdx = idx
				break
			}
		}
	}

	finalIdx, finalID, finalText := findLastVisibleReply(in.Records, turn)

	var exact []RetainedItem
	if userIdx >= 0 {
		exact = append(exact, RetainedItem{
			IsSource:    true,
			SourceIndex: userIdx,
			Message:     in.Records[userIdx],
		})
	}
	if finalText != "" {
		exact = append(exact, RetainedItem{
			IsSource:    false,
			SourceIndex: finalIdx,
			Message:     segmentNoteMessage("Bot 在这一轮最后对用户说：\n"+finalText, in.TimestampMs),
		})
	}
	if countRetainedTokens(exact) <= in.RecentTurnsTokens {
		return exact, "final_text"
	}

	type previewPiece struct {
		label string
		id    string
		text  string
		from  int
	}
	var pieces []previewPiece
	if userIdx >= 0 {
		rec := in.Records[userIdx]
		pieces = append(pieces, previewPiece{
			label: "用户消息",
			id:    rec.ID,
			text:  ExtractUserWords(rec),
			from:  userIdx,
		})
	}
	if finalText != "" {
		pieces = append(pieces, previewPiece{
			label: "Bot 的最后回复",
			id:    finalID,
			text:  finalText,
			from:  finalIdx,
		})
	}
	if len(pieces) == 0 {
		return nil, "preview"
	}
	eachBudget := max(1, in.RecentTurnsTokens/len(pieces))
	out := make([]RetainedItem, 0, len(pieces))
	for _, p := range pieces {
		text := fitPreviewText(p.label, p.id, p.text, eachBudget)
		out = append(out, RetainedItem{
			IsSource:    false,
			SourceIndex: p.from,
			Message:     segmentNoteMessage(text, in.TimestampMs),
		})
	}
	return out, "preview"
}

func planOlderUserWords(in RetentionInput, recentIndexes map[int]bool) ([]RetainedItem, int) {
	var picked []RetainedItem
	tokens := 0
	for idx := len(in.Records) - 1; idx >= 0; idx-- {
		if recentIndexes[idx] {
			continue
		}
		rec := in.Records[idx]
		if !isUserWordsRecord(rec) {
			continue
		}
		item := buildOlderUserWordItem(in, rec, idx)
		cost := EstimateMessageTokens(item.Message)
		if tokens+cost > in.UserWordsTokens {
			break
		}
		picked = append([]RetainedItem{item}, picked...)
		tokens += cost
	}
	return picked, tokens
}

func buildOlderUserWordItem(in RetentionInput, rec store.Message, idx int) RetainedItem {
	hasMedia := len(rec.Attachments) > 0
	for _, p := range rec.Parts {
		if p.Type != "text" {
			hasMedia = true
			break
		}
	}
	words := ExtractUserWords(rec)
	ownWordsOnly := strings.TrimSpace(rec.TextContent()) == words
	if !hasMedia && ownWordsOnly {
		return RetainedItem{IsSource: true, SourceIndex: idx, Message: rec}
	}
	lines := []string{
		fmt.Sprintf("用户原话（消息 ID：%s）：", rec.ID),
		words,
	}
	for _, a := range rec.Attachments {
		desc := "没有描述"
		if d, ok := in.MediaDescriptions[a.AssetID]; ok && d != "" {
			desc = d
		}
		lines = append(lines, fmt.Sprintf("[附件 %s（%s）：%s]", a.AssetID, a.Name, desc))
	}
	return RetainedItem{
		IsSource:    false,
		SourceIndex: idx,
		Message:     segmentNoteMessage(strings.Join(lines, "\n"), msgTimestamp(rec, in.TimestampMs)),
	}
}

// PreviewBody returns head and tail of text with omitted character count in between.
func PreviewBody(text string, chars int) string {
	if chars <= 0 {
		chars = PreviewStartChars
	}
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= chars*2 {
		return string(runes)
	}
	omitted := len(runes) - chars*2
	return fmt.Sprintf("%s\n……（中间省略 %d 字）……\n%s", string(runes[:chars]), omitted, string(runes[len(runes)-chars:]))
}

func fitPreviewText(label, msgID, text string, budget int) string {
	chars := PreviewStartChars
	for {
		rendered := strings.Join([]string{
			fmt.Sprintf("%s过长，这里只保留开头和结尾（消息 ID：%s）。", label, msgID),
			PreviewBody(text, chars),
			fmt.Sprintf("完整原文用 conversation_read 按消息 ID %s 读取。", msgID),
		}, "\n")
		if EstimateTokens(rendered) <= budget || chars <= PreviewMinChars {
			return rendered
		}
		chars = max(PreviewMinChars, chars/2)
	}
}

// ReportDigestLine reduces a `<task-report>` record to a single summary line.
func ReportDigestLine(rec store.Message, conclusions map[string]string) string {
	taskID := rec.TaskID
	if taskID == "" {
		taskID = "未知任务"
	}
	conclusion := conclusions[taskID]
	if conclusion != "" {
		return singleLine(fmt.Sprintf("回传：任务 %s，卡片结论：%s", taskID, conclusion), 300)
	}
	preview := singleLine(rec.VisibleText, 200)
	if preview == "" {
		preview = singleLine(rec.TextContent(), 200)
	}
	return singleLine(fmt.Sprintf("回传：任务 %s，状态：%s", taskID, preview), 300)
}

// IsDeltaBlock returns true when msg is a hidden per-turn state delta record.
func IsDeltaBlock(msg store.Message) bool {
	return msg.Role == store.RoleCustom && msg.CustomType == store.CustomTypeStateDelta
}

// ExtractUserWords extracts the user's own text from a message, stripping host wrappers.
func ExtractUserWords(msg store.Message) string {
	if strings.TrimSpace(msg.VisibleText) != "" {
		return strings.TrimSpace(msg.VisibleText)
	}
	return strings.TrimSpace(msg.TextContent())
}

func isUserWordsRecord(msg store.Message) bool {
	return msg.Role == store.RoleUser &&
		(msg.UserKind == store.UserKindTyped || msg.UserKind == store.UserKindQuestionnaire)
}

func findLastVisibleReply(records []store.Message, turn turnGroup) (idx int, msgID, text string) {
	for i := len(turn.indexes) - 1; i >= 0; i-- {
		pos := turn.indexes[i]
		rec := records[pos]
		if rec.Role == store.RoleAssistant && strings.TrimSpace(rec.VisibleText) != "" {
			return pos, rec.ID, strings.TrimSpace(rec.VisibleText)
		}
	}
	return -1, "", ""
}

func messageHasThinking(msg store.Message) bool {
	for _, p := range msg.Parts {
		if p.Type == "thinking" {
			return true
		}
	}
	return false
}

func stripThinkingParts(parts []store.MessagePart) []store.MessagePart {
	out := make([]store.MessagePart, 0, len(parts))
	for _, p := range parts {
		if p.Type != "thinking" {
			out = append(out, p)
		}
	}
	return out
}

func msgTimestamp(msg store.Message, fallback int64) int64 {
	if msg.CreatedAtMs > 0 {
		return msg.CreatedAtMs
	}
	return fallback
}

func segmentNoteMessage(text string, ts int64) store.Message {
	return store.Message{
		ID:          "msg-note-" + uuid.NewString()[:8],
		Active:      true,
		Role:        store.RoleCustom,
		CustomType:  store.CustomTypeSegmentNote,
		Display:     false,
		Parts:       []store.MessagePart{{Type: "text", Text: text}},
		CreatedAtMs: ts,
		UpdatedAtMs: ts,
	}
}

func countRetainedTokens(items []RetainedItem) int {
	total := 0
	for _, item := range items {
		total += EstimateMessageTokens(item.Message)
	}
	return total
}

// SegmentSizeVerdict evaluates whether a rebuilt segment meets Bunny's commit size rules.
type SegmentSizeVerdict string

const (
	SizeFits         SegmentSizeVerdict = "fits"
	SizeOverSoftLine SegmentSizeVerdict = "over_soft_line"
	SizeNotSmaller   SegmentSizeVerdict = "not_smaller"
)

// CheckSegmentSize enforces Bunny's spec 11.6: the rebuilt request must be <= 80%
// of the soft line S and must not exceed the current request size.
func CheckSegmentSize(afterTokens, currentTokens, softLine int) SegmentSizeVerdict {
	if afterTokens > softLine*80/100 {
		return SizeOverSoftLine
	}
	if afterTokens > currentTokens {
		return SizeNotSmaller
	}
	return SizeFits
}

// SegmentPrefixDigest computes the deterministic SHA-256 digest of the covered
// records so background compaction commits abort cleanly on any edit or rewind.
func SegmentPrefixDigest(records []store.Message) string {
	h := sha256.New()
	for _, r := range records {
		raw, _ := json.Marshal([]any{r.ID, r.TurnID, r.Role, r.CustomType, r.Parts})
		h.Write(raw)
		h.Write([]byte{'\n'})
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// BuildMessageIndex numbers visible user, coordinator, and report messages in a
// covered segment range starting at 1 so the compactor can cite them as `消息 N`.
func BuildMessageIndex(records []store.Message) ([]MessageIndexEntry, []CoveredAssetRef) {
	var index []MessageIndexEntry
	var assets []CoveredAssetRef
	num := 0
	for i, rec := range records {
		if i == 0 && rec.Role == store.RoleCompactionSummary {
			continue
		}
		if IsDeltaBlock(rec) {
			continue
		}
		var role, text string
		switch {
		case rec.Role == store.RoleUser && rec.UserKind == store.UserKindReport:
			role = "report"
			text = rec.VisibleText
			if text == "" {
				text = rec.TextContent()
			}
		case rec.Role == store.RoleUser && isUserWordsRecord(rec):
			role = "user"
			text = ExtractUserWords(rec)
		case rec.Role == store.RoleAssistant && strings.TrimSpace(rec.VisibleText) != "":
			role = "coordinator"
			text = strings.TrimSpace(rec.VisibleText)
		default:
			continue
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		num++
		index = append(index, MessageIndexEntry{
			Number:           num,
			RecordIndex:      i,
			DisplayMessageID: rec.ID,
			Role:             role,
			Text:             text,
			TimestampMs:      rec.CreatedAtMs,
		})
		if role == "user" {
			for _, a := range rec.Attachments {
				assets = append(assets, CoveredAssetRef{
					AssetID:   a.AssetID,
					Name:      a.Name,
					Kind:      a.Kind,
					Source:    num,
					MessageID: rec.ID,
				})
			}
		}
	}
	return index, assets
}

// BuildSegmentReplacements assembles the final SegmentReplacement slice for
// Store.ReplaceActiveSegment: handoff header at index 0, retained prefix items,
// and uncovered tail records (dropping old delta blocks except on runningTurnID).
func BuildSegmentReplacements(
	headerSummary string,
	covered []store.Message,
	retention RetentionPlan,
	active []store.Message,
	coveredCount int,
	runningTurnID string,
	ts int64,
) []store.SegmentReplacement {
	headerMsg := store.Message{
		ID:          "msg-handoff-" + uuid.NewString()[:8],
		Active:      true,
		Role:        store.RoleCompactionSummary,
		Display:     false,
		Parts:       []store.MessagePart{{Type: "text", Text: headerSummary}},
		CreatedAtMs: ts,
		UpdatedAtMs: ts,
	}
	out := []store.SegmentReplacement{{Message: headerMsg}}
	for _, item := range retention.Items {
		if item.IsSource && item.SourceIndex >= 0 && item.SourceIndex < len(covered) {
			out = append(out, store.SegmentReplacement{SourceID: covered[item.SourceIndex].ID})
		} else {
			out = append(out, store.SegmentReplacement{Message: item.Message})
		}
	}
	for i := coveredCount; i < len(active); i++ {
		rec := active[i]
		if IsDeltaBlock(rec) && (runningTurnID == "" || rec.TurnID != runningTurnID) {
			continue
		}
		out = append(out, store.SegmentReplacement{SourceID: rec.ID})
	}
	return out
}
