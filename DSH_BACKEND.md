# DeepSeek Harness backend (`crush-dsh`)

`crush-dsh` is Charm Crush's TUI with a DeepSeek Harness (DSH) runtime behind
it. The interface, chat rendering, tool cards, permission dialog, and question
forms are Crush's; conversations, tools, sandboxing, approvals, questions,
sessions, titles, and model routing all come from a running `dsh web` host.

Nothing is copied from DSH: the binary speaks the same Remote API the Web GUI
uses, so both frontends share sessions. A session started here shows up in the
browser, and vice versa.

```
┌────────────────────────────┐        Remote RPC (/api/<ns>/<method>)
│  crush-dsh (Go, Bubble Tea) │ ─────────────────────────────────────┐
│  Crush TUI + Workspace      │                                      ▼
│  adapter                    │        Remote mux  (/api/remote.mux, WebSocket)
│                            │ ────── session/follow ──────────►  dsh web host
│                            │ ────── $events  (approvals/questions)     │
└────────────────────────────┘                                      │
                                                             sessions, tools,
                                                             sandbox, LLM
```

## Quick start

Grab the launch token from the `dsh web` entry URL
(`http://host:port/?token=...`), then:

```sh
go build -o crush-dsh ./cmd/crush-dsh

./crush-dsh \
  --dsh-url http://chmetal:3080 \
  --dsh-token "$DSH_TOKEN"
```

The same options are accepted by the regular `crush` binary when the backend
is selected explicitly:

```sh
go build -o crush .          # unchanged default binary
./crush --backend dsh --dsh-url ... --dsh-token ...
```

Environment fallbacks:

| Setting | Flag | Environment |
| --- | --- | --- |
| Host root | `--dsh-url` | `DSH_WEB_URL` |
| Launch token | `--dsh-token` | `DSH_WEB_TOKEN` |
| Default backend | `--backend dsh` | `CRUSH_BACKEND=dsh` |
| Model route | `--dsh-provider`, `--dsh-model` | host default from `session/modelCatalog` |

`crush-dsh` sets `CRUSH_BACKEND=dsh` itself, so it always uses the harness.
`crush` keeps the in-process agent unless told otherwise.

## What works

| Area | Status |
| --- | --- |
| Session list, create, rename, resume (`--session`, `--continue`, engine dialog) | Works, including sessions created in the Web GUI |
| User/assistant messages, reasoning blocks | Works |
| Token streaming (`assistant-stream` frames) | Works (text and reasoning deltas, tool-call arguments) |
| Tool calls and results | Works; harness tool names map to Crush renderers (`bash`, `read`, `write`, `edit`, `grep`, `glob`, `todo_write`→`todos`, `ask_user_question`→`question`, `subagent`→`agent`) |
| Permission prompts (`approval/request` waterfall) | Works: Allow / Allow for Session / Deny drive the harness's one-shot or rejected outcome |
| Structured questions (`user-questions/request` waterfall) | Works: harness questions become Crush batch forms, answers go back as `AskUserQuestionAnswer` |
| Cancellation (`esc esc`) | Works: `session/cancel`; the harness settles the attempt |
| Session titles and token usage | Synced from `session/projections` |
| Model picker | Lists harness providers; a selection is pinned onto the next new session with `session/selectModel` |
| Native slash commands (`/compact`, `/plan`, `/goal`, `/permission`, `/feedback`) | Work: the TUI routes any `/line` through `commands/execute`; a line that names no command falls back to an ordinary prompt (skills, `/crush-*`) |
| Skills | The sidebar and skills toggle list the harness session's skills (`skills/list`); opening one shows its SKILL.md |
| MCP panels | Server names and statuses come from `mcpManager/watch`; the restart action maps to `mcpManager/restart` |
| Todos | The harness `todos` projection drives Crush's todo pills |
| Prompt queue | Server-side (harness queues a prompt while a turn runs); the UI shows no queue pill |
| Bang commands (`!cmd`) | Run locally in the workspace directory |
| Attachments | Text attachments become text blocks; images are base64-uploaded into the prompt |

## Known limitations

- **Session deletion** is not exposed by the Web API; the UI reports the
  failure instead of hiding a session that still exists on the host.
- **Forks, terminals, LSP panels** are Crush-side concepts with no harness
  Web API surface; those operations are no-ops. The harness still uses its own
  language servers, tools, MCP servers, and skills for the model.
- **MCP configuration edits** (enable/disable, add/remove, Docker MCP) are
  owned by the DSH profile: configure them with `dsh plugin` or the Web GUI's
  settings. The TUI can list, restart, and authenticate-aware status, and
  refuses configuration writes with an explanatory error.
- **Skills toggles** (disable/enable a skill) have no Web API endpoint; the
  catalog and bodies are read from the harness instead.
- **Crush-native slash commands** (`/sessions`, `/new`, `/models`, `/init`…)
  stay local; shell commands are dispatched at the very top of the TUI input
  handler so harness commands such as `/compact` (typed with a trailing
  space) reach the harness registry.
- **Model selection overrides resumed sessions' stored route** on their next
  prompt: the adapter pins the Crush-configured route for every session the
  first time it runs there.
- **History window**: resume renders the host's follow snapshot (a bounded
  window, at least 50 messages / 2 turns), not the complete transcript.
- **One host connection**: the token exchange creates one API peer; run one
  `crush-dsh` per token (use a fresh token, or restart, for a second client).
- **"Allow for Session" is one-shot on the harness**: the local permission
  service remembers the grant, but harness approvals are always answered as
  `allowed-once`, so the next matching operation asks again.

## Design

| Path | Role |
| --- | --- |
| [`cmd/crush-dsh/main.go`](cmd/crush-dsh/main.go) | Binary entry point; defaults the backend to `dsh` |
| [`internal/dsh/client.go`](internal/dsh/client.go) | Launch-token exchange (`GET /connect`), unary `POST /api/<ns>/<method>` Remote calls, and the multiplexed `/api/remote.mux` WebSocket stream client (`open`/`item`/`error`/`end` frames) |
| [`internal/dsh/events.go`](internal/dsh/events.go) | `$events` subscription: `ready`/`emit`/`waterfall` frames and `$events/result` replies used to answer approvals and questions |
| [`internal/workspace/dsh_workspace.go`](internal/workspace/dsh_workspace.go) | `workspace.Workspace` implementation: sessions, models, permissions, questions, config, and the stubs Crush's panels expect |
| [`internal/workspace/dsh_messages.go`](internal/workspace/dsh_messages.go) | Harness session-event → Crush `message.Message` mapping, live assistant streaming, tool results, terminal `notify.RunComplete` events |

### Why a Workspace adapter

Crush already separates its frontends from the engine with
`internal/workspace.Workspace`: the in-process app and the HTTP client are two
implementations. The DSH adapter is a third one, so the TUI needs no changes at
all. It publishes the same `pubsub.Event[T]` values the app event fan-in would
produce, which is what the Bubble Tea model switches on.

### Wire notes

- Connect: `GET /connect?token=…&interactions=answer` returns a signed API
  cookie (`302`). Every HTTP and WebSocket call then carries that cookie.
- Unary: `POST /api/<namespace>/<method>` with
  `{"type":"client-request","rpcId":…,"method":…,"payload":{"args":{…}}}`.
  The reply is `{"type":"server-response",…,"result":{"ok":…|"error":…}}`.
- Streams: one WebSocket at `/api/remote.mux`; client frames
  `{type:"open",streamId,endpoint,payload}`, host frames
  `{type:"item"|"error"|"end",streamId,…}`.
- Conversation: `session/follow` with `activate:true` and
  `assistantStream:true` yields a `snapshot` window, durable `event`s, and
  cursorless assistant `start`/`chunk`/`end` frames. Durable
  `assistant/message`, `tool/call`, `tool/result`, `turn/*`, `step/*` events
  carry the settled transcript; the live frames carry deltas.
- Interactions: `$events` forwards `approval/request` and
  `user-questions/request` as `waterfall` frames; the client answers with
  `$events/result` (`allowed-once`/`rejected` for approvals, the answer batch
  or `{cancelled:true}` for questions).
- Titles, usage, the todo list, and the model selection live in
  `session/projections`, not in the follow stream; the adapter re-reads them
  after each turn and after each native command.
- Commands: `commands/execute` takes the raw line; it answers `null` for a
  line that is not a known command (syntax or unknown name), which the adapter
  treats as "send as a prompt". `/compact` returns a result with the shadowed
  history count, which is rendered as the command's reply.
- Skills: `skills/list` with the session id; bodies are read from their
  `path` (the catalog carries no body).
- MCP: `mcpManager/watch` is an empty-args stream yielding the whole server
  list on subscription and after each change.

## Testing

Build and drive it against a host:

```sh
go build -o crush-dsh ./cmd/crush-dsh
./crush-dsh --dsh-url http://host:port --dsh-token "$TOKEN"
```

Then ask for a tool-using turn (`Run echo hello with bash and report the
output`), a question turn (`Use ask_user_question to ask me to pick Red or
Blue`), and an outside-workspace command (which surfaces the harness's
escalation approval in Crush's permission dialog).
