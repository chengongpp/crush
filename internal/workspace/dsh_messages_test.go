package workspace

import (
	"context"
	"testing"

	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/session"
	"github.com/stretchr/testify/require"
)

func TestMapFinishReason(t *testing.T) {
	t.Parallel()
	require.Equal(t, message.FinishReasonToolUse, mapFinishReason("tool-calls"))
	require.Equal(t, message.FinishReasonMaxTokens, mapFinishReason("max-tokens"))
	require.Equal(t, message.FinishReasonError, mapFinishReason("error"))
	require.Equal(t, message.FinishReasonCanceled, mapFinishReason("canceled"))
	require.Equal(t, message.FinishReasonEndTurn, mapFinishReason("stop"))
	require.Equal(t, message.FinishReasonEndTurn, mapFinishReason(""))
}

func TestPartsFromContent(t *testing.T) {
	t.Parallel()
	parts := partsFromContent([]dshContentBlock{
		{Type: "reasoning", Text: "thinking"},
		{Type: "text", Text: "answer"},
		{Type: "tool-call", ID: "call-1", Name: "bash", Arguments: `{"command":"ls"}`},
	}, message.FinishReasonToolUse, 100, 100000)

	require.Len(t, parts, 4)
	require.Equal(t, message.ReasoningContent{Thinking: "thinking"}, parts[0])
	require.Equal(t, message.TextContent{Text: "answer"}, parts[1])
	tc, ok := parts[2].(message.ToolCall)
	require.True(t, ok)
	require.Equal(t, "call-1", tc.ID)
	require.True(t, tc.Finished)
	require.Equal(t, int64(100000), tc.StartedAtMs)
	require.Equal(t, message.Finish{Reason: message.FinishReasonToolUse, Time: 100}, parts[3])
}

func TestApplyAssistantMessageAndToolResult(t *testing.T) {
	t.Parallel()
	w := &DSHWorkspace{
		ctx:           context.Background(),
		provider:      "deepseek-official",
		model:         "deepseek-flash",
		messageBroker: pubsub.NewBroker[message.Message](),
		sessionBroker: pubsub.NewBroker[session.Session](),
	}
	st := &dshSessionState{
		sess:      session.Session{ID: "session-1"},
		msgIdx:    make(map[string]int),
		toolIdx:   make(map[string]int),
		liveTools: make(map[string]int),
		loadedCh:  make(chan struct{}),
	}

	assistant := dshEvent{Type: "assistant/message", Time: 1000, Data: []byte(`{
		"turn": 1, "step": 1,
		"message": {"id": "msg-a", "role": "assistant", "source": {"kind": "model", "provider": "deepseek-official", "model": "deepseek-flash"},
			"content": [{"type": "text", "text": "running"}, {"type": "tool-call", "id": "call-1", "name": "bash", "arguments": "{\"command\":\"ls\"}"}]},
		"stream": [{"type": "chunk", "chunk": {"type": "finish", "reason": {"kind": "tool-calls"}}}]
	}`)}
	w.applyEventLocked(st, assistant, true)
	require.Len(t, st.messages, 1)
	require.Equal(t, message.Assistant, st.messages[0].Role)
	require.Equal(t, "running", st.messages[0].Content().Text)
	require.Equal(t, message.FinishReasonToolUse, st.messages[0].FinishReason())
	require.Len(t, st.messages[0].ToolCalls(), 1)
	require.Equal(t, 0, st.toolIdx["call-1"])

	result := dshEvent{Type: "tool/result", Time: 2000, Data: []byte(`{
		"message": {"id": "msg-t", "role": "tool", "toolCallId": "call-1", "isError": false,
			"content": [{"type": "text", "text": "file-a\nfile-b"}]}
	}`)}
	w.applyEventLocked(st, result, true)
	require.Len(t, st.messages, 2)
	require.Equal(t, message.Tool, st.messages[1].Role)
	tr := st.messages[1].ToolResults()
	require.Len(t, tr, 1)
	require.Equal(t, "call-1", tr[0].ToolCallID)
	require.Equal(t, "file-a\nfile-b", tr[0].Content)
	require.True(t, st.messages[0].ToolCalls()[0].Finished)
}

func TestApplyUserMessageSkipsInjectedContext(t *testing.T) {
	t.Parallel()
	w := &DSHWorkspace{ctx: context.Background(), messageBroker: pubsub.NewBroker[message.Message](), sessionBroker: pubsub.NewBroker[session.Session]()}
	st := &dshSessionState{sess: session.Session{ID: "session-1"}, msgIdx: make(map[string]int), toolIdx: make(map[string]int)}

	injected := dshEvent{Type: "user/message", Time: 1000, Data: []byte(`{
		"message": {"id": "msg-sys", "role": "user", "source": {"kind": "runtime"},
			"content": [{"type": "text", "text": "<system-reminder>hidden</system-reminder>"}]}
	}`)}
	w.applyEventLocked(st, injected, true)
	require.Empty(t, st.messages)

	real := dshEvent{Type: "user/message", Time: 2000, Data: []byte(`{
		"message": {"id": "msg-u", "role": "user", "source": {"kind": "user"},
			"content": [{"type": "text", "text": "hello"}]}
	}`)}
	w.applyEventLocked(st, real, true)
	require.Len(t, st.messages, 1)
	require.Equal(t, message.User, st.messages[0].Role)
	require.Equal(t, "hello", st.messages[0].Content().Text)
}
