package bot

import (
	"context"
	"encoding/json"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

func TestBotToolSchemas_NoAccidentalByteSliceSchemas(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	svc, err := NewService(ctx, nil, Options{
		HomeDir:       t.TempDir(),
		MemoryEnabled: true,
		HelperAgents:  true,
		VerdictGate:   true,
	})
	require.NoError(t, err)
	defer svc.Close()

	ts := &turnToolState{sessionID: "sess-1", turnID: "turn-1"}
	tools := svc.buildCoordinatorTools(ts)

	var sendTool fantasy.AgentTool
	for _, tool := range tools {
		info := tool.Info()
		if info.Name == "send_to_user" {
			sendTool = tool
		}
		raw, err := json.Marshal(info.Parameters)
		require.NoError(t, err)
		// Guard against json.RawMessage ([]uint8) reflecting as array of integers.
		require.NotContains(t, string(raw), `"items":{"type":"integer"}`,
			"tool %q generated an integer-array schema (likely from json.RawMessage): %s", info.Name, string(raw))
	}

	// Verify send_to_user schema explicitly declares content as array of strings.
	require.NotNil(t, sendTool)
	contentProp, ok := sendTool.Info().Parameters["content"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "array", contentProp["type"])
	items, ok := contentProp["items"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "string", items["type"])

	// Verify send_to_user accepts BOTH array of strings AND a single string at runtime.
	r1, err := sendTool.Run(ctx, fantasy.ToolCall{
		ID:    "tc1",
		Name:  "send_to_user",
		Input: `{"content":["Hello","World"],"end_turn":true}`,
	})
	require.NoError(t, err)
	require.False(t, r1.IsError, r1.Content)
	require.Equal(t, []string{"Hello", "World"}, ts.deliveredBubbles)

	r2, err := sendTool.Run(ctx, fantasy.ToolCall{
		ID:    "tc2",
		Name:  "send_to_user",
		Input: `{"content":"Single string reply"}`,
	})
	require.NoError(t, err)
	require.False(t, r2.IsError, r2.Content)
	require.Equal(t, []string{"Hello", "World", "Single string reply"}, ts.deliveredBubbles)

	// Verify doneWhenArg accepts both string and structured object forms.
	var criteria []doneWhenArg
	require.NoError(t, json.Unmarshal([]byte(`["tests pass",{"kind":"file_exists","file":"README.md"}]`), &criteria))
	parsed := parseDoneWhenArgs(criteria)
	require.Len(t, parsed, 2)
	require.Equal(t, "tests pass", parsed[0].Text)
	require.Equal(t, "file_exists", parsed[1].Kind)
	require.Equal(t, "README.md", parsed[1].File)
}
