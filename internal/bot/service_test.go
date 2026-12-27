package bot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/catwalk/v3/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/agent"
	botctx "github.com/charmbracelet/crush/internal/bot/context"
	"github.com/charmbracelet/crush/internal/bot/store"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

type scriptedModel struct {
	mu      sync.Mutex
	calls   []fantasy.Call
	handler func(idx int, call fantasy.Call) (*fantasy.Response, error)
}

func (m *scriptedModel) Provider() string { return "mock" }
func (m *scriptedModel) Model() string    { return "mock-coordinator" }
func (m *scriptedModel) Generate(_ context.Context, _ fantasy.Call) (*fantasy.Response, error) {
	return nil, errors.New("non-streaming Generate must not be called by Bot (Anthropic requires Stream for large max_tokens)")
}
func (m *scriptedModel) Stream(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	m.mu.Lock()
	idx := len(m.calls)
	m.calls = append(m.calls, call)
	h := m.handler
	m.mu.Unlock()
	resp, err := h(idx, call)
	if err != nil {
		return nil, err
	}
	return func(yield func(fantasy.StreamPart) bool) {
		if resp == nil {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
			return
		}
		for i, c := range resp.Content {
			switch p := c.(type) {
			case fantasy.ReasoningContent:
				id := "r-" + string(rune('a'+i))
				if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningStart, ID: id}) {
					return
				}
				if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningDelta, ID: id, Delta: p.Text, ProviderMetadata: p.ProviderMetadata}) {
					return
				}
				if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningEnd, ID: id}) {
					return
				}
			case fantasy.TextContent:
				id := "t-" + string(rune('a'+i))
				if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: id}) {
					return
				}
				if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: id, Delta: p.Text}) {
					return
				}
				if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: id, ProviderMetadata: p.ProviderMetadata}) {
					return
				}
			case fantasy.ToolCallContent:
				if !yield(fantasy.StreamPart{
					Type:             fantasy.StreamPartTypeToolCall,
					ID:               p.ToolCallID,
					ToolCallName:     p.ToolName,
					ToolCallInput:    p.Input,
					ProviderExecuted: p.ProviderExecuted,
					ProviderMetadata: p.ProviderMetadata,
				}) {
					return
				}
			}
		}
		yield(fantasy.StreamPart{
			Type:             fantasy.StreamPartTypeFinish,
			Usage:            resp.Usage,
			FinishReason:     resp.FinishReason,
			ProviderMetadata: resp.ProviderMetadata,
		})
	}, nil
}
func (m *scriptedModel) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return nil, errors.New("unused")
}
func (m *scriptedModel) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return nil, errors.New("unused")
}

func newTestBotService(t *testing.T, mdl *scriptedModel, optsFn func(*Options)) *Service {
	t.Helper()
	opts := Options{
		HomeDir:      t.TempDir(),
		HelperAgents: true,
		ReviewChecks: true,
		ModelProvider: func(context.Context) (agent.Model, error) {
			return agent.Model{
				Model: mdl,
				CatwalkCfg: catwalk.Model{
					ID:               "mock-coordinator",
					ContextWindow:    200_000,
					DefaultMaxTokens: 16_000,
				},
				ModelCfg: config.SelectedModel{
					Provider: "mock",
					Model:    "mock-coordinator",
				},
			}, nil
		},
	}
	if optsFn != nil {
		optsFn(&opts)
	}
	svc, err := NewService(context.Background(), nil, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Close() })
	return svc
}

func promptAllText(p fantasy.Prompt) string {
	var sb strings.Builder
	for _, msg := range p {
		for _, part := range msg.Content {
			if tp, ok := fantasy.AsMessagePart[fantasy.TextPart](part); ok {
				sb.WriteString(tp.Text)
				sb.WriteByte('\n')
			}
		}
	}
	return sb.String()
}

func TestBotDeltaInjectionCompactionAndRecallAcrossSegments(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mdl := &scriptedModel{}
	mdl.handler = func(idx int, call fantasy.Call) (*fantasy.Response, error) {
		switch idx {
		case 0:
			// Turn 1: full mode state block. Send reply with end_turn=true.
			return &fantasy.Response{
				Content: fantasy.ResponseContent{
					fantasy.ToolCallContent{
						ToolCallID: "tc_1",
						ToolName:   "send_to_user",
						Input:      `{"content":["收到，已记下定价代号 tsk_zeta42"],"end_turn":true}`,
					},
				},
			}, nil
		case 1:
			// Turn 2: delta mode state block; coordinator replies directly.
			return &fantasy.Response{
				Content: fantasy.ResponseContent{
					fantasy.ToolCallContent{
						ToolCallID: "tc_2",
						ToolName:   "send_to_user",
						Input:      `{"content":["好的，已看到外部修改"],"end_turn":true}`,
					},
				},
			}, nil
		case 2:
			// Compaction call: produce strict 5-section + 2-block output.
			return &fantasy.Response{
				Content: fantasy.ResponseContent{
					fantasy.TextContent{Text: `## 目标与当前话题
和用户沟通用的语言：中文
跟踪定价方案。

## 进行中的事与下一步
任务照常进行，不要从头开始，不要重新确认已经定下的事。

## 刚完成的事
记录了用户约束。

## 等待中的事
（无）

## 检索线索
- 定价方案：参考 消息 1 的 tsk_zeta42

<ledger_delta>
{"op":"add","kind":"constraint","scope":"global","text":"所有报告必须包含数据来源","source":1}
</ledger_delta>
<media_descriptions>
</media_descriptions>`},
				},
			}, nil
		default:
			// Turn 3 after compaction: full mode + recall pointer for archived tsk_zeta42!
			return &fantasy.Response{
				Content: fantasy.ResponseContent{
					fantasy.ToolCallContent{
						ToolCallID: "tc_3",
						ToolName:   "send_to_user",
						Input:      `{"content":["已查到早前记录"],"end_turn":true}`,
					},
				},
			}, nil
		}
	}

	svc := newTestBotService(t, mdl, nil)

	// Create a space before turn 1 so baseline captures it.
	sp, err := svc.Spaces().Create(ctx, "定价重构", "完成定价引擎迁移", "", nil, "")
	require.NoError(t, err)

	// Turn 1: no baseline yet -> emits `<mcode-state mode="full">`.
	require.NoError(t, svc.RunTurnSync(ctx, []botctx.WakeReason{botctx.WakeUser}, store.UserKindTyped, "记住代号 tsk_zeta42 的定价方案", nil))
	require.Len(t, mdl.calls, 1)
	turn1Text := promptAllText(mdl.calls[0].Prompt)
	require.Contains(t, turn1Text, `<wake reasons="user" />`)
	require.Contains(t, turn1Text, `<mcode-state mode="full">`)

	// External user edit to space context.md and external ledger entry -> must appear in Turn 2 delta!
	summary := "## 最新进展\n用户手动补充了新的合规要求"
	_, err = svc.Spaces().WriteContext(ctx, sp.ID, sp.ContextRevision, &summary, nil, "", false)
	require.NoError(t, err)
	_, err = svc.Store().AddWorkingStateEntry(ctx, store.WorkingStateEntry{
		Kind:      store.LedgerKindConstraint,
		Scope:     "global",
		Text:      "周报一律用中文表格",
		UpdatedBy: store.LedgerActorUser,
	})
	require.NoError(t, err)

	// Turn 2: baseline exists -> emits `<mcode-state mode="delta">` with user's edits!
	require.NoError(t, svc.RunTurnSync(ctx, []botctx.WakeReason{botctx.WakeUser}, store.UserKindTyped, "继续推进吧", nil))
	require.Len(t, mdl.calls, 2)
	turn2Text := promptAllText(mdl.calls[1].Prompt)
	require.Contains(t, turn2Text, `<mcode-state mode="delta">`)
	require.Contains(t, turn2Text, "context.md 被改过")
	require.Contains(t, turn2Text, "周报一律用中文表格")

	// Trigger manual segment compaction!
	require.NoError(t, svc.CompactNow(ctx))
	require.Len(t, mdl.calls, 3)

	// Verify compactor ledger delta was applied durably!
	entries, err := svc.Store().ListWorkingStateEntries(ctx)
	require.NoError(t, err)
	foundCompactorRule := false
	for _, e := range entries {
		if strings.Contains(e.Text, "所有报告必须包含数据来源") {
			foundCompactorRule = true
		}
	}
	require.True(t, foundCompactorRule, "compactor ledger delta must be persisted")

	// Verify active segment starts with `<bot-handoff>` containing the new ledger rule.
	active, err := svc.Store().ListActiveSegment(ctx, svc.MainSessionID())
	require.NoError(t, err)
	require.NotEmpty(t, active)
	require.Equal(t, store.RoleCompactionSummary, active[0].Role)
	require.Contains(t, active[0].TextContent(), "<bot-handoff>")
	require.Contains(t, active[0].TextContent(), "所有报告必须包含数据来源")

	// Verify baseline was cleared by compaction -> Turn 3 emits `mode="full"`!
	require.NoError(t, svc.RunTurnSync(ctx, []botctx.WakeReason{botctx.WakeUser}, store.UserKindTyped, "查一下之前的 tsk_zeta42", nil))
	require.Len(t, mdl.calls, 4)
	turn3Text := promptAllText(mdl.calls[3].Prompt)
	require.Contains(t, turn3Text, `<mcode-state mode="full">`)

	// Verify conversation_search still finds original message across compacted segments.
	hits, err := svc.Store().SearchMessages(ctx, store.SearchOptions{
		SessionID: svc.MainSessionID(),
		Query:     "tsk_zeta42",
		Limit:     10,
	})
	require.NoError(t, err)
	require.NotEmpty(t, hits)
}

func TestBotEmergencyRebuildAndSilentTurn(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mdl := &scriptedModel{}
	var capturedSessionIDs []string
	mdl.handler = func(idx int, call fantasy.Call) (*fantasy.Response, error) {
		capturedSessionIDs = append(capturedSessionIDs, call.Headers["x-session-id"])
		switch idx {
		case 0:
			// Simulate context_length_exceeded -> triggers zero-LLM emergency rebuild + session rotation!
			return nil, &fantasy.ProviderError{StatusCode: 400, Message: "context_length_exceeded"}
		case 1:
			// Retried request after emergency rebuild succeeds!
			return &fantasy.Response{
				Content: fantasy.ResponseContent{
					fantasy.ToolCallContent{
						ToolCallID: "tc_ok",
						ToolName:   "send_to_user",
						Input:      `{"content":["恢复成功"],"end_turn":true}`,
					},
				},
			}, nil
		default:
			// System cron turn with no send_to_user -> silent turn!
			return &fantasy.Response{
				Content: fantasy.ResponseContent{
					fantasy.TextContent{Text: "internal thinking: nothing new to report"},
				},
			}, nil
		}
	}

	svc := newTestBotService(t, mdl, nil)
	evCh := svc.SubscribeEvents(ctx)

	// Turn 1 fails first attempt with context_length_exceeded, rebuilds zero-LLM, rotates x-session-id, and succeeds!
	require.NoError(t, svc.RunTurnSync(ctx, []botctx.WakeReason{botctx.WakeUser}, store.UserKindTyped, "帮我整理资料", nil))
	require.Len(t, mdl.calls, 2)
	require.NotEqual(t, capturedSessionIDs[0], capturedSessionIDs[1], "emergency rebuild must rotate providerSessionId")
	require.Contains(t, promptAllText(mdl.calls[1].Prompt), "## 异常说明")

	// Turn 2: cron wake with no send_to_user finishes with Silent == true.
	require.NoError(t, svc.RunTurnSync(ctx, []botctx.WakeReason{botctx.WakeCron}, store.UserKindSystem, "[System CronTask] daily check", nil))
	sawSilentFinish := false
	deadline := time.After(2 * time.Second)
	for !sawSilentFinish {
		select {
		case ev := <-evCh:
			if ev.Payload.Type == EventTurnFinish && ev.Payload.Silent {
				sawSilentFinish = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for silent EventTurnFinish")
		}
	}
	require.True(t, sawSilentFinish, "system-woken turn with no send_to_user must emit Silent=true")

	// Manual context reset preserves archived messages and creates a fresh reset header.
	oldSeg := svc.Status(ctx).SegmentID
	newSeg, err := svc.ResetContext(ctx)
	require.NoError(t, err)
	require.NotEqual(t, oldSeg, newSeg)
	active, err := svc.Store().ListActiveSegment(ctx, svc.MainSessionID())
	require.NoError(t, err)
	require.Len(t, active, 1)
	require.Contains(t, active[0].TextContent(), "## 重置说明")
}

func TestVerdictGateAndDoneWhenChecks(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mdl := &scriptedModel{}
	svc := newTestBotService(t, mdl, func(o *Options) {
		o.VerdictGate = true
		o.ReviewChecks = true
	})

	// Create a temp project dir with a deliverable file.
	projDir := t.TempDir()
	reportPath := filepath.Join(projDir, "report.md")
	require.NoError(t, os.WriteFile(reportPath, []byte("# Final Summary\nStatus: READY\n"), 0o644))

	// Evaluate typed done_when checks.
	checks := EvaluateDoneWhenChecks(projDir, []store.DoneWhenItem{
		{Kind: "file_exists", File: "report.md"},
		{Kind: "heading", File: "report.md", All: []string{"Final Summary"}},
		{Kind: "contains", File: "report.md", All: []string{"READY"}},
		{Kind: "not_contains", File: "report.md", All: []string{"TODO"}},
	})
	require.Len(t, checks, 4)
	for _, c := range checks {
		require.True(t, c.Passed, "check %s failed: %s", c.Check.Kind, c.Detail)
	}

	// Test deliverable XML parser.
	deliv, evid := ParseDeliverAssets(`Done!
<deliver-assets>
<media type="file" role="deliverable" src="report.md" name="Final Report" />
<media type="file" role="evidence" src="screenshot.png" name="Check" />
</deliver-assets>`)
	require.Len(t, deliv, 1)
	require.Equal(t, "report.md", deliv[0].Src)
	require.Len(t, evid, 1)

	// Test two-step verdict gate enforcement.
	task, err := svc.Assignments().Create(ctx, svc.MainSessionID(), CreateAssignmentInput{
		Title:   "Build report",
		Content: "Write report.md",
		Project: projDir,
	})
	require.NoError(t, err)
	// Transition task to reviewing so it can be gated.
	task.Status = store.TaskStatusReviewing
	_, err = svc.Store().UpsertTask(ctx, task)
	require.NoError(t, err)

	// Dispatch review_of task -> gates original task.
	_, err = svc.Assignments().Create(ctx, svc.MainSessionID(), CreateAssignmentInput{
		Title:             "Verify report",
		Content:           "Check report.md",
		Project:           projDir,
		ReviewOfSessionID: task.SessionID,
	})
	require.NoError(t, err)

	// Trying to close before claiming verdict fails with ASSIGNMENT_VERDICT_REQUIRED.
	_, err = svc.Assignments().CloseWithSummary(ctx, []SummaryItem{{SessionID: task.SessionID, Summary: "done"}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "ASSIGNMENT_VERDICT_REQUIRED")

	// Mark verdict ready, claim it, and close cleanly!
	updated, err := svc.Store().GetTask(ctx, task.SessionID)
	require.NoError(t, err)
	updated.VerdictStatus = "ready"
	_, err = svc.Store().UpsertTask(ctx, *updated)
	require.NoError(t, err)

	_, err = svc.Assignments().ClaimVerdict(ctx, task.SessionID)
	require.NoError(t, err)

	closed, err := svc.Assignments().CloseWithSummary(ctx, []SummaryItem{{SessionID: task.SessionID, Summary: "Verified and complete"}})
	require.NoError(t, err)
	require.Len(t, closed, 1)
	require.Equal(t, store.TaskStatusCompleted, closed[0].Status)
}

func TestRoundBudgetAndConcludedWithoutDeliveryGuard(t *testing.T) {
	t.Parallel()

	obs := NewRoundBudgetObserver(false)
	// Free tools do not count toward lookup round budget.
	obs.BeginStep(0)
	require.Empty(t, obs.CheckAndRecord("send_to_user", `{"content":["hi"]}`))
	require.Empty(t, obs.CheckAndRecord("working_state", `{"action":"add","kind":"constraint","text":"x"}`))
	require.Empty(t, obs.SteeringReminder())

	// Lookup calls count once per step; reminder fires at round 3, block fires at round 7 (> 6).
	for step := 1; step <= BotRoundBlockAt; step++ {
		obs.BeginStep(step)
		require.Empty(t, obs.CheckAndRecord("working_state", `{"action":"list"}`))
		if step == BotRoundRemindAt {
			require.NotEmpty(t, obs.SteeringReminder())
			// One-time reminder only.
			require.Empty(t, obs.SteeringReminder())
		}
	}
	obs.BeginStep(BotRoundBlockAt + 1)
	refusal := obs.CheckAndRecord("session_list", `{}`)
	require.NotEmpty(t, refusal)

	// Concluded-without-delivery guard.
	obs.RecordSummaryConcluded(1)
	require.True(t, obs.NeedsDeliveryFollowUp())
	obs.RecordSendToUser(true)
	require.False(t, obs.NeedsDeliveryFollowUp())
	require.True(t, obs.TurnTerminated())
}

func TestStoreQuarantinesCorruptDatabase(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data", "bot.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o700))
	require.NoError(t, os.WriteFile(dbPath, []byte("not a valid sqlite database header"), 0o600))

	st, err := store.Open(ctx, dir)
	require.NoError(t, err)
	defer st.Close()

	// Verify corrupt file was moved aside and fresh store works cleanly.
	entries, err := os.ReadDir(filepath.Dir(dbPath))
	require.NoError(t, err)
	foundCorrupt := false
	for _, e := range entries {
		if strings.Contains(e.Name(), ".corrupt-") {
			foundCorrupt = true
		}
	}
	require.True(t, foundCorrupt, "corrupt db must be quarantined with .corrupt-<ms> suffix")
}
