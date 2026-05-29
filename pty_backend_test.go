//go:build !nopty

package claude

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// requireE2E skips the test unless CLAUDE_PTY_E2E=1.
func requireE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("CLAUDE_PTY_E2E") == "" {
		t.Skip("set CLAUDE_PTY_E2E=1 to run (spends model credits)")
	}
}

// TestPTYBackend_E2E_Smoke is the baseline single-shot smoke: drive a
// fresh temp cwd, ask for a deterministic short answer, assert at least
// one assistant message and a clean exit.
func TestPTYBackend_E2E_Smoke(t *testing.T) {
	requireE2E(t)

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	msgs, errs := Query(ctx, "Respond with exactly: PTY_OK",
		WithPTYBackend(),
		WithCwd(dir),
		WithModel("sonnet"),
	)

	var (
		sawAssistant bool
		sawResult    bool
		assistantTxt strings.Builder
	)
	for m := range msgs {
		switch v := m.(type) {
		case *AssistantMessage:
			sawAssistant = true
			for _, b := range v.Content {
				if tb, ok := b.(*TextBlock); ok {
					assistantTxt.WriteString(tb.Text)
				}
			}
		case *ResultMessage:
			sawResult = true
			if v.IsError {
				t.Errorf("ResultMessage.IsError = true")
			}
		}
	}
	if err := <-errs; err != nil {
		t.Fatalf("err: %v", err)
	}
	if !sawAssistant {
		t.Fatal("no assistant message observed")
	}
	if !sawResult {
		t.Logf("note: no result message in transcript (claude may not emit one in TUI mode)")
	}
	if !strings.Contains(assistantTxt.String(), "PTY_OK") {
		t.Errorf("assistant text %q does not contain PTY_OK", assistantTxt.String())
	}
}

// TestPTYBackend_E2E_Parallel runs four concurrent PTY queries from
// independent cwds and asserts each one completes successfully. The
// transcript path includes a per-run UUID and the cwd slug so the
// runs should not interfere even though they share ~/.claude.json.
func TestPTYBackend_E2E_Parallel(t *testing.T) {
	requireE2E(t)

	const n = 4
	var wg sync.WaitGroup
	wg.Add(n)
	errs := make([]error, n)
	answers := make([]string, n)

	for i := 0; i < n; i++ {
		i := i
		go func() {
			defer wg.Done()
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			token := "PAR_OK_" + string(rune('A'+i))
			msgs, errCh := Query(ctx, "Respond with exactly: "+token,
				WithPTYBackend(),
				WithCwd(dir),
				WithModel("sonnet"),
			)
			var got strings.Builder
			for m := range msgs {
				if am, ok := m.(*AssistantMessage); ok {
					for _, b := range am.Content {
						if tb, ok := b.(*TextBlock); ok {
							got.WriteString(tb.Text)
						}
					}
				}
			}
			if e := <-errCh; e != nil {
				errs[i] = e
				return
			}
			answers[i] = got.String()
		}()
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Errorf("run %d err: %v", i, e)
		}
	}
	for i, a := range answers {
		want := "PAR_OK_" + string(rune('A'+i))
		if !strings.Contains(a, want) {
			t.Errorf("run %d: text %q does not contain %q", i, a, want)
		}
	}
}

// TestPTYBackend_E2E_CtxCancel verifies that cancelling the context
// terminates the underlying claude process and surfaces ctx.Err() on
// the err channel within a small bound (well under the wall-clock the
// real query would have taken).
func TestPTYBackend_E2E_CtxCancel(t *testing.T) {
	requireE2E(t)

	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())

	// Prompt designed to take a few seconds — we'll cancel before then.
	msgs, errCh := Query(ctx, "Write the numbers 1 to 30, one per line, with a 1-second pause between each",
		WithPTYBackend(),
		WithCwd(dir),
		WithModel("sonnet"),
	)

	// Give the spawn a chance to start, then cancel.
	go func() {
		time.Sleep(3 * time.Second)
		cancel()
	}()

	start := time.Now()
	for range msgs {
		// Drain; we don't care about content here.
	}
	err := <-errCh
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected ctx error, got nil (elapsed %v)", elapsed)
	}
	if err != context.Canceled {
		t.Errorf("expected context.Canceled, got %v", err)
	}
	// Should finish well within 30s — much less than the unbounded prompt
	// would otherwise take.
	if elapsed > 30*time.Second {
		t.Errorf("cancellation took %v, expected <30s", elapsed)
	}
}

// TestPTYBackend_E2E_Resume verifies single-shot conversations can be
// continued: round 1 plants a secret in a session, round 2 resumes that
// session id and must recall it, round 3 uses --continue (no explicit id)
// and must also recall it.
func TestPTYBackend_E2E_Resume(t *testing.T) {
	requireE2E(t)

	dir := t.TempDir()
	const secret = "ZEBRA77"

	// Round 1: plant the secret, capture the session id.
	run := func(prompt string, extra ...Option) (string, string) {
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		defer cancel()
		opts := append([]Option{
			WithPTYBackend(), WithCwd(dir), WithModel("sonnet"),
		}, extra...)
		msgs, errs := Query(ctx, prompt, opts...)
		var txt strings.Builder
		var sid string
		for m := range msgs {
			switch v := m.(type) {
			case *AssistantMessage:
				for _, b := range v.Content {
					if tb, ok := b.(*TextBlock); ok {
						txt.WriteString(tb.Text)
					}
				}
			case *ResultMessage:
				sid = v.SessionID
			}
		}
		if err := <-errs; err != nil {
			t.Fatalf("query %q: %v", prompt, err)
		}
		return sid, txt.String()
	}

	sid, _ := run("Remember this secret word: " + secret + ". Just acknowledge.")
	if sid == "" {
		t.Fatal("round 1 produced no session id")
	}

	// Round 2: resume by id, must recall the secret.
	_, ans2 := run("What was the secret word? Answer with just the word.", WithResume(sid))
	if !strings.Contains(strings.ToUpper(ans2), secret) {
		t.Errorf("resume by id failed to recall secret; answer=%q", ans2)
	}

	// Round 3: --continue (latest session in cwd), must recall the secret.
	_, ans3 := run("Repeat the secret word once more.", WithContinueConversation())
	if !strings.Contains(strings.ToUpper(ans3), secret) {
		t.Errorf("--continue failed to recall secret; answer=%q", ans3)
	}
}

// TestPTYBackend_E2E_ToolUse asks claude to actually execute a tool
// (Bash) and verifies we observe at least one assistant message
// containing a tool_use block. This exercises the multi-message
// transcript path, not just the single final assistant message.
func TestPTYBackend_E2E_ToolUse(t *testing.T) {
	requireE2E(t)

	dir := t.TempDir()
	// Drop a file so the tool has something to find.
	if err := os.WriteFile(dir+"/MARKER.txt", []byte("found me"), 0o644); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	msgs, errCh := Query(ctx,
		"List files in the current directory using bash, then tell me what files you found",
		WithPTYBackend(),
		WithCwd(dir),
		WithModel("sonnet"),
	)

	var sawToolUse, sawTextResponse bool
	var finalText strings.Builder
	for m := range msgs {
		if am, ok := m.(*AssistantMessage); ok {
			for _, b := range am.Content {
				switch bb := b.(type) {
				case *ToolUseBlock:
					sawToolUse = true
					t.Logf("tool_use: %s", bb.Name)
				case *TextBlock:
					sawTextResponse = true
					finalText.WriteString(bb.Text)
				}
			}
		}
	}
	if err := <-errCh; err != nil {
		t.Fatalf("err: %v", err)
	}
	if !sawToolUse {
		t.Errorf("expected at least one tool_use block, saw none")
	}
	if !sawTextResponse {
		t.Errorf("expected at least one text response block, saw none")
	}
	if !strings.Contains(finalText.String(), "MARKER") {
		t.Logf("note: final text %q did not mention MARKER.txt — claude may have listed differently", finalText.String())
	}
}
