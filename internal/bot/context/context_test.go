package botctx

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/bot/store"
	"github.com/stretchr/testify/require"
)

func TestSegmentContextBudget(t *testing.T) {
	t.Parallel()

	// 200k window, 32k max output -> outputReserve = 32k (< 50k quarter), E = 168k, S = 100.8k, B = 20.16k.
	b := ResolveSegmentContextBudget(BudgetInput{
		ContextWindow:   200_000,
		MaxOutputTokens: 32_000,
	})
	require.Equal(t, 32_000, b.OutputReserve)
	require.Equal(t, 168_000, b.EffectiveWindow)
	require.Equal(t, 100_800, b.SoftLine)
	require.Equal(t, 20_160, b.RebuildBudget)
	require.Equal(t, 100_800-20_000-2_500-20_160, b.SegmentGrowth)
	require.False(t, IsWeakCoordinatorModel(200_000, 32_000))

	// Very large window caps B at 25,000.
	large := ResolveSegmentContextBudget(BudgetInput{
		ContextWindow:   1_000_000,
		MaxOutputTokens: 64_000,
	})
	require.Equal(t, SegmentRebuildBudgetCapTokens, large.RebuildBudget)
	require.Equal(t, 7_500, large.Shares.Summary)     // 30%
	require.Equal(t, 5_500, large.Shares.RecentTurns) // 22%
	require.Equal(t, 5_000, large.Shares.UserWords)   // 20%
	require.Equal(t, 2_500, large.Shares.Ledger)      // 10%
	require.Equal(t, 2_500, large.Shares.Spaces)      // 10%
	require.Equal(t, 2_000, large.Shares.Status)      // 8%

	// Small 64k window -> weak coordinator (G < 24k).
	require.True(t, IsWeakCoordinatorModel(64_000, 8_192))
}

type stubTool struct {
	name string
	desc string
}

func (s *stubTool) Info() fantasy.ToolInfo {
	return fantasy.ToolInfo{Name: s.name, Description: s.desc, Parameters: map[string]any{}}
}
func (s *stubTool) Run(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.NewTextResponse("ok"), nil
}
func (s *stubTool) ProviderOptions() fantasy.ProviderOptions   { return nil }
func (s *stubTool) SetProviderOptions(fantasy.ProviderOptions) {}

func TestFrozenTurnPrefixes(t *testing.T) {
	t.Parallel()

	fp := NewFrozenTurnPrefixes()
	t0 := time.Now()
	t1Tool := &stubTool{name: "send_to_user", desc: "v1"}

	// First turn initializes both prompt and tools.
	r1 := fp.Apply(FrozenPrefixInput{
		SessionID:    "s1",
		Now:          t0,
		CacheTTL:     5 * time.Minute,
		ModelKey:     "anthropic/claude",
		SystemPrompt: "prompt-v1",
		Tools:        []fantasy.AgentTool{t1Tool},
	})
	require.Equal(t, RefreshFirstTurn, r1.SystemPromptReason)
	require.Equal(t, RefreshFirstTurn, r1.ToolsReason)
	require.Equal(t, "prompt-v1", r1.SystemPrompt)

	// Second turn within TTL keeps frozen prompt and frozen tool schema even if live changed.
	r2 := fp.Apply(FrozenPrefixInput{
		SessionID:          "s1",
		Now:                t0.Add(1 * time.Minute),
		CacheTTL:           5 * time.Minute,
		LastModelRequestAt: t0,
		ModelKey:           "anthropic/claude",
		SystemPrompt:       "prompt-v2-ignored",
		Tools:              []fantasy.AgentTool{&stubTool{name: "send_to_user", desc: "v2"}, &stubTool{name: "new_tool", desc: "x"}},
	})
	require.Equal(t, RefreshNone, r2.SystemPromptReason)
	require.Equal(t, RefreshNone, r2.ToolsReason)
	require.Equal(t, "prompt-v1", r2.SystemPrompt)
	require.Len(t, r2.Tools, 1)
	require.Equal(t, "v1", r2.Tools[0].Info().Description)

	// MemoryEdited refreshes prompt ONLY, keeping tools frozen.
	fp.MemoryEdited()
	r3 := fp.Apply(FrozenPrefixInput{
		SessionID:          "s1",
		Now:                t0.Add(2 * time.Minute),
		CacheTTL:           5 * time.Minute,
		LastModelRequestAt: t0.Add(1 * time.Minute),
		ModelKey:           "anthropic/claude",
		SystemPrompt:       "prompt-v3-memory",
		Tools:              []fantasy.AgentTool{&stubTool{name: "send_to_user", desc: "v3"}},
	})
	require.Equal(t, RefreshMemoryEdited, r3.SystemPromptReason)
	require.Equal(t, RefreshNone, r3.ToolsReason)
	require.Equal(t, "prompt-v3-memory", r3.SystemPrompt)
	require.Equal(t, "v1", r3.Tools[0].Info().Description)

	// ToolSettingsChanged refreshes tools ONLY, keeping prompt frozen.
	fp.ToolSettingsChanged()
	r4 := fp.Apply(FrozenPrefixInput{
		SessionID:          "s1",
		Now:                t0.Add(3 * time.Minute),
		CacheTTL:           5 * time.Minute,
		LastModelRequestAt: t0.Add(2 * time.Minute),
		ModelKey:           "anthropic/claude",
		SystemPrompt:       "prompt-v4-ignored",
		Tools:              []fantasy.AgentTool{&stubTool{name: "send_to_user", desc: "v4"}},
	})
	require.Equal(t, RefreshNone, r4.SystemPromptReason)
	require.Equal(t, RefreshToolSettingsChanged, r4.ToolsReason)
	require.Equal(t, "prompt-v3-memory", r4.SystemPrompt)
	require.Equal(t, "v4", r4.Tools[0].Info().Description)

	// SegmentRebuilt refreshes both.
	fp.SegmentRebuilt("s1")
	r5 := fp.Apply(FrozenPrefixInput{
		SessionID:          "s1",
		Now:                t0.Add(3*time.Minute + 10*time.Second),
		CacheTTL:           5 * time.Minute,
		LastModelRequestAt: t0.Add(3 * time.Minute),
		ModelKey:           "anthropic/claude",
		SystemPrompt:       "prompt-v5",
		Tools:              []fantasy.AgentTool{&stubTool{name: "send_to_user", desc: "v5"}},
	})
	require.Equal(t, RefreshSegmentRebuild, r5.SystemPromptReason)
	require.Equal(t, RefreshSegmentRebuild, r5.ToolsReason)
	require.Equal(t, "prompt-v5", r5.SystemPrompt)
	require.Equal(t, "v5", r5.Tools[0].Info().Description)

	// Cache expiry refreshes both.
	r6 := fp.Apply(FrozenPrefixInput{
		SessionID:          "s1",
		Now:                t0.Add(15 * time.Minute),
		CacheTTL:           5 * time.Minute,
		LastModelRequestAt: t0.Add(3 * time.Minute),
		ModelKey:           "anthropic/claude",
		SystemPrompt:       "prompt-v6",
		Tools:              []fantasy.AgentTool{&stubTool{name: "send_to_user", desc: "v6"}},
	})
	require.Equal(t, RefreshCacheExpired, r6.SystemPromptReason)
	require.Equal(t, RefreshCacheExpired, r6.ToolsReason)
}

func TestWorkingStateRenderAndTruncation(t *testing.T) {
	t.Parallel()

	now := time.Now().UnixMilli()
	entries := []store.WorkingStateEntry{
		{ID: "ws_1", Kind: store.LedgerKindConstraint, Scope: "global", Text: "Always use tables for weekly reports", Status: store.LedgerStatusActive, UpdatedBy: store.LedgerActorUser, CreatedAtMs: now - 1000},
		{ID: "ws_2", Kind: store.LedgerKindCorrection, Scope: "global", Text: "Use Go 1.27 not Go 1.24", Replaces: "Go 1.24", Status: store.LedgerStatusActive, UpdatedBy: store.LedgerActorFront, CreatedAtMs: now - 900},
		{ID: "ws_3", Kind: store.LedgerKindOpenQuestion, Scope: "global", Text: "Which DB host to target for staging?", Status: store.LedgerStatusActive, UpdatedBy: store.LedgerActorFront, CreatedAtMs: now - 800},
		{ID: "ws_4", Kind: store.LedgerKindContextGap, Scope: "space:spc_1", Text: "Record OAuth redirect URL in context.md", Status: store.LedgerStatusActive, UpdatedBy: store.LedgerActorCompactor, CreatedAtMs: now - 700},
		{ID: "ws_closed_recent", Kind: store.LedgerKindOpenQuestion, Scope: "global", Text: "Who owns billing?", Status: store.LedgerStatusDone, CloseReason: store.LedgerCloseAnswered, CloseNote: "Ada owns it", UpdatedBy: store.LedgerActorUser, CreatedAtMs: now - 600, ClosedAtMs: now - 1000},
		{ID: "ws_closed_old", Kind: store.LedgerKindOpenQuestion, Scope: "global", Text: "Old expired question", Status: store.LedgerStatusDone, CloseReason: store.LedgerCloseDone, UpdatedBy: store.LedgerActorUser, CreatedAtMs: now - ClosedEntryInjectionMs - 5000, ClosedAtMs: now - ClosedEntryInjectionMs - 1000},
		{ID: "ws_super", Kind: store.LedgerKindConstraint, Scope: "global", Text: "Superseded rule", Status: store.LedgerStatusSuperseded, UpdatedBy: store.LedgerActorUser, CreatedAtMs: now - 500},
	}

	// Only active + closed within 7 days are injected; superseded and >7d closed are excluded.
	hdr := RenderWorkingStateHeader(entries, now, 2_000)
	require.Contains(t, hdr.Text, "ws_1")
	require.Contains(t, hdr.Text, "ws_2")
	require.Contains(t, hdr.Text, "ws_closed_recent")
	require.NotContains(t, hdr.Text, "ws_closed_old")
	require.NotContains(t, hdr.Text, "ws_super")

	// Tight budget truncates closed entries first, keeping constraints/corrections last.
	tight := RenderWorkingStateHeader(entries, now, 85)
	require.Greater(t, tight.Truncated, 0)
	require.Contains(t, tight.Text, "ws_1")
	require.NotContains(t, tight.Text, "ws_closed_recent")

	// Delta mode silently absorbs coordinator's own writes (`front`), reports user edits and un-handed-off compactor writes.
	delta := RenderWorkingStateDelta(entries, now, map[string]string{}, 2_500)
	joined := strings.Join(delta.Lines, "\n")
	require.Contains(t, joined, "ws_1")    // user added
	require.Contains(t, joined, "ws_4")    // compactor added, handoffAtMs == 0
	require.NotContains(t, joined, "ws_2") // front added -> silently absorbed
	require.NotContains(t, joined, "ws_3") // front added -> silently absorbed

	// Global constraint excerpt includes ONLY active global constraints (not corrections/open_questions/space-scoped).
	excerpt := RenderGlobalConstraintExcerpt(entries, 500)
	require.Len(t, excerpt, 2)
	require.Contains(t, excerpt[1], "Always use tables")
}

func TestRecallPrecheck(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	require.NoError(t, err)
	defer st.Close()

	now := time.Now().UnixMilli()
	// Archived message outside front context containing a very rare entity (`tsk_alpha99`).
	_, err = st.AppendMessage(ctx, store.Message{
		ID:          "msg_old_1",
		SessionID:   "main",
		SegmentID:   "seg_1",
		TurnID:      "turn_1",
		Active:      false,
		Role:        store.RoleUser,
		UserKind:    store.UserKindTyped,
		Display:     true,
		Parts:       []store.MessagePart{{Type: "text", Text: "请把 tsk_alpha99 的定价引擎报告存到 pricing-engine/v2.3.1.md"}},
		VisibleText: "请把 tsk_alpha99 的定价引擎报告存到 pricing-engine/v2.3.1.md",
		CreatedAtMs: now - 60_000,
		UpdatedAtMs: now - 60_000,
	})
	require.NoError(t, err)

	// Front message that must NOT be surfaced by precheck.
	_, err = st.AppendMessage(ctx, store.Message{
		ID:          "msg_front_1",
		SessionID:   "main",
		SegmentID:   "seg_2",
		TurnID:      "turn_2",
		Active:      true,
		Role:        store.RoleUser,
		UserKind:    store.UserKindTyped,
		Display:     true,
		Parts:       []store.MessagePart{{Type: "text", Text: "pricing-engine 还在跑"}},
		VisibleText: "pricing-engine 还在跑",
		CreatedAtMs: now - 10_000,
		UpdatedAtMs: now - 10_000,
	})
	require.NoError(t, err)

	res := PrecheckConversation(ctx, st, PrecheckInput{
		SessionID:              "main",
		UserText:               "上次说的 tsk_alpha99 报告怎么样了？",
		FrontContextMessageIDs: map[string]struct{}{"msg_front_1": {}},
	})
	require.True(t, res.Trace.Trusted)
	require.Len(t, res.Pointers, 1)
	require.Equal(t, "msg_old_1", res.Pointers[0].MessageID)
	require.Contains(t, RenderPrecheckPointers(res.Pointers), "[msg_old_1]")
}

func TestStateDeltaBlockAndTaskOverflow(t *testing.T) {
	t.Parallel()

	now := time.Now().UnixMilli()
	var tasks []store.AssignmentTask
	for i := range 12 {
		status := store.TaskStatusRunning
		if i == 0 {
			status = store.TaskStatusWaitingApproval
		} else if i == 1 {
			status = store.TaskStatusError
		}
		tasks = append(tasks, store.AssignmentTask{
			SessionID:   "tsk_" + string(rune('a'+i)),
			Title:       "Task " + string(rune('A'+i)),
			Status:      status,
			LastError:   "boom",
			UpdatedAtMs: now - int64(i*1000),
		})
	}

	out := RenderStateDeltaBlock(StateBlockInput{
		SessionID:   "main",
		NowMs:       now,
		WakeReasons: []botctxWakeReasonAlias{WakeUser},
		HasBaseline: false,
		Tasks:       tasks,
	})
	require.Equal(t, "full", out.Mode)
	require.Contains(t, out.Text, `<wake reasons="user" />`)
	require.Contains(t, out.Text, `<mcode-state mode="full">`)
	// Attention row comes first, error second, and overflow reports 2 unlisted tasks marked pending.
	idxAttn := strings.Index(out.Text, "[等你批准]")
	idxErr := strings.Index(out.Text, "[出错]")
	require.True(t, idxAttn > 0 && idxErr > idxAttn)
	require.Contains(t, out.Text, "另有 2 个任务变化未列出")
	require.Equal(t, "pending", out.BaselineUpdates["task:tsk_k"])
	require.Equal(t, "pending", out.BaselineUpdates["task:tsk_l"])

	// Transition from waiting_approval -> running emits explicit recovery label.
	recovered := RenderStateDeltaBlock(StateBlockInput{
		SessionID:   "main",
		NowMs:       now + 5000,
		WakeReasons: []WakeReason{WakeUser},
		HasBaseline: true,
		Baseline:    map[string]string{"task:tsk_a": "attention:waiting_approval"},
		Tasks: []store.AssignmentTask{{
			SessionID:   "tsk_a",
			Title:       "Task A",
			Status:      store.TaskStatusRunning,
			UpdatedAtMs: now + 5000,
		}},
	})
	require.Equal(t, "delta", recovered.Mode)
	require.Contains(t, recovered.Text, "[已处理，恢复进行中]")
}

type botctxWakeReasonAlias = WakeReason

func TestStrictCheckpointParserAndReferences(t *testing.T) {
	t.Parallel()

	valid := `## 目标与当前话题
和用户沟通用的语言：中文
推进 Crush Bot 模式实现。

## 进行中的事与下一步
任务照常进行，不要从头开始，不要重新确认已经定下的事。

## 刚完成的事
完成了存储层设计。

## 等待中的事
等待上下文管理单测通过。

## 检索线索
- 分段预算公式：参考 消息 1 与 消息 2

<ledger_delta>
{"op":"add","kind":"constraint","scope":"global","text":"必须忠实实现分段上下文管理","source":1}
{"op":"add","kind":"context_gap","scope":"space:spc_1","text":"同步新协议版本","source":2}
</ledger_delta>
<media_descriptions>
{"asset":"ast_1","source":1,"description":"没有看过内容，根据文件名判断是架构图","seen":false}
</media_descriptions>`

	parsed, err := ParseSegmentCheckpoint(valid)
	require.NoError(t, err)
	require.Len(t, parsed.Sections, 5)
	require.Len(t, parsed.Ledger, 2)
	require.Len(t, parsed.Media, 1)

	index := []MessageIndexEntry{
		{Number: 1, DisplayMessageID: "msg_101", Role: "user", TimestampMs: 1000},
		{Number: 2, DisplayMessageID: "msg_102", Role: "coordinator", TimestampMs: 2000},
	}
	resolved := ResolveSummaryReferences(parsed, index)
	require.Contains(t, resolved.Sections[4].Body, "[msg_101]")
	require.Contains(t, resolved.Sections[4].Body, "[msg_102]")

	refs := ResolveCheckpointReferences(
		"main",
		resolved,
		index,
		[]CoveredAssetRef{{AssetID: "ast_1", MessageID: "msg_101", Source: 1}},
		map[string]bool{"spc_1": true},
		3000,
	)
	require.Len(t, refs.LedgerOps, 2)
	require.Equal(t, "msg_101", refs.LedgerOps[0].SourceMessageID)
	require.Len(t, refs.Media, 1)

	// Tolerate unclosed empty <media_descriptions> at EOF.
	unclosedEmpty := strings.Replace(valid, "<media_descriptions>\n{\"asset\":\"ast_1\",\"source\":1,\"description\":\"没有看过内容，根据文件名判断是架构图\",\"seen\":false}\n</media_descriptions>", "<media_descriptions>", 1)
	p2, err := ParseSegmentCheckpoint(unclosedEmpty)
	require.NoError(t, err)
	require.Empty(t, p2.Media)

	// Reject unseen media without required prefix.
	badMedia := strings.Replace(valid, "没有看过内容，根据文件名判断是架构图", "这是一张架构图", 1)
	_, err = ParseSegmentCheckpoint(badMedia)
	require.Error(t, err)

	// Reject wrong section count.
	_, err = ParseSegmentCheckpoint("## 目标与当前话题\nhello\n<ledger_delta>\n</ledger_delta>\n<media_descriptions>\n</media_descriptions>")
	require.Error(t, err)
}

func TestHandoffHeaderRetentionAndEmergencyRebuild(t *testing.T) {
	t.Parallel()

	now := time.Now().UnixMilli()
	budget := ResolveSegmentContextBudget(BudgetInput{ContextWindow: 200_000, MaxOutputTokens: 16_000})

	// Handoff header preserves `检索线索` even when summary overflows share.
	longBody := strings.Repeat("这是一段很长的历史摘要说明，用来测试截断逻辑。", 200)
	hdr := RenderHandoffHeader(HandoffRenderInput{
		Sections: []SummarySection{
			{Heading: SegmentSummaryHeadings[0], Body: "和用户沟通用的语言：中文\n" + longBody},
			{Heading: SegmentSummaryHeadings[1], Body: longBody},
			{Heading: SegmentSummaryHeadings[2], Body: "（无）"},
			{Heading: SegmentSummaryHeadings[3], Body: "（无）"},
			{Heading: SegmentSummaryHeadings[4], Body: "- 关键线索：[msg_old_1] 定价规则"},
		},
		Material: HandoffMaterial{
			LedgerSection:      WorkingStateHeaderSection{Text: "近期约定：无。"},
			SegmentStartedAtMs: now,
		},
		Shares: SegmentRebuildShares{Summary: 250, Ledger: 100, Status: 100, Spaces: 100},
	})
	require.Contains(t, hdr.Summary, "<bot-handoff>")
	require.Contains(t, hdr.Summary, "### 检索线索")
	require.Contains(t, hdr.Summary, "[msg_old_1]")

	// Retention strips delta blocks, reduces reports, and drops thinking.
	records := []store.Message{
		{ID: "msg-delta-1", TurnID: "t1", Role: store.RoleCustom, CustomType: store.CustomTypeStateDelta, Parts: []store.MessagePart{{Type: "text", Text: "<mcode-state>"}}},
		{ID: "msg-u1", TurnID: "t1", Role: store.RoleUser, UserKind: store.UserKindTyped, VisibleText: "你好", Parts: []store.MessagePart{{Type: "text", Text: "你好"}}},
		{ID: "msg-a1", TurnID: "t1", Role: store.RoleAssistant, VisibleText: "你好！", Parts: []store.MessagePart{{Type: "thinking", Text: "secret thought"}, {Type: "text", Text: "你好！"}}},
		{ID: "msg-rep", TurnID: "t2", Role: store.RoleUser, UserKind: store.UserKindReport, TaskID: "tsk_1", VisibleText: "<task-report>big report</task-report>", Parts: []store.MessagePart{{Type: "text", Text: "<task-report>big report</task-report>"}}},
	}
	plan := PlanRetention(RetentionInput{
		Records:           records,
		RecentTurnsTokens: 1_000,
		UserWordsTokens:   500,
		TaskConclusions:   map[string]string{"tsk_1": "全部测试通过"},
		DropThinking:      true,
		TimestampMs:       now,
	})
	for _, it := range plan.Items {
		require.False(t, IsDeltaBlock(it.Message), "delta blocks must be stripped from retained turns")
		for _, p := range it.Message.Parts {
			require.NotEqual(t, "thinking", p.Type, "thinking blocks must be stripped when DropThinking=true")
		}
	}
	foundDigest := false
	for _, it := range plan.Items {
		if strings.Contains(it.Message.TextContent(), "全部测试通过") {
			foundDigest = true
		}
	}
	require.True(t, foundDigest, "report must be reduced to one-line ReportDigestLine")

	// Failure classification skips 401/429 and maps safety/context_overflow accurately.
	require.False(t, ClassifyTurnFailure(errors.New("unauthorized"), 401).Recoverable)
	require.False(t, ClassifyTurnFailure(errors.New("rate limit"), 429).Recoverable)
	require.Equal(t, LevelStandard, ClassifyTurnFailure(errors.New("context_length_exceeded"), 400).Level)
	require.Equal(t, LevelSafety, ClassifyTurnFailure(errors.New("content_filter triggered"), 400).Level)

	// Emergency rebuild at safety level spills running-turn tool results and writes ## 异常说明.
	emgDir := t.TempDir()
	emgRecords := []store.Message{
		{ID: "msg-u2", TurnID: "t_run", Role: store.RoleUser, UserKind: store.UserKindTyped, VisibleText: "检查日志", Parts: []store.MessagePart{{Type: "text", Text: "检查日志"}}},
		{ID: "msg-tool2", TurnID: "t_run", Role: store.RoleTool, Parts: []store.MessagePart{{Type: "tool_result", ToolCallID: "call_1", ToolName: "session_messages", ToolOutput: strings.Repeat("log line\n", 500)}}},
	}
	emgOut, err := BuildEmergencyRebuild(EmergencyRebuildInput{
		SessionID:      "main",
		TurnID:         "t_run",
		Classification: FailureClassification{Recoverable: true, Category: "safety", ErrorCode: 400, Excerpt: "content_filter", Level: LevelSafety},
		ActiveRecords:  emgRecords,
		Material:       HandoffMaterial{LedgerSection: WorkingStateHeaderSection{Text: "近期约定：无。"}, SegmentStartedAtMs: now},
		Budget:         budget,
		EmergencyDir:   emgDir,
		NowMs:          now,
	})
	require.NoError(t, err)
	require.Contains(t, emgOut.HeaderSummary, "## 异常说明")
	require.Contains(t, emgOut.HeaderSummary, EmergencySafetySummaryNote)
	require.Equal(t, 1, emgOut.Replaced["tool_result"])

	// Manual context reset lists unreplied user messages by ID.
	resetHdr := BuildManualResetHeader(
		[]store.Message{
			{ID: "msg-replied", Role: store.RoleUser, UserKind: store.UserKindTyped, VisibleText: "old"},
			{ID: "msg-reply", Role: store.RoleAssistant, VisibleText: "done"},
			{ID: "msg-unreplied", Role: store.RoleUser, UserKind: store.UserKindTyped, VisibleText: "请帮我查一下部署状态"},
		},
		HandoffMaterial{LedgerSection: WorkingStateHeaderSection{Text: "近期约定：无。"}, SegmentStartedAtMs: now},
		budget.Shares,
		now,
	)
	require.Contains(t, resetHdr.Summary, "## 重置说明")
	require.Contains(t, resetHdr.Summary, "msg-unreplied")
	require.NotContains(t, resetHdr.Summary, "msg-replied")
}
