package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"
)

// transcriptTailer tails a Claude Code session JSONL file and emits parsed
// Messages on Out until a terminal assistant stop_reason is observed or
// ctx is cancelled.
//
// The tailer is poll-based (no fsnotify dependency). It tracks the byte
// offset into the file so that a half-written trailing line (one whose
// terminating newline has not yet been flushed by the writer) is left in
// place and re-read on the next iteration. File-not-found is treated as a
// transient condition and the tailer keeps waiting for the file to appear.
//
// The tailer never closes Out — the caller owns the channel lifecycle.
type transcriptTailer struct {
	// Path is the absolute path to the session JSONL file.
	Path string
	// Out is the send-only channel that receives parsed Messages.
	Out chan<- Message

	// initialPoll is the poll interval used before the first new line is
	// observed. Zero value means use the default (1 * time.Second).
	// Intended for tests; production code should leave this zero.
	initialPoll time.Duration
	// steadyPoll is the poll interval used after at least one line has been
	// read. Zero value means use the default (10 * time.Second).
	// Intended for tests; production code should leave this zero.
	steadyPoll time.Duration

	// StartOffset is the byte offset to begin reading from. For a fresh
	// session it is zero (the file does not exist yet). For a resumed or
	// continued session it should be the size of the existing transcript
	// at launch time, so that only the new turn's lines are emitted rather
	// than the entire replayed history.
	StartOffset int64
}

// internal types written by Claude Code into the session JSONL that are not
// part of the SDK protocol surface — silently skipped by the tailer.
//
// We intentionally allow-list the set of types we DO forward (see
// forwardableTypes below) rather than block-list these, so any new
// internal type Claude Code introduces is handled correctly by default.

// forwardableTypes is the set of top-level "type" values we forward to
// parseMessage. Anything else is silently skipped.
func isForwardableType(t string) bool {
	switch t {
	case "user", "assistant", "system", "result", "stream_event", "rate_limit_event":
		return true
	default:
		return false
	}
}

// Run blocks until a terminal assistant stop is observed (returns nil),
// ctx is cancelled (returns ctx.Err()), or a persistent IO error occurs
// (returns the error). Transient conditions — ENOENT, EOF, transient read
// errors — are retried.
func (t *transcriptTailer) Run(ctx context.Context) error {
	initial := t.initialPoll
	if initial == 0 {
		initial = 1 * time.Second
	}
	steady := t.steadyPoll
	if steady == 0 {
		steady = 10 * time.Second
	}

	offset := t.StartOffset
	var carry []byte // partial trailing line not yet terminated by '\n'
	seenLine := false

	for {
		// Check ctx first so we don't do an extra read after cancel.
		if err := ctx.Err(); err != nil {
			return err
		}

		newBytes, eof, err := readSince(t.Path, offset)
		if err != nil {
			// Persistent (e.g. permission denied) errors are returned.
			// ENOENT and transient read errors are NOT persistent.
			if !isTransient(err) {
				return err
			}
			// fall through to sleep
		} else {
			offset += int64(len(newBytes))

			if len(newBytes) > 0 {
				combined := append(carry, newBytes...)
				// Split on '\n'. The last fragment is either an
				// empty string (if combined ends with '\n') or a
				// partial line — keep it in carry.
				lastNL := bytes.LastIndexByte(combined, '\n')
				var complete []byte
				if lastNL < 0 {
					// No newline at all — everything is carry.
					carry = combined
					complete = nil
				} else {
					complete = combined[:lastNL] // strip the trailing '\n'
					// carry = bytes AFTER the last '\n' (possibly empty)
					carry = append(carry[:0], combined[lastNL+1:]...)
				}

				if len(complete) > 0 {
					for _, line := range bytes.Split(complete, []byte{'\n'}) {
						if len(bytes.TrimSpace(line)) == 0 {
							continue
						}
						terminal, err := t.handleLine(ctx, line)
						if err != nil {
							return err
						}
						if terminal {
							return nil
						}
						seenLine = true
					}
				}
			}

			// eof just means we've consumed the file up to its current
			// length; loop and poll again.
			_ = eof
		}

		// Sleep until next poll, but respond to ctx cancellation.
		d := initial
		if seenLine {
			d = steady
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
}

// handleLine parses a single JSONL line. If it is a forwardable message
// type, it is sent on t.Out (respecting ctx cancellation). Returns
// (terminal, error). Malformed JSON is silently skipped (the writer may
// be flushing mid-line in odd edge cases); a parseMessage error on a
// known-forwardable type IS returned, since that indicates a real
// protocol-shape mismatch we want to surface.
func (t *transcriptTailer) handleLine(ctx context.Context, line []byte) (bool, error) {
	var raw map[string]any
	if err := json.Unmarshal(line, &raw); err != nil {
		// Best-effort skip: a corrupt JSONL line shouldn't crash the
		// SDK. The next line is likely fine.
		return false, nil
	}

	typeStr, _ := raw["type"].(string)
	if !isForwardableType(typeStr) {
		return false, nil
	}

	msg, err := parseMessage(raw)
	if err != nil {
		return false, err
	}

	// Decide terminality BEFORE forwarding so we know whether to return
	// after the send. But the contract says: forward first, then signal.
	terminal := isTerminalAssistant(typeStr, raw)

	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case t.Out <- msg:
	}
	return terminal, nil
}

// isTerminalAssistant reports whether the raw JSONL line represents an
// assistant message whose stop_reason indicates the turn has ended (i.e.
// the agent is not asking for a tool result or a pause).
//
// Important subtlety observed against real Claude Code transcripts: when
// extended thinking is active, a single model response is serialized into
// TWO consecutive assistant lines — a thinking-only line and then the text
// line — and BOTH carry stop_reason "end_turn". Treating the thinking-only
// line as terminal would stop the tail before the actual answer arrives and
// return an empty / thinking-only result. We therefore require a terminal
// assistant message to contain at least one text block; a thinking-only
// message is forwarded but not treated as the end of the turn, so the tail
// continues to the text line that follows.
//
// Trade-off: a (very rare) turn that genuinely ends with thinking and no
// text would not be detected as terminal and would fall through to the
// context timeout. Real Claude responses with stop_reason "end_turn" always
// include a text block, so this is acceptable.
func isTerminalAssistant(typeStr string, raw map[string]any) bool {
	if typeStr != "assistant" {
		return false
	}
	msg, ok := raw["message"].(map[string]any)
	if !ok {
		return false
	}
	sr, _ := msg["stop_reason"].(string)
	if sr == "" {
		return false
	}
	switch sr {
	case "tool_use", "pause_turn":
		return false
	}
	// Require at least one text block — see the doc comment above.
	content, _ := msg["content"].([]any)
	for _, item := range content {
		block, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if bt, _ := block["type"].(string); bt == "text" {
			return true
		}
	}
	return false
}

// readSince reads all bytes appended to path since offset. Returns the
// bytes, whether EOF was reached at end of read (always true here since
// we ReadAll), and any error.
func readSince(path string, offset int64) ([]byte, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()

	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, false, err
		}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		// io.EOF from ReadAll is not propagated; any other error here
		// is treated as transient by the caller's isTransient gate.
		return data, true, err
	}
	return data, true, nil
}

// isTransient returns true for IO conditions that should NOT terminate
// the tailer — the most common case is "file does not exist yet".
func isTransient(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	// Permission errors etc. are NOT transient.
	return false
}
