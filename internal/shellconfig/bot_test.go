package shellconfig

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBotBuiltin(t *testing.T) {
	t.Parallel()

	data := loadScript(t, `
bot enabled true
bot home-dir /tmp/my-bot
bot memory true
bot helper-agents false
bot verdict-gate true
bot review-checks false
bot max-tasks 12
`)

	botSec, ok := data["bot"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, true, botSec["enabled"])
	require.Equal(t, "/tmp/my-bot", botSec["home_dir"])
	require.Equal(t, true, botSec["memory_enabled"])
	require.Equal(t, false, botSec["helper_agents"])
	require.Equal(t, true, botSec["verdict_gate"])
	require.Equal(t, false, botSec["review_checks"])
	require.Equal(t, float64(12), botSec["max_active_assignments"])
}
