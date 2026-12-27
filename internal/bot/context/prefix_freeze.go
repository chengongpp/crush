package botctx

import (
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/charmbracelet/crush/internal/bot/store"
)

// Prompt cache TTL constants matching Bunny's prefix-freeze.ts.
const (
	MessagesProtocolPromptCacheTTL = 5 * time.Minute
	LongPromptCacheTTL             = 60 * time.Minute
)

// PrefixRefreshReason explains why a frozen system prompt or tool set was refreshed.
type PrefixRefreshReason string

const (
	RefreshNone                PrefixRefreshReason = ""
	RefreshFirstTurn           PrefixRefreshReason = "first-turn"
	RefreshSegmentRebuild      PrefixRefreshReason = "segment-rebuild"
	RefreshCacheExpired        PrefixRefreshReason = "cache-expired"
	RefreshModelChanged        PrefixRefreshReason = "model-changed"
	RefreshMemoryEdited        PrefixRefreshReason = "memory-edited"
	RefreshMemoryReadable      PrefixRefreshReason = "memory-readable"
	RefreshToolSettingsChanged PrefixRefreshReason = "tool-settings-changed"
)

// ResolvePromptCacheTTL returns the prompt-cache lifetime for a provider route.
// Zero means the lifetime is unknown and never refreshes on time alone.
func ResolvePromptCacheTTL(apiType string, managedProvider bool, cacheRetention string) time.Duration {
	if managedProvider {
		return 0
	}
	if cacheRetention == "long" {
		return LongPromptCacheTTL
	}
	if apiType == "anthropic" || apiType == "messages" {
		return MessagesProtocolPromptCacheTTL
	}
	return 0
}

// FrozenPrefixInput describes the live turn parameters passed to FrozenTurnPrefixes.Apply.
type FrozenPrefixInput struct {
	SessionID          string
	Now                time.Time
	CacheTTL           time.Duration
	LastModelRequestAt time.Time
	ModelKey           string
	SystemPrompt       string
	Tools              []fantasy.AgentTool
	MemoryUnreadable   bool
}

// FrozenPrefixResult holds the stabilized system prompt and tools for this turn.
type FrozenPrefixResult struct {
	SystemPrompt       string
	Tools              []fantasy.AgentTool
	SystemPromptReason PrefixRefreshReason
	ToolsReason        PrefixRefreshReason
	MemoryLeftOut      bool
}

type frozenPrompt struct {
	systemPrompt  string
	memoryEpoch   int64
	memoryMissing bool
}

type frozenTools struct {
	toolOrder         []string
	frozenDefs        map[string]fantasy.ToolInfo
	toolSettingsEpoch int64
}

type frozenPrefix struct {
	modelKey string
	prompt   frozenPrompt
	tools    frozenTools
}

// FrozenTurnPrefixes keeps the system prompt (including <bot-memory>) and tool
// definitions byte-identical across turns within a segment so LLM prompt caches
// stay warm. Faithfully implements Bunny's FrozenTurnPrefixes refresh rules:
//
//   - Shared (prompt + tools): first-turn, segment-rebuild, model-changed, cache-expired
//   - Prompt-only: memory-edited (user edit in Settings; bot's own `remember` does NOT bust!),
//     memory-readable (memory recovered after being unreadable)
//   - Tools-only: tool-settings-changed (MCP/plugin settings changed)
type FrozenTurnPrefixes struct {
	mu                sync.Mutex
	frozen            map[string]*frozenPrefix
	rebuilt           map[string]bool
	memoryEpoch       int64
	toolSettingsEpoch int64
}

// NewFrozenTurnPrefixes creates an empty process-local FrozenTurnPrefixes registry.
func NewFrozenTurnPrefixes() *FrozenTurnPrefixes {
	return &FrozenTurnPrefixes{
		frozen:  make(map[string]*frozenPrefix),
		rebuilt: make(map[string]bool),
	}
}

// MemoryEdited marks that the user externally edited or deleted memory in settings,
// forcing a prompt-only refresh on the next turn.
func (f *FrozenTurnPrefixes) MemoryEdited() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.memoryEpoch++
}

// ToolSettingsChanged marks that MCP servers or plugins changed in settings,
// forcing a tools-only refresh on the next turn.
func (f *FrozenTurnPrefixes) ToolSettingsChanged() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.toolSettingsEpoch++
}

// SegmentRebuilt records that a segment rebuild committed for sessionID so the
// next turn refreshes both system prompt and tool definitions.
func (f *FrozenTurnPrefixes) SegmentRebuilt(sessionID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.frozen[sessionID]; ok {
		f.rebuilt[sessionID] = true
	}
}

// Forget removes all frozen prefix state for sessionID.
func (f *FrozenTurnPrefixes) Forget(sessionID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.frozen, sessionID)
	delete(f.rebuilt, sessionID)
}

// Apply returns the frozen or freshly-rendered system prompt and tools for this turn.
func (f *FrozenTurnPrefixes) Apply(in FrozenPrefixInput) FrozenPrefixResult {
	f.mu.Lock()
	defer f.mu.Unlock()

	prev := f.frozen[in.SessionID]
	rebuilt := f.rebuilt[in.SessionID]
	delete(f.rebuilt, in.SessionID)

	shared := sharedRefreshReason(prev, in, rebuilt)

	// Resolve prompt layer.
	promptReason := shared
	if promptReason == RefreshNone && prev != nil {
		if prev.prompt.memoryEpoch != f.memoryEpoch {
			promptReason = RefreshMemoryEdited
		} else if prev.prompt.memoryMissing && !in.MemoryUnreadable {
			promptReason = RefreshMemoryReadable
		}
	}
	var nextPrompt frozenPrompt
	if prev != nil && promptReason == RefreshNone {
		nextPrompt = prev.prompt
	} else {
		nextPrompt = frozenPrompt{
			systemPrompt:  in.SystemPrompt,
			memoryEpoch:   f.memoryEpoch,
			memoryMissing: in.MemoryUnreadable,
		}
	}

	// Resolve tools layer.
	toolsReason := shared
	if toolsReason == RefreshNone && prev != nil && prev.tools.toolSettingsEpoch != f.toolSettingsEpoch {
		toolsReason = RefreshToolSettingsChanged
	}
	var nextTools frozenTools
	var activeTools []fantasy.AgentTool
	if prev != nil && toolsReason == RefreshNone {
		nextTools = prev.tools
		activeTools = freezeLiveTools(in.Tools, prev.tools)
	} else {
		order := make([]string, 0, len(in.Tools))
		defs := make(map[string]fantasy.ToolInfo, len(in.Tools))
		for _, t := range in.Tools {
			info := t.Info()
			order = append(order, info.Name)
			defs[info.Name] = info
		}
		nextTools = frozenTools{
			toolOrder:         order,
			frozenDefs:        defs,
			toolSettingsEpoch: f.toolSettingsEpoch,
		}
		activeTools = in.Tools
	}

	f.frozen[in.SessionID] = &frozenPrefix{
		modelKey: in.ModelKey,
		prompt:   nextPrompt,
		tools:    nextTools,
	}

	return FrozenPrefixResult{
		SystemPrompt:       nextPrompt.systemPrompt,
		Tools:              activeTools,
		SystemPromptReason: promptReason,
		ToolsReason:        toolsReason,
		MemoryLeftOut:      nextPrompt.memoryMissing,
	}
}

func sharedRefreshReason(prev *frozenPrefix, in FrozenPrefixInput, rebuilt bool) PrefixRefreshReason {
	if prev == nil {
		return RefreshFirstTurn
	}
	if rebuilt {
		return RefreshSegmentRebuild
	}
	if prev.modelKey != in.ModelKey {
		return RefreshModelChanged
	}
	if in.CacheTTL > 0 && !in.LastModelRequestAt.IsZero() && in.Now.Sub(in.LastModelRequestAt) > in.CacheTTL {
		return RefreshCacheExpired
	}
	return RefreshNone
}

// frozenAgentTool wraps a live executable tool while returning its frozen
// ToolInfo schema so cache prefixes never shift mid-segment.
type frozenAgentTool struct {
	fantasy.AgentTool
	frozenInfo fantasy.ToolInfo
}

func (f *frozenAgentTool) Info() fantasy.ToolInfo {
	return f.frozenInfo
}

// freezeLiveTools maps frozen names/order/definitions onto the current turn's
// live executable tools: tools removed since freezing are dropped; tools added
// since freezing wait for the next refresh.
func freezeLiveTools(live []fantasy.AgentTool, ft frozenTools) []fantasy.AgentTool {
	byName := make(map[string]fantasy.AgentTool, len(live))
	for _, t := range live {
		byName[t.Info().Name] = t
	}
	out := make([]fantasy.AgentTool, 0, len(ft.toolOrder))
	for _, name := range ft.toolOrder {
		t, ok := byName[name]
		if !ok {
			continue
		}
		out = append(out, &frozenAgentTool{
			AgentTool:  t,
			frozenInfo: ft.frozenDefs[name],
		})
	}
	return out
}

// TurnStateLayers breaks down the 5 prompt layers of a Bunny turn for telemetry
// and cache-boundary inspection (matching Bunny's splitTurnStateLayers).
type TurnStateLayers struct {
	SystemPromptTokens   int `json:"system_prompt_tokens"`
	MemoryBlockTokens    int `json:"memory_block_tokens"`
	HandoffHeaderTokens  int `json:"handoff_header_tokens"`
	RetainedPrefixTokens int `json:"retained_prefix_tokens"`
	ActiveSegmentTokens  int `json:"active_segment_tokens"`
}

// SplitTurnStateLayers computes token sizes for each of the five Bunny context layers.
func SplitTurnStateLayers(systemPromptWithoutMemory, memoryBlock string, activeMsgs []store.Message, segmentPrefixLen int) TurnStateLayers {
	layers := TurnStateLayers{
		SystemPromptTokens: EstimateTokens(systemPromptWithoutMemory),
		MemoryBlockTokens:  EstimateTokens(memoryBlock),
	}
	bodyStart := 0
	if len(activeMsgs) > 0 && activeMsgs[0].Role == store.RoleCompactionSummary {
		layers.HandoffHeaderTokens = EstimateMessageTokens(activeMsgs[0])
		bodyStart = 1
	}
	if segmentPrefixLen < bodyStart {
		segmentPrefixLen = bodyStart
	}
	if segmentPrefixLen > len(activeMsgs) {
		segmentPrefixLen = len(activeMsgs)
	}
	layers.RetainedPrefixTokens = EstimateMessagesTokens(activeMsgs[bodyStart:segmentPrefixLen])
	layers.ActiveSegmentTokens = EstimateMessagesTokens(activeMsgs[segmentPrefixLen:])
	return layers
}
