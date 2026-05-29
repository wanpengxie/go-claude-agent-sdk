package claude

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// ptyTransport is the alternate transport that drives the interactive
// `claude` TUI inside a pseudo-terminal and tails the resulting session
// JSONL transcript instead of using `--output-format stream-json`.
//
// It is intentionally single-shot: one prompt in, one stream of messages
// out, terminated when the transcript records a terminal assistant
// stop_reason (anything other than "tool_use" / "pause_turn").
//
// This transport does NOT support streaming input, tool-permission
// callbacks, hooks, or any of the other interactive features that depend
// on the bidirectional control protocol over stdin. Options in those
// categories are warn-and-ignored (see warnIgnoredOptions below).
type ptyTransport struct {
	options *AgentOptions
	cliPath string

	sessionID  string
	transcript string
	cmd        *exec.Cmd
	ptyFile    *os.File

	closed bool
}

// newPTYTransport constructs a transport. Spawning is deferred to Run so
// that resolution failures surface on the err channel rather than panicking
// in a constructor.
func newPTYTransport(opts *AgentOptions) *ptyTransport {
	return &ptyTransport{options: opts}
}

// Run launches the claude CLI in a PTY, starts the transcript tailer, and
// returns buffered channels for messages and the terminal error. The
// message channel is closed when the session ends; the error channel
// receives at most one value and is then closed.
//
// On any setup failure (cliPath resolution, settings build, transcript
// path resolution, PTY spawn) the error is sent on errChan and both
// channels are closed.
func (t *ptyTransport) Run(ctx context.Context, prompt string) (<-chan Message, <-chan error) {
	msgChan := make(chan Message, 100)
	errChan := make(chan error, 1)

	go t.run(ctx, prompt, msgChan, errChan)

	return msgChan, errChan
}

func (t *ptyTransport) run(ctx context.Context, prompt string, msgChan chan Message, errChan chan error) {
	// failEarly sends err on errChan (best-effort) and closes both channels.
	failEarly := func(err error) {
		select {
		case errChan <- err:
		default:
		}
		close(msgChan)
		close(errChan)
	}

	// 1. Resolve CLI path.
	cliPath := t.options.CLIPath
	if cliPath == "" {
		cliPath = findCLI()
	}
	t.cliPath = cliPath

	// 2. Resolve cwd → absolute (needed for transcript path resolution).
	cwd := t.options.Cwd
	if cwd == "" {
		c, err := os.Getwd()
		if err != nil {
			failEarly(fmt.Errorf("pty: getwd: %w", err))
			return
		}
		cwd = c
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		failEarly(fmt.Errorf("pty: abs cwd: %w", err))
		return
	}

	home, err := os.UserHomeDir()
	if err != nil {
		failEarly(fmt.Errorf("pty: home dir: %w", err))
		return
	}

	// 2a. Determine the session id, whether we pass --session-id, and which
	// transcript file to tail. Four cases:
	//
	//   - resume without fork: follow the existing session id; claude
	//     appends to <resume-id>.jsonl and rejects an explicit --session-id.
	//   - resume with fork: claude forks history into a fresh session id we
	//     own and pass via --session-id; tail the new file.
	//   - continue: claude resumes the most recent session in this cwd; we
	//     discover its id from the newest transcript in the slug dir.
	//   - fresh: generate a new id and own it.
	//
	// startOffset makes a resumed/continued tail begin at the existing
	// transcript's current end, so only the new turn's lines are emitted
	// rather than replaying the whole history.
	var (
		sid          string
		passSID      string // value passed to --session-id ("" = omit)
		followingOld bool   // resume/continue into an existing transcript
	)
	switch {
	case t.options.Resume != "" && !t.options.ForkSession:
		sid = t.options.Resume
		passSID = ""
		followingOld = true
	case t.options.Resume != "" && t.options.ForkSession:
		s, err := newSessionUUID()
		if err != nil {
			failEarly(fmt.Errorf("pty: generate session id: %w", err))
			return
		}
		sid = s
		passSID = s
	case t.options.ContinueConversation:
		id, err := newestSessionID(home, absCwd)
		if err != nil {
			failEarly(fmt.Errorf("pty: --continue: %w", err))
			return
		}
		sid = id
		passSID = ""
		followingOld = true
	default:
		s, err := newSessionUUID()
		if err != nil {
			failEarly(fmt.Errorf("pty: generate session id: %w", err))
			return
		}
		sid = s
		passSID = s
	}
	t.sessionID = sid

	transcriptPath := resolveTranscriptPath(home, absCwd, sid)
	t.transcript = transcriptPath

	// When following an existing transcript, start the tail at its current
	// end so we don't replay history.
	var startOffset int64
	if followingOld {
		if fi, err := os.Stat(transcriptPath); err == nil {
			startOffset = fi.Size()
		}
	}

	// 3a. Pre-mark cwd as trusted in ~/.claude.json so the interactive TUI
	// does not stop on the workspace-trust prompt. Best-effort: if this
	// fails (read-only filesystem, missing config), surface a warning but
	// proceed — the prompt may still appear and the run will time out, but
	// it's strictly more useful to try than to refuse.
	if err := ensureTrustedCwd(absCwd); err != nil {
		warn(t.options, fmt.Sprintf("pty: pre-trust cwd: %v", err))
	}

	// 4. Build settings JSON.
	settingsJSON, err := buildPTYSettings(t.options)
	if err != nil {
		failEarly(fmt.Errorf("pty: settings: %w", err))
		return
	}

	// 4a. Warn on ignored options (best-effort, non-fatal).
	warnIgnoredOptions(t.options)

	// 5. Assemble argv.
	argv := buildPTYArgv(cliPath, passSID, settingsJSON, t.options, prompt)

	// 6. Build env.
	env := os.Environ()
	for k, v := range t.options.Env {
		env = append(env, k+"="+v)
	}
	env = append(env, "CLAUDE_CODE_ENTRYPOINT=sdk-go-pty")

	// 7. Spawn with PTY.
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Dir = absCwd

	ptyFile, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		failEarly(fmt.Errorf("pty: start: %w", err))
		return
	}
	t.cmd = cmd
	t.ptyFile = ptyFile

	// 8. Spawn reader goroutine with a derived cancellable ctx so we can
	// shut it down regardless of why the main flow exits.
	readerCtx, cancelReader := context.WithCancel(ctx)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		t.runReader(readerCtx, ptyFile)
	}()

	// 9. Run the transcript tailer in a goroutine. The tailer has its
	// own internal Out channel; we relay messages onto msgChan so the
	// caller sees a single stream.
	tailerOut := make(chan Message, 16)
	tailer := &transcriptTailer{Path: transcriptPath, Out: tailerOut, StartOffset: startOffset}
	tailerErrCh := make(chan error, 1)
	tailerCtx, cancelTailer := context.WithCancel(ctx)
	go func() {
		tailerErrCh <- tailer.Run(tailerCtx)
		close(tailerOut)
	}()

	// teardown closes pty, kills child, cancels reader, waits for it.
	// Idempotent — protected by t.closed.
	teardown := func() {
		cancelReader()
		cancelTailer()
		t.killChild()
		// Close pty AFTER killing the child so the reader goroutine's
		// blocking Read unblocks with EOF/closed pipe and exits.
		if ptyFile != nil {
			_ = ptyFile.Close()
		}
		<-readerDone
	}

	// Relay loop: forward messages from tailer Out → msgChan.
	// Exit on: tailer Out closed (tailer returned), ctx done.
	//
	// Track the latest assistant text and total assistant-message count
	// so we can synthesize a ResultMessage at clean termination — the
	// TUI never writes a `result` line of its own (that is a `claude -p`
	// behavior), but consumers of this SDK expect one based on the
	// subprocess transport's contract.
	runStart := time.Now()
	var (
		terminalErr     error
		lastAssistant   *AssistantMessage
		numAssistants   int
		latestSessionID = t.sessionID
	)
	relayLoop := true
	for relayLoop {
		select {
		case m, ok := <-tailerOut:
			if !ok {
				// Tailer has returned and closed its Out.
				relayLoop = false
				break
			}
			if am, ok := m.(*AssistantMessage); ok {
				lastAssistant = am
				numAssistants++
			}
			select {
			case msgChan <- m:
			case <-ctx.Done():
				terminalErr = ctx.Err()
				relayLoop = false
			}
		case <-ctx.Done():
			terminalErr = ctx.Err()
			relayLoop = false
		}
	}

	// If ctx cancelled, kick the tailer too so it doesn't keep polling.
	cancelTailer()

	// Drain the tailer if we exited the loop via ctx.Done so its goroutine
	// can finish writing to tailerErrCh and close tailerOut.
	if terminalErr != nil {
		for range tailerOut {
			// drop
		}
	}

	// Get the tailer's terminal error (nil on clean stop or ctx.Err).
	tailerErr := <-tailerErrCh

	// Decide the error to surface: ctx cancellation takes precedence,
	// then tailer error (unless it's just the ctx error which we'd
	// already prefer from terminalErr anyway).
	finalErr := terminalErr
	if finalErr == nil && tailerErr != nil && !errors.Is(tailerErr, context.Canceled) && !errors.Is(tailerErr, context.DeadlineExceeded) {
		finalErr = tailerErr
	}

	// Synthesize a ResultMessage on clean termination so consumers built
	// against the subprocess transport's contract see a final result. We
	// have no token / cost numbers in TUI mode (those are only in the
	// `--output-format stream-json` event stream), so the Usage map is
	// flagged synthetic.
	if finalErr == nil && lastAssistant != nil {
		var resultText strings.Builder
		for _, b := range lastAssistant.Content {
			if tb, ok := b.(*TextBlock); ok {
				resultText.WriteString(tb.Text)
			}
		}
		synth := &ResultMessage{
			Subtype:       "success",
			DurationMS:    int(time.Since(runStart).Milliseconds()),
			DurationAPIMS: 0,
			IsError:       false,
			NumTurns:      numAssistants,
			SessionID:     latestSessionID,
			Result:        resultText.String(),
			Usage: map[string]any{
				"_synthetic":     true,
				"_source":        "pty-transport",
				"note":           "token/cost numbers are not available in TUI mode",
				"num_assistants": numAssistants,
			},
		}
		// Non-blocking-ish: if ctx is dead, just skip.
		select {
		case msgChan <- synth:
		case <-ctx.Done():
		}
	}

	close(msgChan)
	if finalErr != nil {
		errChan <- finalErr
	}
	close(errChan)

	teardown()
}

// runReader reads from the PTY master, feeds bytes through the DEC
// responder, and writes any reply bytes back to the master. Regular
// output is discarded — the transcript is the source of truth for
// messages.
//
// If the environment variable CLAUDE_PTY_DUMP is set, raw PTY output and
// reply bytes are appended to the named file (with [out]/[in] prefixes)
// for debugging. This is non-fatal: any IO error on the dump file is
// silently dropped to avoid masking the real run.
func (t *ptyTransport) runReader(ctx context.Context, ptyFile *os.File) {
	resp := newDECResponder(40, 120)
	buf := make([]byte, 4096)

	var dump *os.File
	if path := os.Getenv("CLAUDE_PTY_DUMP"); path != "" {
		f, derr := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if derr == nil {
			dump = f
			defer dump.Close()
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return
		}
		n, err := ptyFile.Read(buf)
		if n > 0 {
			if dump != nil {
				_, _ = dump.Write([]byte("\n[out] "))
				_, _ = dump.Write(buf[:n])
			}
			reply := resp.Feed(buf[:n])
			if len(reply) > 0 {
				if dump != nil {
					_, _ = dump.Write([]byte("\n[in]  "))
					_, _ = dump.Write(reply)
				}
				if _, werr := ptyFile.Write(reply); werr != nil {
					if errors.Is(werr, io.ErrClosedPipe) || errors.Is(werr, os.ErrClosed) {
						return
					}
					// Best effort — warn and keep reading.
					warn(t.options, fmt.Sprintf("pty: write reply: %v", werr))
				}
			}
		}
		if err != nil {
			// EOF or closed pipe are normal terminations.
			return
		}
	}
}

// Close terminates the child (SIGTERM, 2s grace, then SIGKILL) and
// releases the PTY. Safe to call multiple times.
func (t *ptyTransport) Close() error {
	if t.closed {
		return nil
	}
	t.closed = true
	t.killChild()
	if t.ptyFile != nil {
		_ = t.ptyFile.Close()
	}
	return nil
}

// killChild sends SIGTERM, waits up to 2 seconds, then sends SIGKILL.
// Returns once the process has been reaped (Wait returned) or after the
// kill+grace deadline if the OS is still holding it.
func (t *ptyTransport) killChild() {
	if t.cmd == nil || t.cmd.Process == nil {
		return
	}
	// Try a graceful SIGTERM first. Ignore errors — process may already
	// be gone.
	_ = t.cmd.Process.Signal(syscall.SIGTERM)

	done := make(chan struct{})
	go func() {
		_, _ = t.cmd.Process.Wait()
		close(done)
	}()

	select {
	case <-done:
		return
	case <-time.After(2 * time.Second):
		_ = t.cmd.Process.Kill()
		// Brief grace for the kernel to deliver the kill.
		select {
		case <-done:
		case <-time.After(1 * time.Second):
		}
	}
}

// --- helpers ---------------------------------------------------------------

// newSessionUUID returns a v4-shaped (8-4-4-4-12) hex UUID using crypto/rand.
// We don't pull in a UUID dependency for one identifier.
func newSessionUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	// RFC 4122 v4: set version (4) and variant (10x).
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	hexStr := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hexStr[0:8], hexStr[8:12], hexStr[12:16], hexStr[16:20], hexStr[20:32],
	), nil
}

// newestSessionID returns the session id (transcript basename without the
// .jsonl suffix) of the most-recently-modified transcript in the project
// directory for cwd. Used to resolve which session `--continue` will resume,
// since claude does not tell us the id ahead of time. Returns an error if
// the project directory has no transcripts yet.
func newestSessionID(home, absCwd string) (string, error) {
	dir := filepath.Join(home, ".claude", "projects", cwdSlug(absCwd))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("read project dir %s: %w", dir, err)
	}
	var (
		newestID    string
		newestMtime int64
	)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if mt := info.ModTime().UnixNano(); mt >= newestMtime {
			newestMtime = mt
			newestID = strings.TrimSuffix(name, ".jsonl")
		}
	}
	if newestID == "" {
		return "", fmt.Errorf("no existing session transcript in %s", dir)
	}
	return newestID, nil
}

// cwdSlug mirrors Claude Code's convention for the project directory name
// under ~/.claude/projects/. Empirically Claude Code replaces every
// character that is NOT [A-Za-z0-9-] with '-'. Hyphens themselves pass
// through unchanged. Consequences:
//   - leading '/' → leading '-'
//   - "/.dalek/" → "--dalek-" (slash + dot)
//   - "/tmp/TestX_E2E/001" → "-tmp-TestX-E2E-001" (slash and underscore)
func cwdSlug(absPath string) string {
	b := make([]byte, len(absPath))
	for i := 0; i < len(absPath); i++ {
		c := absPath[i]
		switch {
		case c >= 'A' && c <= 'Z':
			b[i] = c
		case c >= 'a' && c <= 'z':
			b[i] = c
		case c >= '0' && c <= '9':
			b[i] = c
		case c == '-':
			b[i] = c
		default:
			b[i] = '-'
		}
	}
	return string(b)
}

// resolveTranscriptPath returns the absolute JSONL path Claude Code will
// write its session transcript to, given the user's home directory, the
// absolute working directory, and the session UUID.
func resolveTranscriptPath(home, cwd, uuid string) string {
	return filepath.Join(home, ".claude", "projects", cwdSlug(cwd), uuid+".jsonl")
}

// buildPTYArgv assembles the argv for the PTY-launched claude process.
// Order: fixed flags, then opt-driven pass-through flags, then the prompt
// as the final positional argument.
//
// sessionID is passed via --session-id only when non-empty. When resuming
// or continuing an existing session WITHOUT forking, claude rejects an
// explicit --session-id ("--session-id can only be used with --continue or
// --resume if --fork-session is also specified"), so the caller passes an
// empty sessionID in that case and the flag is omitted.
func buildPTYArgv(cliPath, sessionID, settingsJSON string, opts *AgentOptions, prompt string) []string {
	argv := []string{cliPath}
	if sessionID != "" {
		argv = append(argv, "--session-id", sessionID)
	}
	argv = append(argv,
		"--dangerously-skip-permissions",
		"--settings", settingsJSON,
	)

	if opts != nil {
		if opts.Model != "" {
			argv = append(argv, "--model", opts.Model)
		}
		// Cwd is honored via cmd.Dir (set in run()); claude itself does
		// not accept a --cwd flag.
		if opts.SystemPrompt != nil {
			// Forward even if empty — the SDK's "clear default" semantic
			// uses an explicit empty string.
			argv = append(argv, "--system-prompt", *opts.SystemPrompt)
		}
		if opts.SystemPromptPreset != nil && opts.SystemPromptPreset.Append != "" {
			argv = append(argv, "--append-system-prompt", opts.SystemPromptPreset.Append)
		}
		for _, d := range opts.AddDirs {
			argv = append(argv, "--add-dir", d)
		}
		for _, tool := range opts.AllowedTools {
			argv = append(argv, "--allowedTools", tool)
		}
		for _, tool := range opts.DisallowedTools {
			argv = append(argv, "--disallowedTools", tool)
		}
		if opts.McpServersPath != "" {
			argv = append(argv, "--mcp-config", opts.McpServersPath)
		}
		if opts.Resume != "" {
			argv = append(argv, "--resume", opts.Resume)
		}
		if opts.ContinueConversation {
			argv = append(argv, "--continue")
		}
		if opts.ForkSession {
			argv = append(argv, "--fork-session")
		}
		for flag, value := range opts.ExtraArgs {
			normalized := flag
			if !strings.HasPrefix(normalized, "--") {
				normalized = "--" + normalized
			}
			if value == nil {
				argv = append(argv, normalized)
			} else {
				argv = append(argv, normalized, *value)
			}
		}
	}

	argv = append(argv, prompt)
	return argv
}

// warn emits a single line via opts.Stderr if a callback is configured;
// otherwise it is a no-op. Used for "ignored option" notices.
func warn(opts *AgentOptions, msg string) {
	if opts == nil || opts.Stderr == nil {
		return
	}
	opts.Stderr(msg)
}

// warnIgnoredOptions emits one warning per option that is set on opts but
// is not honoured by the PTY backend. Silent if opts.Stderr is nil.
func warnIgnoredOptions(opts *AgentOptions) {
	if opts == nil || opts.Stderr == nil {
		return
	}
	if opts.CanUseTool != nil {
		warn(opts, "pty backend: CanUseTool callback is ignored (no host callback channel)")
	}
	if len(opts.Hooks) > 0 {
		warn(opts, "pty backend: Hooks are ignored")
	}
	if opts.IncludePartialMessages {
		warn(opts, "pty backend: IncludePartialMessages is ignored")
	}
	if len(opts.Betas) > 0 {
		warn(opts, "pty backend: Betas are ignored")
	}
	if opts.Thinking != nil {
		warn(opts, "pty backend: Thinking is ignored")
	}
	if opts.Effort != "" {
		warn(opts, "pty backend: Effort is ignored")
	}
	if opts.MaxBudgetUSD != nil {
		warn(opts, "pty backend: MaxBudgetUSD is ignored")
	}
	if opts.MaxTurns != 0 {
		warn(opts, "pty backend: MaxTurns is ignored")
	}
	if opts.PermissionMode != "" {
		warn(opts, "pty backend: PermissionMode is ignored (always --dangerously-skip-permissions)")
	}
	if len(opts.Plugins) > 0 {
		warn(opts, "pty backend: Plugins are ignored")
	}
	if opts.Sandbox != nil {
		warn(opts, "pty backend: Sandbox is ignored")
	}
	if opts.OutputFormat != nil {
		warn(opts, "pty backend: OutputFormat is ignored")
	}
	if opts.EnableFileCheckpointing {
		warn(opts, "pty backend: EnableFileCheckpointing is ignored")
	}
	if opts.MaxThinkingTokens != nil {
		warn(opts, "pty backend: MaxThinkingTokens is ignored")
	}
	if opts.ToolsPreset != nil {
		warn(opts, "pty backend: ToolsPreset is ignored")
	}
	if opts.FallbackModel != "" {
		warn(opts, "pty backend: FallbackModel is ignored")
	}
	if opts.PermissionPromptToolName != "" {
		warn(opts, "pty backend: PermissionPromptToolName is ignored")
	}
	if opts.User != "" {
		warn(opts, "pty backend: User is ignored")
	}
	if len(opts.Agents) > 0 {
		warn(opts, "pty backend: Agents are ignored")
	}
	if len(opts.SettingSources) > 0 {
		warn(opts, "pty backend: SettingSources are ignored")
	}
	if len(opts.McpServers) > 0 {
		warn(opts, "pty backend: McpServers is ignored — use WithMcpServersPath to point at an MCP config file")
	}
}
