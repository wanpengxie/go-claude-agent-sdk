# PTY Backend

A second backend that drives the **interactive `claude` TUI** inside a PTY, providing a `claude --output-format stream-json` compatible message stream without depending on the `-p` flag. Enable per call via `claude.WithPTYBackend()`.

## Scope

**Single-shot, one-prompt-one-result.** No multi-turn `Client.Send`. No bracketed-paste input. No tool-permission callbacks. No in-process MCP tool callbacks (those stay on the existing `subprocessTransport`).

**Resuming works, though.** Even without an interactive multi-turn session, you can stitch single shots into a conversation:

- `WithResume(sessionID)` — continue a specific prior session. The backend does not pass `--session-id` in this mode (claude rejects it alongside `--resume`), follows the existing `<id>.jsonl`, and starts the tail at its current end so only the new turn is emitted.
- `WithResume(id)` + `WithForkSession()` — fork the history into a fresh session id the backend owns.
- `WithContinueConversation()` — resume the most-recently-modified session in the cwd; the backend discovers its id from the newest transcript in the project dir.

The `ResultMessage.SessionID` from one call feeds straight into `WithResume` on the next.

## Public API surface (additive)

```go
// Option that flips Query() to the PTY backend.
claude.WithPTYBackend()
```

When set, `Query(ctx, prompt, opts...)` does NOT spawn `claude --output-format stream-json` over stdin/stdout. Instead it:

1. Generates a UUID session id.
2. Builds settings JSON merging user `WithSettings`/`WithDisallowedTools` plus a forced deny list (`AskUserQuestion` is the canonical example).
3. Spawns `claude --session-id <uuid> --dangerously-skip-permissions --settings '<json>' <prompt>` in a PTY via `creack/pty`.
4. Runs a PTY reader goroutine that handles DEC/XTerm probes (DA1/DA2/XTVERSION/DSR/18t).
5. Tails `~/.claude/projects/<cwd-slug>/<uuid>.jsonl` and emits one `Message` per JSONL line to the existing `<-chan Message`.
6. Terminates and closes the channel when transcript has a non-`tool_use`/non-`pause_turn` assistant `stop_reason`.

All existing `Message` / `ContentBlock` types are reused — the PTY backend produces the same shapes the existing parser already returns.

## Files to add (all `package claude` per CLAUDE.md)

| File | Owner agent | Status |
|------|-------------|--------|
| `pty_terminal.go` + `pty_terminal_test.go` | Agent B | new |
| `pty_transcript.go` + `pty_transcript_test.go` | Agent A | new |
| `pty_settings.go` + `pty_settings_test.go` | Agent C | new |
| `pty_transport.go` + `pty_transport_test.go` | Agent D | new |
| `pty_backend_test.go` (e2e, gated `CLAUDE_PTY_E2E=1`) | Agent D | new |
| `examples/pty_query/main.go` | Agent D | new |

Edits:
- `claude.go`: branch in `runQuery` on `options.PTYBackend`.
- `options.go`: add `PTYBackend bool`, `WithPTYBackend()`.
- `go.mod`: add `github.com/creack/pty`.

Do **not** modify existing transport.go / query_handler.go / parser.go / message.go behavior.

## Contracts

### `pty_transcript.go`

```go
// transcriptTailer tails a Claude Code session JSONL file and emits parsed
// Messages on Out until a terminal assistant stop_reason is observed or
// ctx is cancelled.
type transcriptTailer struct {
    Path string         // absolute path to session JSONL
    Out  chan<- Message // send-only; tailer does NOT close it (caller owns)
}

// Run blocks until terminal stop, ctx cancellation, or fatal IO error.
// Returns nil on terminal stop, ctx.Err() on cancel, error on IO.
func (t *transcriptTailer) Run(ctx context.Context) error
```

Behavior:
- Poll-based, no fsnotify. Initial poll interval `1 * time.Second`; after first new line read, switch to `10 * time.Second`.
- File-not-found is non-fatal; keep polling until it appears (or ctx done).
- Read appended bytes since last offset (track byte offset, NOT line count). Half-written trailing line stays for next poll.
- Each complete line: parse as JSON → if `type` is one of `user`/`assistant`/`system`/`result`/`stream_event`/`rate_limit_event`, call existing `parseMessage` and forward. Other types (`queue-operation`, `attachment`, `ai-title`, `last-prompt`, `summary`, etc.) are silently skipped — they're Claude Code internal bookkeeping, not protocol events.
- `isTerminal(msg)`: returns true iff `msg` is `*AssistantMessage` AND the raw JSON's `message.stop_reason` is set and not in `{"tool_use","pause_turn"}`. Need to preserve `stop_reason` somewhere — easiest is to look at the raw map in the tailer before calling parseMessage and decide there.
- On terminal, send the AssistantMessage, then return nil. Caller will close channel.

Fixture data: `testdata/transcript/sample_head.jsonl` and `sample_tail.jsonl` (already committed). Last line of `sample_tail.jsonl` is an `end_turn`-terminal assistant message.

### `pty_terminal.go`

```go
// decResponder is a stateless scanner that reads PTY output bytes and returns
// reply bytes to write back to the PTY master. Must handle:
//
//   CSI c        (DA1)       → reply ESC [ ? 6 5 ; 1 ; 9 c
//   CSI > c      (DA2)       → reply ESC [ > 0 ; 276 ; 0 c
//   CSI 6 n      (DSR cursor)→ reply ESC [ 1 ; 1 R
//   CSI 1 8 t    (winsize)   → reply ESC [ 8 ; rows ; cols t
//   ESC [ > q    (XTVERSION) → reply ESC P > | claude-p ESC \
//
// Bytes that don't match are ignored. Partial sequences at the end of the
// input must be buffered for the next call.
type decResponder struct {
    Rows, Cols uint16
    buf []byte
}

func (r *decResponder) Feed(chunk []byte) (reply []byte)
```

Reference: `cp/src/terminal.zig` (113 lines) has the exact reply byte sequences. Translate to Go. Table-driven test for each query.

### `pty_settings.go`

```go
// buildPTYSettings produces the JSON string for claude's --settings flag.
// Merges:
//   - user-supplied opts.Settings (may be a path OR raw JSON; if it's a path
//     ending in .json that exists, load it; else treat as JSON literal)
//   - opts.DisallowedTools  -> permissions.deny[]
//   - forced built-in deny list: AskUserQuestion, ExitPlanMode
//   - explicit hooks/permissions in user Settings WIN over forced (only the
//     forced deny names are unioned)
func buildPTYSettings(opts *AgentOptions) (string, error)
```

No hooks injected here — we don't use Stop/SessionStart hooks (termination is decided by reading transcript).

### `pty_transport.go`

```go
type ptyTransport struct {
    options *AgentOptions
    cliPath string

    sessionID    string
    transcript   string  // resolved path
    cmd          *exec.Cmd
    pty          *os.File
    cancelReader context.CancelFunc

    msgChan chan Message
    errChan chan error
}

func newPTYTransport(opts *AgentOptions) *ptyTransport
func (t *ptyTransport) Run(ctx context.Context, prompt string) (<-chan Message, <-chan error)
func (t *ptyTransport) Close() error
```

`Run` flow:
1. Resolve cliPath (reuse `findCLI()` from transport.go).
2. Generate UUID session id. Resolve `transcriptPath` from cwd:
   - cwd-slug = `strings.ReplaceAll(absCwd, "/", "-")` (Claude Code's convention; absCwd starts with `/` so slug starts with `-`).
   - path = `~/.claude/projects/<slug>/<uuid>.jsonl`
3. Build settings JSON via `buildPTYSettings`.
4. Assemble argv: `[claudeCLI, --session-id, uuid, --dangerously-skip-permissions, --settings, <json>]` + selected pass-through flags (`--model`, `--cwd`, `--system-prompt` / `--append-system-prompt`, `--add-dir`, `--mcp-config`, `--allowedTools`, `--disallowedTools`, `--resume`, `--continue`) + `prompt` as last positional arg.
5. `pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})` with the env from options (merge with os.Environ + `CLAUDE_CODE_ENTRYPOINT=sdk-go-pty`).
6. Spawn reader goroutine: reads from pty file, feeds `decResponder`, writes replies back to pty. Discards regular output. Logs to `opts.Stderr` if set & debug.
7. Spawn `transcriptTailer.Run(ctx)`. On its Out channel relay to msgChan; on terminal stop_reason it returns, transport closes msgChan and sends nil on errChan.
8. On ctx cancel / Run return: send SIGTERM, wait 2s, SIGKILL. Close pty. Reader goroutine exits.

Returns the channels; caller drains.

Forwarded options from `AgentOptions`:
- `Model` → `--model`
- `Cwd` → process cwd + `--cwd`
- `SystemPrompt` (pointer) → `--system-prompt`
- `SystemPromptPreset.Append` → `--append-system-prompt`
- `AddDirs` → repeated `--add-dir`
- `McpServers` (path form via tmp JSON file) / `McpServersPath` → `--mcp-config`
- `AllowedTools` → repeated `--allowedTools`
- `DisallowedTools` → repeated `--disallowedTools` (also folded into settings deny list)
- `Resume` → `--resume <id>`
- `ContinueConversation` → `--continue`
- `ExtraArgs` → each pair appended

Options that are silently ignored in PTY backend (document in code comments):
- `CanUseTool` (no host callback path)
- `Hooks` (we don't pipe these through; user hooks could be merged into settings json but defer that)
- `IncludePartialMessages`, `Betas`, `Thinking`, `Effort`, `MaxBudgetUSD`, `MaxTurns`, `PermissionMode` (we always run dangerously-skip), `Plugins`, `Sandbox`, `OutputFormat`, `EnableFileCheckpointing`, `MaxThinkingTokens`, `ToolsPreset`, `SystemPromptPreset.Type` (only Append is used)

Each ignored option, if non-zero, should emit a `Stderr` warning if `Stderr` callback is set.

### `claude.go` patch (Agent D, last step)

In `runQuery`, after `applyOptions`:

```go
if options.PTYBackend {
    if input != nil {
        errChan <- &SDKError{Message: "PTY backend does not support streaming input"}
        return
    }
    if prompt == nil {
        errChan <- &SDKError{Message: "PTY backend requires a prompt"}
        return
    }
    pt := newPTYTransport(options)
    msgs, errs := pt.Run(ctx, *prompt)
    for m := range msgs {
        select {
        case msgChan <- m:
        case <-ctx.Done():
            pt.Close()
            errChan <- ctx.Err()
            return
        }
    }
    if e := <-errs; e != nil {
        errChan <- e
    }
    return
}
```

## Concurrency

- One `transcriptTailer.Run` goroutine.
- One PTY reader goroutine (DEC responder).
- Caller's `runQuery` goroutine forwards from tailer Out → msgChan.

No shared mutable state between them other than the channels. `ptyTransport.Close()` cancels the reader ctx and SIGTERMs the child; the tailer exits via ctx propagation.

## Testing

Per module:

- **`pty_transcript_test.go`** — use the fixtures, exercise: file-not-found wait, partial last line, terminal detection, ctx cancel.
- **`pty_terminal_test.go`** — table-driven: feed exact byte sequences, expect exact reply bytes. Cover all 5 query types + a "no-op chunk" + a "partial CSI split across two Feed calls".
- **`pty_settings_test.go`** — golden JSON comparisons; user JSON merge; user path (read from disk fixture); forced deny union.
- **`pty_transport_test.go`** — argv assembly (without spawning), cwd-slug resolution, transcript path computation.
- **`pty_backend_test.go`** — gated `CLAUDE_PTY_E2E=1`; runs a real claude in a temp dir with a deterministic prompt, asserts message channel produces at least one `*AssistantMessage` and terminates cleanly.

All tests pass `go test ./...`. E2E only runs when `CLAUDE_PTY_E2E=1`.

## Out of scope (will be a v2)

- Multi-turn `ClaudeClient` PTY backend (would need bracketed-paste input layer; SDK already has Client for the existing transport).
- Per-token streaming.
- Translating user-defined hooks into Claude Code settings hook entries.
