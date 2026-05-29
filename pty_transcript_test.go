package claude

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeFile is a tiny helper that fails the test on IO error.
func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// appendFile appends bytes to an existing file.
func appendFile(t *testing.T, path string, data []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open append %s: %v", path, err)
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		t.Fatalf("append %s: %v", path, err)
	}
}

// fastPoll returns a tailer struct preconfigured with sub-second poll
// intervals so tests don't sleep for seconds.
func fastTailer(path string, out chan<- Message) *transcriptTailer {
	return &transcriptTailer{
		Path:        path,
		Out:         out,
		initialPoll: 10 * time.Millisecond,
		steadyPoll:  10 * time.Millisecond,
	}
}

// TestPTYTranscriptTerminalDetection feeds the on-disk fixture and asserts
// that the tailer terminates on the final end_turn assistant message AND
// that the last forwarded message is an *AssistantMessage.
func TestPTYTranscriptTerminalDetection(t *testing.T) {
	src, err := os.ReadFile(filepath.FromSlash("testdata/transcript/sample_tail.jsonl"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	writeFile(t, path, src)

	out := make(chan Message, 32)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	tailer := fastTailer(path, out)
	doneRun := make(chan error, 1)
	go func() { doneRun <- tailer.Run(ctx) }()

	var collected []Message
	var runErr error
	deadline := time.After(3 * time.Second)
gather:
	for {
		select {
		case m := <-out:
			collected = append(collected, m)
		case runErr = <-doneRun:
			// drain any final buffered messages, then exit
			for {
				select {
				case m := <-out:
					collected = append(collected, m)
				default:
					break gather
				}
			}
		case <-deadline:
			t.Fatalf("Run did not return within 3s")
		}
	}
	if runErr != nil {
		t.Fatalf("Run returned error: %v", runErr)
	}

	if len(collected) == 0 {
		t.Fatalf("no messages forwarded")
	}
	last := collected[len(collected)-1]
	if _, ok := last.(*AssistantMessage); !ok {
		t.Fatalf("last forwarded message is %T, want *AssistantMessage", last)
	}

	// Sanity: at least one *UserMessage and one *AssistantMessage should be
	// in there (the fixture has 2 of each forwardable).
	var nUser, nAssist int
	for _, m := range collected {
		switch m.(type) {
		case *UserMessage:
			nUser++
		case *AssistantMessage:
			nAssist++
		}
	}
	if nUser < 1 || nAssist < 1 {
		t.Fatalf("expected at least 1 user and 1 assistant message, got user=%d assistant=%d", nUser, nAssist)
	}
}

func TestPTYTranscriptSkipsInternalTypes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")

	// Synthetic: queue-op, ai-title, attachment, then a terminal assistant.
	lines := []string{
		`{"type":"queue-operation","operation":"enqueue"}`,
		`{"type":"ai-title","aiTitle":"x"}`,
		`{"type":"attachment","attachment":{"type":"x"}}`,
		`{"type":"last-prompt","lastPrompt":"x"}`,
		`{"type":"summary","summary":"x"}`,
		// Terminal assistant message (minimum fields parseAssistantMessage requires)
		`{"type":"assistant","message":{"model":"claude-opus-4-7","stop_reason":"end_turn","content":[{"type":"text","text":"hi"}]}}`,
	}
	var data []byte
	for _, l := range lines {
		data = append(data, []byte(l)...)
		data = append(data, '\n')
	}
	writeFile(t, path, data)

	out := make(chan Message, 8)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	tailer := fastTailer(path, out)
	errCh := make(chan error, 1)
	go func() { errCh <- tailer.Run(ctx) }()

	var got []Message
loop:
	for {
		select {
		case m := <-out:
			got = append(got, m)
		case err := <-errCh:
			if err != nil {
				t.Fatalf("Run returned error: %v", err)
			}
			// drain any final messages
			for {
				select {
				case m := <-out:
					got = append(got, m)
				default:
					break loop
				}
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timeout waiting for tailer")
		}
	}

	if len(got) != 1 {
		t.Fatalf("expected 1 forwarded message, got %d (%v)", len(got), got)
	}
	if _, ok := got[0].(*AssistantMessage); !ok {
		t.Fatalf("expected *AssistantMessage, got %T", got[0])
	}
}

func TestPTYTranscriptPartialLineThenAppend(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")

	// First write: a complete user line, then HALF of an assistant line
	// (no trailing newline, JSON truncated mid-string).
	completeUser := `{"type":"user","message":{"role":"user","content":"hi"}}` + "\n"
	partial := `{"type":"assistant","message":{"model":"claude-opus-4-7","stop_reason":"end_t`
	writeFile(t, path, []byte(completeUser+partial))

	out := make(chan Message, 8)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	tailer := fastTailer(path, out)
	errCh := make(chan error, 1)
	go func() { errCh <- tailer.Run(ctx) }()

	// Should see the user message first.
	select {
	case m := <-out:
		if _, ok := m.(*UserMessage); !ok {
			t.Fatalf("expected *UserMessage first, got %T", m)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("did not receive user message")
	}

	// Now finish the partial line.
	rest := `urn","content":[{"type":"text","text":"done"}]}}` + "\n"
	appendFile(t, path, []byte(rest))

	select {
	case m := <-out:
		am, ok := m.(*AssistantMessage)
		if !ok {
			t.Fatalf("expected *AssistantMessage, got %T", m)
		}
		if am.Model != "claude-opus-4-7" {
			t.Fatalf("unexpected model %q", am.Model)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("did not receive assistant message after append")
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Run did not return after terminal stop")
	}
}

func TestPTYTranscriptFileNotFoundWait(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "later.jsonl")

	out := make(chan Message, 4)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	tailer := fastTailer(path, out)
	errCh := make(chan error, 1)
	go func() { errCh <- tailer.Run(ctx) }()

	// Wait a bit, confirm nothing has been forwarded and Run is still
	// running.
	select {
	case <-errCh:
		t.Fatalf("Run returned before file even existed")
	case <-time.After(80 * time.Millisecond):
	}

	// Now create the file with a single terminal assistant message.
	line := `{"type":"assistant","message":{"model":"claude-opus-4-7","stop_reason":"end_turn","content":[{"type":"text","text":"hi"}]}}` + "\n"
	writeFile(t, path, []byte(line))

	select {
	case m := <-out:
		if _, ok := m.(*AssistantMessage); !ok {
			t.Fatalf("expected *AssistantMessage, got %T", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("did not receive message after file creation")
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Run did not terminate after end_turn")
	}
}

func TestPTYTranscriptCtxCancel(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	// Write only non-terminal content (tool_use stop_reason) so Run keeps
	// waiting indefinitely.
	line := `{"type":"assistant","message":{"model":"claude-opus-4-7","stop_reason":"tool_use","content":[{"type":"text","text":"hi"}]}}` + "\n"
	writeFile(t, path, []byte(line))

	out := make(chan Message, 4)
	ctx, cancel := context.WithCancel(context.Background())

	tailer := fastTailer(path, out)
	errCh := make(chan error, 1)
	go func() { errCh <- tailer.Run(ctx) }()

	// Drain whatever non-terminal message gets forwarded.
	select {
	case <-out:
	case <-time.After(500 * time.Millisecond):
		// Not fatal — Run may not have read yet.
	}

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("Run did not return promptly after cancel")
	}
}

// TestPTYTranscriptForwardableTypePredicate is a tiny table-driven sanity
// check on the type allow-list so future edits don't silently drop a
// protocol message type.
func TestPTYTranscriptForwardableTypePredicate(t *testing.T) {
	cases := []struct {
		typ  string
		want bool
	}{
		{"user", true},
		{"assistant", true},
		{"system", true},
		{"result", true},
		{"stream_event", true},
		{"rate_limit_event", true},

		{"queue-operation", false},
		{"attachment", false},
		{"ai-title", false},
		{"last-prompt", false},
		{"summary", false},
		{"", false},
		{"unknown-future-type", false},
	}
	for _, c := range cases {
		if got := isForwardableType(c.typ); got != c.want {
			t.Errorf("isForwardableType(%q) = %v, want %v", c.typ, got, c.want)
		}
	}
}

// TestPTYTranscriptIsTerminalAssistant verifies the stop_reason rules in
// isolation.
func TestPTYTranscriptIsTerminalAssistant(t *testing.T) {
	textBlock := []any{map[string]any{"type": "text", "text": "hi"}}
	thinkingBlock := []any{map[string]any{"type": "thinking", "thinking": "hmm"}}

	cases := []struct {
		name    string
		typeStr string
		msg     map[string]any
		want    bool
	}{
		{"end_turn_with_text", "assistant", map[string]any{"stop_reason": "end_turn", "content": textBlock}, true},
		{"stop_sequence_with_text", "assistant", map[string]any{"stop_reason": "stop_sequence", "content": textBlock}, true},
		{"max_tokens_with_text", "assistant", map[string]any{"stop_reason": "max_tokens", "content": textBlock}, true},
		// Thinking-only end_turn must NOT be terminal: the real text answer
		// arrives on the next assistant line (extended-thinking split).
		{"end_turn_thinking_only", "assistant", map[string]any{"stop_reason": "end_turn", "content": thinkingBlock}, false},
		{"end_turn_no_content", "assistant", map[string]any{"stop_reason": "end_turn"}, false},
		{"tool_use_not_terminal", "assistant", map[string]any{"stop_reason": "tool_use", "content": textBlock}, false},
		{"pause_turn_not_terminal", "assistant", map[string]any{"stop_reason": "pause_turn", "content": textBlock}, false},
		{"empty_stop_reason", "assistant", map[string]any{"stop_reason": "", "content": textBlock}, false},
		{"missing_stop_reason", "assistant", map[string]any{"content": textBlock}, false},
		{"wrong_type_user", "user", map[string]any{"stop_reason": "end_turn", "content": textBlock}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := map[string]any{"type": c.typeStr, "message": c.msg}
			if got := isTerminalAssistant(c.typeStr, raw); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}
