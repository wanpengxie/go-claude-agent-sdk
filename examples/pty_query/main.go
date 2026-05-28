// Example: one-shot query via the PTY backend.
//
// Usage: go run ./examples/pty_query "your prompt here"
//
// The PTY backend drives the interactive `claude` TUI inside a
// pseudo-terminal and emits Messages by tailing the session JSONL
// transcript instead of using `--output-format stream-json`.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"

	claude "github.com/wanpengxie/go-claude-agent-sdk"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: pty_query <prompt>")
		os.Exit(2)
	}
	prompt := strings.Join(os.Args[1:], " ")

	cwd, err := os.Getwd()
	if err != nil {
		log.Fatalf("getwd: %v", err)
	}

	ctx := context.Background()
	msgs, errs := claude.Query(ctx, prompt,
		claude.WithPTYBackend(),
		claude.WithCwd(cwd),
	)

	var (
		isError      bool
		gotResult    bool
		assistantTxt strings.Builder
	)
	for msg := range msgs {
		switch m := msg.(type) {
		case *claude.AssistantMessage:
			for _, block := range m.Content {
				if tb, ok := block.(*claude.TextBlock); ok {
					assistantTxt.WriteString(tb.Text)
				}
			}
		case *claude.ResultMessage:
			gotResult = true
			isError = m.IsError
			fmt.Fprintf(os.Stderr, "[done] duration=%dms session=%s\n", m.DurationMS, m.SessionID)
		}
	}
	if err := <-errs; err != nil {
		log.Fatal(err)
	}
	fmt.Println(assistantTxt.String())
	if !gotResult {
		fmt.Fprintln(os.Stderr, "[warn] no result message")
	}
	if isError {
		os.Exit(1)
	}
}
