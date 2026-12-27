package botctx

import (
	"math"
	"unicode"

	"github.com/charmbracelet/crush/internal/bot/store"
)

// Exact constants from Bunny's segment-context-budget.ts & provider-budget.ts.
const (
	SegmentSoftLineWindowRatio      = 0.6
	SegmentRebuildSoftLineRatio     = 0.2
	SegmentRebuildBudgetCapTokens   = 25_000
	SegmentSystemLayerEstimateToken = 20_000
	SegmentMemoryLayerTokens        = 2_500
	CoordinatorMinGrowthTokens      = 24_000

	// Per-part rebuild budget shares (summing to 100%).
	ShareSummaryPercent     = 30
	ShareRecentTurnsPercent = 22
	ShareUserWordsPercent   = 20
	ShareLedgerPercent      = 10
	ShareSpacesPercent      = 10
	ShareStatusPercent      = 8

	// Tool result watermark ratio triggering background compaction early when
	// accumulated tool output dominates the active segment.
	ToolResultWatermarkRatio = 0.5

	// Visual token pricing estimates for local context footprint measurement.
	ImageEstimateTokens = 1_600
	VideoEstimateTokens = 4_000
	MessageOverheadToks = 12
)

// SegmentRebuildShares splits RebuildBudget B into the six Bunny handoff/retention parts.
type SegmentRebuildShares struct {
	Summary     int
	RecentTurns int
	UserWords   int
	Ledger      int
	Spaces      int
	Status      int
}

// SegmentContextBudget holds all token thresholds for a Bunny-style segment conversation.
type SegmentContextBudget struct {
	ContextWindow      int
	OutputReserve      int
	EffectiveWindow    int // E = W - outputReserve
	SoftLine           int // S = floor(0.6 * E)
	HardLine           int // floor(0.95 * E)
	ProviderInputLimit int // min(floor(0.95 * W), W - outputReserve)
	RebuildBudget      int // B = min(floor(0.2 * S), 25_000)
	SegmentGrowth      int // G = S - system - memory - B
	Shares             SegmentRebuildShares
}

// BudgetInput configures ResolveSegmentContextBudget.
type BudgetInput struct {
	ContextWindow   int
	MaxOutputTokens int
	// SystemTokens overrides the 20k estimate when > 0.
	SystemTokens int
	// MemoryTokens overrides the 2.5k estimate when >= 0 if HasMemoryTokens is true.
	MemoryTokens    int
	HasMemoryTokens bool
}

// ResolveSegmentContextBudget faithfully implements Bunny's segment context budget formula:
//
//	outputReserve = min(maxOutputTokens, floor(W / 4))   (or floor(W / 4) if unset)
//	E = W - outputReserve
//	S = floor(0.6 * E)
//	B = min(floor(0.2 * S), 25_000)
//	G = S - systemTokens - memoryTokens - B
func ResolveSegmentContextBudget(in BudgetInput) SegmentContextBudget {
	w := max(0, in.ContextWindow)
	quarter := w / 4
	outputReserve := quarter
	if in.MaxOutputTokens > 0 && in.MaxOutputTokens < quarter {
		outputReserve = in.MaxOutputTokens
	}
	e := max(0, w-outputReserve)
	s := int(math.Floor(SegmentSoftLineWindowRatio * float64(e)))
	b := min(int(math.Floor(SegmentRebuildSoftLineRatio*float64(s))), SegmentRebuildBudgetCapTokens)

	sysToks := SegmentSystemLayerEstimateToken
	if in.SystemTokens > 0 {
		sysToks = in.SystemTokens
	}
	memToks := SegmentMemoryLayerTokens
	if in.HasMemoryTokens {
		memToks = max(0, in.MemoryTokens)
	}
	g := s - sysToks - memToks - b

	hardLine := int(math.Floor(0.95 * float64(e)))
	providerLimit := min(int(math.Floor(0.95*float64(w))), w-outputReserve)

	return SegmentContextBudget{
		ContextWindow:      w,
		OutputReserve:      outputReserve,
		EffectiveWindow:    e,
		SoftLine:           s,
		HardLine:           hardLine,
		ProviderInputLimit: max(0, providerLimit),
		RebuildBudget:      b,
		SegmentGrowth:      g,
		Shares: SegmentRebuildShares{
			Summary:     b * ShareSummaryPercent / 100,
			RecentTurns: b * ShareRecentTurnsPercent / 100,
			UserWords:   b * ShareUserWordsPercent / 100,
			Ledger:      b * ShareLedgerPercent / 100,
			Spaces:      b * ShareSpacesPercent / 100,
			Status:      b * ShareStatusPercent / 100,
		},
	}
}

// IsWeakCoordinatorModel returns true when the model's growth room G < 24,000.
func IsWeakCoordinatorModel(contextWindow, maxOutputTokens int) bool {
	return ResolveSegmentContextBudget(BudgetInput{
		ContextWindow:   contextWindow,
		MaxOutputTokens: maxOutputTokens,
	}).SegmentGrowth < CoordinatorMinGrowthTokens
}

// EstimateTokens provides CJK-aware local token estimation matching Bunny's
// `estimateCharsToTokensCjkAware`: CJK ideographs/punctuation count ~1 token
// each, while Latin/ASCII characters average ~4 chars per token.
func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	var cjkCount, otherCount int
	for _, r := range text {
		if isCJK(r) {
			cjkCount++
		} else {
			otherCount++
		}
	}
	return cjkCount + (otherCount+3)/4
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r) ||
		(r >= 0x3000 && r <= 0x303F) ||
		(r >= 0xFF00 && r <= 0xFFEF)
}

// EstimateMessageTokens estimates the local token footprint of one canonical message,
// including visual token pricing for embedded images and videos.
func EstimateMessageTokens(msg store.Message) int {
	tokens := MessageOverheadToks
	for _, p := range msg.Parts {
		switch p.Type {
		case "text", "thinking":
			tokens += EstimateTokens(p.Text)
		case "tool_call":
			tokens += EstimateTokens(p.ToolName) + EstimateTokens(p.ToolInput) + 8
		case "tool_result":
			tokens += EstimateTokens(p.ToolName) + EstimateTokens(p.ToolOutput) + 8
		case "image":
			if p.Placeholder {
				tokens += EstimateTokens(p.Text)
			} else {
				tokens += ImageEstimateTokens
			}
		case "video":
			if p.Placeholder {
				tokens += EstimateTokens(p.Text)
			} else {
				tokens += VideoEstimateTokens
			}
		case "file":
			tokens += EstimateTokens(p.Text) + EstimateTokens(p.Name) + 16
		}
	}
	return tokens
}

// EstimateMessagesTokens sums EstimateMessageTokens across messages.
func EstimateMessagesTokens(msgs []store.Message) int {
	total := 0
	for _, m := range msgs {
		total += EstimateMessageTokens(m)
	}
	return total
}

// EstimateRequestFootprint computes the local input token footprint of a full
// coordinator LLM request (system prompt + tool schemas + active messages).
func EstimateRequestFootprint(systemPrompt string, toolsSchemaText string, msgs []store.Message) int {
	return EstimateTokens(systemPrompt) + EstimateTokens(toolsSchemaText) + EstimateMessagesTokens(msgs)
}

// ExceedsToolResultWatermark reports whether tool results inside the active
// segment exceed ToolResultWatermarkRatio of the soft line, signaling that
// background compaction should run early.
func ExceedsToolResultWatermark(msgs []store.Message, softLine int) bool {
	if softLine <= 0 {
		return false
	}
	toolToks := 0
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.Type == "tool_result" {
				toolToks += EstimateTokens(p.ToolOutput)
			}
		}
	}
	return toolToks > int(math.Floor(float64(softLine)*ToolResultWatermarkRatio))
}
