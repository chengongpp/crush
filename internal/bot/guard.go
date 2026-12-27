package bot

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/charmbracelet/crush/internal/bot/store"
)

// Round budget constants faithfully matching Bunny's round-budget.ts.
const (
	BotRoundRemindAt       = 3
	BotReviewRoundRemindAt = 4
	BotRoundBlockAt        = 6

	ReviewConcludedWithoutDeliveryFollowUp = "你刚才调用 assignment_summary 结束了任务核对，但还没有调用 send_to_user 把结果告诉用户。请立刻用 send_to_user 简洁汇报核对结果与交付物，并在最后加上 end_turn: true。"
)

// RoundBudgetObserver tracks tool lookup rounds, send_to_user deliveries,
// assignment_summary closures, and end_turn termination signals within one turn.
type RoundBudgetObserver struct {
	mu                  sync.Mutex
	isReviewTurn        bool
	countedRounds       int
	reminded            bool
	deliveredSendToUser int
	concludedSummaries  int
	turnTerminated      bool
	lastStepIndex       int
	stepCounted         bool
}

// NewRoundBudgetObserver creates a per-turn round budget observer.
func NewRoundBudgetObserver(isReviewTurn bool) *RoundBudgetObserver {
	return &RoundBudgetObserver{
		isReviewTurn:  isReviewTurn,
		lastStepIndex: -1,
	}
}

// BeginStep resets per-step parallel call coalescing so parallel tool calls in
// one assistant turn count as a single round.
func (o *RoundBudgetObserver) BeginStep(stepIdx int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.lastStepIndex != stepIdx {
		o.lastStepIndex = stepIdx
		o.stepCounted = false
	}
}

// IsUncountedTool reports whether a coordinator tool call is free (does not
// consume a lookup round), matching Bunny's BUNNY_UNCOUNTED_TOOLS.
func IsUncountedTool(name, rawInput string) bool {
	switch name {
	case "send_to_user",
		"assignment_create",
		"assignment_send",
		"assignment_summary",
		"assignment_claim_verdict",
		"remember",
		"cron_create",
		"cron_update",
		"cron_delete",
		"self_reminder",
		"bot_task_space_create",
		"bot_task_space_update",
		"bot_task_space_context_write",
		"ask_user":
		return true
	case "working_state":
		var payload struct {
			Action string `json:"action"`
		}
		if json.Unmarshal([]byte(rawInput), &payload) == nil {
			switch payload.Action {
			case "add", "update", "close":
				return true
			}
		}
		return false
	default:
		return false
	}
}

// CheckAndRecord checks whether a tool call should be blocked by the round cap
// and records its round consumption. Returns a non-empty refusal message if blocked.
func (o *RoundBudgetObserver) CheckAndRecord(toolName, rawInput string) (refusal string) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if IsUncountedTool(toolName, rawInput) {
		return ""
	}
	if !o.stepCounted {
		o.stepCounted = true
		o.countedRounds++
	}
	if o.countedRounds > BotRoundBlockAt {
		return fmt.Sprintf("主对话本轮调查轮次已达上限（%d 轮）。请停止继续自查，直接通过 assignment_create 委派任务，或基于已有事实调用 send_to_user 回复用户。", BotRoundBlockAt)
	}
	return ""
}

// SteeringReminder returns a one-time steering note when counted rounds reach
// the reminder threshold (3 for normal turns, 4 for review turns).
func (o *RoundBudgetObserver) SteeringReminder() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.reminded {
		return ""
	}
	threshold := BotRoundRemindAt
	if o.isReviewTurn {
		threshold = BotReviewRoundRemindAt
	}
	if o.countedRounds >= threshold {
		o.reminded = true
		return fmt.Sprintf("<system-reminder>你已经进行了 %d 轮信息查询。如果仍需要深入代码、文档或运行命令，请立刻用 assignment_create 派给任务会话执行，而不是继续在主对话里逐条查找。</system-reminder>", o.countedRounds)
	}
	return ""
}

// RecordSendToUser records a user-visible delivery and optional end_turn termination.
func (o *RoundBudgetObserver) RecordSendToUser(endTurn bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.deliveredSendToUser++
	if endTurn {
		o.turnTerminated = true
	}
}

// RecordContextWriteEndTurn marks turn termination after a successful context.md write.
func (o *RoundBudgetObserver) RecordContextWriteEndTurn() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.turnTerminated = true
}

// RecordSummaryConcluded increments the count of tasks closed via assignment_summary.
func (o *RoundBudgetObserver) RecordSummaryConcluded(count int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.concludedSummaries += count
}

// TurnTerminated reports whether a turn-terminating tool (`end_turn: true`) completed.
func (o *RoundBudgetObserver) TurnTerminated() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.turnTerminated
}

// DeliveredCount returns how many send_to_user calls delivered messages this turn.
func (o *RoundBudgetObserver) DeliveredCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.deliveredSendToUser
}

// NeedsDeliveryFollowUp returns true when the coordinator concluded one or more
// tasks via assignment_summary without ever notifying the user via send_to_user.
func (o *RoundBudgetObserver) NeedsDeliveryFollowUp() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.concludedSummaries > 0 && o.deliveredSendToUser == 0
}

// --- Deliverable & Done-When Check Parsing ---

var (
	reDeliverAssetsBlock = regexp.MustCompile(`(?s)<deliver-assets>(.*?)</deliver-assets>`)
	reMediaTag           = regexp.MustCompile(`<media\s+([^>]+)/?>`)
	reAttr               = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_-]*)="([^"]*)"`)
)

// ParseDeliverAssets extracts role="deliverable" and role="evidence" items from
// a delegated task's final reply `<deliver-assets>` block.
func ParseDeliverAssets(reply string) (deliverables, evidence []store.TaskAsset) {
	m := reDeliverAssetsBlock.FindStringSubmatch(reply)
	if m == nil {
		return nil, nil
	}
	block := m[1]
	for _, tag := range reMediaTag.FindAllStringSubmatch(block, -1) {
		attrs := make(map[string]string)
		for _, kv := range reAttr.FindAllStringSubmatch(tag[1], -1) {
			attrs[kv[1]] = kv[2]
		}
		src := strings.TrimSpace(attrs["src"])
		if src == "" {
			continue
		}
		asset := store.TaskAsset{
			Type: attrs["type"],
			Role: attrs["role"],
			Src:  src,
			Name: attrs["name"],
		}
		if asset.Type == "" {
			if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
				asset.Type = "link"
			} else {
				asset.Type = "file"
			}
		}
		switch asset.Role {
		case "deliverable":
			deliverables = append(deliverables, asset)
		case "evidence":
			evidence = append(evidence, asset)
		}
	}
	return deliverables, evidence
}

// ReviewCheckResult reports the outcome of one typed `done_when` verification check.
type ReviewCheckResult struct {
	Check  store.DoneWhenItem
	Passed bool
	Detail string
}

// EvaluateDoneWhenChecks executes Bunny's typed `done_when` checks
// (`file_exists`, `contains`, `not_contains`, `heading`) against workingDir.
func EvaluateDoneWhenChecks(workingDir string, items []store.DoneWhenItem) []ReviewCheckResult {
	var results []ReviewCheckResult
	for _, item := range items {
		if item.Kind == "" || item.File == "" {
			continue
		}
		fullPath := item.File
		if !filepath.IsAbs(fullPath) && workingDir != "" {
			fullPath = filepath.Join(workingDir, fullPath)
		}
		res := ReviewCheckResult{Check: item}
		data, err := os.ReadFile(fullPath)
		if err != nil {
			res.Passed = false
			res.Detail = fmt.Sprintf("file not readable: %v", err)
			results = append(results, res)
			continue
		}
		content := string(data)
		switch item.Kind {
		case "file_exists":
			res.Passed = true
			res.Detail = "exists"
		case "contains":
			passed, detail := checkContains(content, item.All, item.Any)
			res.Passed = passed
			res.Detail = detail
		case "not_contains":
			passed := true
			var hit string
			for _, needle := range append(item.All, item.Any...) {
				if needle != "" && strings.Contains(content, needle) {
					passed = false
					hit = needle
					break
				}
			}
			res.Passed = passed
			if passed {
				res.Detail = "clean"
			} else {
				res.Detail = fmt.Sprintf("unexpectedly contains %q", hit)
			}
		case "heading":
			passed := true
			for _, h := range item.All {
				if !hasMarkdownHeading(content, h) {
					passed = false
					res.Detail = fmt.Sprintf("missing heading %q", h)
					break
				}
			}
			if passed && len(item.Any) > 0 {
				passed = false
				for _, h := range item.Any {
					if hasMarkdownHeading(content, h) {
						passed = true
						break
					}
				}
				if !passed {
					res.Detail = "none of expected headings found"
				}
			}
			res.Passed = passed
			if passed {
				res.Detail = "heading matched"
			}
		}
		results = append(results, res)
	}
	return results
}

func checkContains(content string, all, any []string) (bool, string) {
	for _, needle := range all {
		if needle != "" && !strings.Contains(content, needle) {
			return false, fmt.Sprintf("missing required text %q", needle)
		}
	}
	if len(any) > 0 {
		matched := false
		for _, needle := range any {
			if needle != "" && strings.Contains(content, needle) {
				matched = true
				break
			}
		}
		if !matched {
			return false, "none of required alternatives matched"
		}
	}
	return true, "matched"
}

func hasMarkdownHeading(content, heading string) bool {
	target := strings.TrimSpace(strings.TrimLeft(heading, "#"))
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			h := strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
			if strings.EqualFold(h, target) {
				return true
			}
		}
	}
	return false
}
