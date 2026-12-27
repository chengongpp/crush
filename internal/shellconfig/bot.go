package shellconfig

import (
	"context"
	"fmt"
	"io"
	"strconv"
)

// handleBot implements the `bot` builtin in crushrc.
//
// Usage:
//
//	bot enabled true
//	bot home-dir ~/.local/share/crush/bot
//	bot memory true
//	bot helper-agents true
//	bot verdict-gate false
//	bot review-checks true
//	bot max-tasks 20
func handleBot(ctx context.Context, args []string, _ io.Reader, _, stderr io.Writer) error {
	b := configBuilderFromCtx(ctx)
	if b == nil {
		return nil
	}
	if len(args) < 2 {
		return usage(stderr, "usage: bot <key> [value]")
	}
	key := args[1]
	val := ""
	if len(args) >= 3 {
		val = args[2]
	}
	sec := b.section("bot")
	switch key {
	case "enabled":
		v, err := parseBotBool(val, true)
		if err != nil {
			return usage(stderr, fmt.Sprintf("bot: invalid bool for enabled: %q", val))
		}
		sec["enabled"] = v
	case "home-dir":
		if val == "" {
			return usage(stderr, "bot: home-dir requires a path")
		}
		sec["home_dir"] = val
	case "memory":
		v, err := parseBotBool(val, true)
		if err != nil {
			return usage(stderr, fmt.Sprintf("bot: invalid bool for memory: %q", val))
		}
		sec["memory_enabled"] = v
	case "helper-agents":
		v, err := parseBotBool(val, true)
		if err != nil {
			return usage(stderr, fmt.Sprintf("bot: invalid bool for helper-agents: %q", val))
		}
		sec["helper_agents"] = v
	case "verdict-gate":
		v, err := parseBotBool(val, true)
		if err != nil {
			return usage(stderr, fmt.Sprintf("bot: invalid bool for verdict-gate: %q", val))
		}
		sec["verdict_gate"] = v
	case "review-checks":
		v, err := parseBotBool(val, true)
		if err != nil {
			return usage(stderr, fmt.Sprintf("bot: invalid bool for review-checks: %q", val))
		}
		sec["review_checks"] = v
	case "max-tasks":
		n, err := strconv.Atoi(val)
		if err != nil || n <= 0 {
			return usage(stderr, fmt.Sprintf("bot: max-tasks must be a positive integer, got %q", val))
		}
		sec["max_active_assignments"] = n
	default:
		return usage(stderr, fmt.Sprintf("bot: unknown key %q", key))
	}
	return nil
}

func parseBotBool(val string, defaultVal bool) (bool, error) {
	if val == "" {
		return defaultVal, nil
	}
	return strconv.ParseBool(val)
}
