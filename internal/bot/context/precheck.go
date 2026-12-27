package botctx

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/crush/internal/bot/store"
)

// Recall precheck constants matching Bunny's conversation-search/precheck.ts.
const (
	PrecheckMaxTerms            = 12
	PrecheckMaxPointers         = 3
	PrecheckRareMaxMessages     = 5
	PrecheckVeryRareMaxMessages = 2
	PrecheckPointerTokenBudget  = 400
	PrecheckPointerSnippetChars = 120
	RecallPointersHeader        = "可能相关的早前对话（如需要原文，请用 conversation_read 按消息 ID 读取）："
)

var (
	reRecallCues = regexp.MustCompile(`之前|上次|那天|说过|定的|还记得`)
	reTaskID     = regexp.MustCompile(`(?i)\b(?:tsk|mvs|ses|task)[_-][A-Za-z0-9_-]{3,}\b`)
	rePath       = regexp.MustCompile(`(?:[A-Za-z]:)?(?:[\w.-]+[\\/])+[\w.-]+`)
	reFileName   = regexp.MustCompile(`\b[\w-]+\.[A-Za-z][A-Za-z0-9]{0,7}\b`)
	reVersion    = regexp.MustCompile(`(?i)\bv?\d+(?:\.\d+){1,3}(?:-[\w.]+)?\b`)
	reNumber     = regexp.MustCompile(`\b\d{3,}\b`)
	reIdentifier = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9]*(?:[-_][A-Za-z0-9]+)+\b|\b[a-z]+[A-Z][A-Za-z0-9]*\b`)
	reASCIIWord  = regexp.MustCompile(`\b[A-Za-z]{4,}\b`)
	reWhitespace = regexp.MustCompile(`\s+`)
)

var precheckCommonChinese = map[string]struct{}{
	"之前": {}, "上次": {}, "那天": {}, "说过": {}, "定的": {}, "还记得": {}, "记得": {},
	"我们": {}, "你们": {}, "他们": {}, "这个": {}, "那个": {}, "什么": {}, "怎么": {},
	"怎么样": {}, "为什么": {}, "可以": {}, "一下": {}, "现在": {}, "今天": {}, "明天": {},
	"昨天": {}, "还是": {}, "就是": {}, "已经": {}, "没有": {}, "因为": {}, "所以": {},
	"但是": {}, "如果": {}, "然后": {}, "时候": {}, "一个": {}, "这样": {}, "那样": {},
	"问题": {}, "东西": {}, "知道": {}, "觉得": {}, "需要": {}, "看看": {}, "一起": {},
	"帮我": {}, "那里": {}, "这里": {},
}

var precheckCommonASCII = map[string]struct{}{
	"this": {}, "that": {}, "with": {}, "from": {}, "have": {}, "what": {}, "when": {}, "please": {},
}

// PrecheckPointer is one surfaced reference to an earlier message outside the foreground context.
type PrecheckPointer struct {
	MessageID string
	Time      string
	Snippet   string
}

// PrecheckTrace captures diagnostic metrics of a zero-LLM recall precheck.
type PrecheckTrace struct {
	ExtractedTerms int
	RareTerms      int
	Trusted        bool
	Pointers       int
	Failed         bool
}

// PrecheckResult is returned by PrecheckConversation.
type PrecheckResult struct {
	Pointers []PrecheckPointer
	Trace    PrecheckTrace
}

// PrecheckInput specifies the query context for PrecheckConversation.
type PrecheckInput struct {
	SessionID              string
	UserText               string
	FrontContextMessageIDs map[string]struct{}
	CurrentMessageIDs      []string
}

type precheckTerm struct {
	text string
	kind string // "entity" | "word"
}

type precheckCandidate struct {
	msg   store.TermMatch
	terms []precheckTerm
}

// PrecheckConversation performs Bunny's zero-LLM runtime precheck of a user message:
// extracts up to 12 rare entity/word terms, looks them up in archived history outside
// frontContextMessageIds, trusts matches with >=1 very-rare entity (<=2 msgs) or >=2
// rare terms (>=1 with recall cues like "之前"/"上次"), and fits up to 3 snippets within 400 tokens.
func PrecheckConversation(ctx context.Context, st *store.Store, in PrecheckInput) PrecheckResult {
	terms := extractPrecheckTerms(in.UserText)
	if len(terms) == 0 || st == nil {
		return PrecheckResult{Trace: PrecheckTrace{ExtractedTerms: len(terms)}}
	}

	beforeMs, err := st.EarliestMessageTime(ctx, in.SessionID, in.CurrentMessageIDs)
	if err != nil {
		return PrecheckResult{Trace: PrecheckTrace{ExtractedTerms: len(terms), Failed: true}}
	}

	candidates := make(map[string]*precheckCandidate)
	rareTerms := 0
	for _, term := range terms {
		matches, err := st.FindTermMessages(ctx, in.SessionID, term.text, beforeMs, PrecheckRareMaxMessages+1)
		if err != nil {
			return PrecheckResult{Trace: PrecheckTrace{ExtractedTerms: len(terms), Failed: true}}
		}
		if len(matches) == 0 || len(matches) > PrecheckRareMaxMessages {
			continue
		}
		rareTerms++
		isVeryRare := term.kind == "entity" && len(matches) <= PrecheckVeryRareMaxMessages
		for _, m := range matches {
			if _, inFront := in.FrontContextMessageIDs[m.MessageID]; inFront {
				continue
			}
			cand := candidates[m.MessageID]
			if cand == nil {
				cand = &precheckCandidate{msg: m}
				candidates[m.MessageID] = cand
			}
			kind := "word"
			if isVeryRare {
				kind = "entity"
			}
			cand.terms = append(cand.terms, precheckTerm{text: term.text, kind: kind})
		}
	}

	hasCue := reRecallCues.MatchString(in.UserText)
	var trusted []*precheckCandidate
	for _, cand := range candidates {
		if isTrustedCandidate(cand, hasCue) {
			trusted = append(trusted, cand)
		}
	}
	slices.SortFunc(trusted, func(a, b *precheckCandidate) int {
		if len(a.terms) != len(b.terms) {
			return len(b.terms) - len(a.terms)
		}
		if a.msg.CreatedAtMs > b.msg.CreatedAtMs {
			return -1
		}
		if a.msg.CreatedAtMs < b.msg.CreatedAtMs {
			return 1
		}
		return 0
	})
	if len(trusted) > PrecheckMaxPointers {
		trusted = trusted[:PrecheckMaxPointers]
	}

	pointers := fitPrecheckPointers(trusted)
	return PrecheckResult{
		Pointers: pointers,
		Trace: PrecheckTrace{
			ExtractedTerms: len(terms),
			RareTerms:      rareTerms,
			Trusted:        len(trusted) > 0,
			Pointers:       len(pointers),
		},
	}
}

// RenderPrecheckPointers formats recall pointers for `<mcode-state>` or `<bot-recall>`.
func RenderPrecheckPointers(pointers []PrecheckPointer) string {
	if len(pointers) == 0 {
		return ""
	}
	lines := make([]string, 0, len(pointers)+1)
	lines = append(lines, RecallPointersHeader)
	for _, p := range pointers {
		lines = append(lines, fmt.Sprintf("- [%s] %s %s", p.MessageID, p.Time, p.Snippet))
	}
	return strings.Join(lines, "\n")
}

func extractPrecheckTerms(text string) []precheckTerm {
	seen := make(map[string]struct{})
	var out []precheckTerm
	add := func(val, kind string) {
		key := strings.ToLower(val)
		if _, exists := seen[key]; exists || len(out) >= PrecheckMaxTerms {
			return
		}
		seen[key] = struct{}{}
		out = append(out, precheckTerm{text: val, kind: kind})
	}

	rest := text
	for _, pat := range []*regexp.Regexp{reTaskID, rePath, reFileName, reVersion, reNumber, reIdentifier} {
		for _, m := range pat.FindAllString(rest, -1) {
			add(m, "entity")
		}
		rest = pat.ReplaceAllString(rest, " ")
	}
	for _, m := range reASCIIWord.FindAllString(rest, -1) {
		if _, common := precheckCommonASCII[strings.ToLower(m)]; !common {
			add(m, "word")
		}
	}
	for _, w := range extractChineseBigrams(rest) {
		if _, common := precheckCommonChinese[w]; !common {
			add(w, "word")
		}
	}
	return out
}

func extractChineseBigrams(text string) []string {
	var out []string
	var run []rune
	flush := func() {
		if len(run) >= 2 {
			for i := 0; i < len(run)-1; i++ {
				out = append(out, string(run[i:i+2]))
			}
		}
		run = run[:0]
	}
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			run = append(run, r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func isTrustedCandidate(cand *precheckCandidate, hasCue bool) bool {
	for _, t := range cand.terms {
		if t.kind == "entity" {
			return true
		}
	}
	if hasCue {
		return len(cand.terms) >= 1
	}
	return len(cand.terms) >= 2
}

func fitPrecheckPointers(candidates []*precheckCandidate) []PrecheckPointer {
	if len(candidates) == 0 {
		return nil
	}
	for limit := PrecheckPointerSnippetChars; ; limit -= 10 {
		ptrs := make([]PrecheckPointer, 0, len(candidates))
		for _, c := range candidates {
			ptrs = append(ptrs, PrecheckPointer{
				MessageID: c.msg.MessageID,
				Time:      time.UnixMilli(c.msg.CreatedAtMs).Format("2006-01-02 15:04"),
				Snippet:   snippetOneLine(c.msg.Body, firstTermOffset(c.msg.Body, c.terms), limit),
			})
		}
		if EstimateTokens(RenderPrecheckPointers(ptrs)) <= PrecheckPointerTokenBudget || limit <= 20 {
			return ptrs
		}
	}
}

func firstTermOffset(body string, terms []precheckTerm) int {
	lower := strings.ToLower(body)
	best := -1
	for _, t := range terms {
		if idx := strings.Index(lower, strings.ToLower(t.text)); idx >= 0 {
			if best < 0 || idx < best {
				best = idx
			}
		}
	}
	if best < 0 {
		return 0
	}
	return len([]rune(body[:best]))
}

func snippetOneLine(body string, centerRune, limit int) string {
	flat := strings.TrimSpace(reWhitespace.ReplaceAllString(body, " "))
	runes := []rune(flat)
	total := len(runes)
	if total <= limit {
		return flat
	}
	start := max(0, centerRune-limit/3)
	if start+limit > total {
		start = max(0, total-limit)
	}
	end := min(total, start+limit)
	var sb strings.Builder
	if start > 0 {
		sb.WriteString("…")
	}
	sb.WriteString(string(runes[start:end]))
	if end < total {
		sb.WriteString("…")
	}
	fmt.Fprintf(&sb, "（原文 %d 字）", total)
	return sb.String()
}
