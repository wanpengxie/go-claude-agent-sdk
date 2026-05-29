package claude

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCwdSlug(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"root", "/", "-"},
		{"home_user", "/home/x", "-home-x"},
		{"nested", "/home/x/proj/sub", "-home-x-proj-sub"},
		{"trailing_slash", "/foo/bar/", "-foo-bar-"},
		{"no_slashes", "abc", "abc"},
		{"empty", "", ""},
		{"underscore_to_dash", "/tmp/Test_X/001", "-tmp-Test-X-001"},
		{"dotfile_double_dash", "/home/u/.dalek/sub", "-home-u--dalek-sub"},
		{"hyphen_preserved", "/foo-bar/baz", "-foo-bar-baz"},
		{"mixed", "/data/a_b.c/x", "-data-a-b-c-x"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := cwdSlug(c.in); got != c.want {
				t.Fatalf("cwdSlug(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestResolveTranscriptPath(t *testing.T) {
	home := "/home/alice"
	cwd := "/home/alice/projects/foo"
	uuid := "01234567-89ab-cdef-0123-456789abcdef"
	got := resolveTranscriptPath(home, cwd, uuid)
	want := filepath.Join(home, ".claude", "projects", "-home-alice-projects-foo", uuid+".jsonl")
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestNewSessionUUIDShape(t *testing.T) {
	id, err := newSessionUUID()
	if err != nil {
		t.Fatalf("newSessionUUID: %v", err)
	}
	parts := strings.Split(id, "-")
	if len(parts) != 5 {
		t.Fatalf("expected 5 hyphen-separated groups, got %d in %q", len(parts), id)
	}
	wantLens := []int{8, 4, 4, 4, 12}
	for i, p := range parts {
		if len(p) != wantLens[i] {
			t.Fatalf("group %d length = %d, want %d (uuid=%q)", i, len(p), wantLens[i], id)
		}
	}
	// v4 marker: third group starts with '4'
	if parts[2][0] != '4' {
		t.Fatalf("expected v4 marker at index [2][0], got %q in %q", parts[2][:1], id)
	}
}

func TestBuildPTYArgv_Minimal(t *testing.T) {
	opts := &AgentOptions{}
	argv := buildPTYArgv("/bin/claude", "sid", `{"a":1}`, opts, "hello world")
	want := []string{
		"/bin/claude",
		"--session-id", "sid",
		"--dangerously-skip-permissions",
		"--settings", `{"a":1}`,
		"hello world",
	}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %#v\nwant %#v", argv, want)
	}
}

func TestBuildPTYArgv_AllPassThrough(t *testing.T) {
	empty := ""
	customSP := "you are concise"
	opts := &AgentOptions{
		Model:                "sonnet",
		Cwd:                  "/tmp/work",
		SystemPrompt:         &customSP,
		SystemPromptPreset:   &SystemPromptPreset{Append: "extra"},
		AddDirs:              []string{"/a", "/b"},
		AllowedTools:         []string{"Read", "Bash"},
		DisallowedTools:      []string{"Write"},
		McpServersPath:       "/etc/mcp.json",
		Resume:               "abc",
		ContinueConversation: true,
	}
	argv := buildPTYArgv("/bin/claude", "sid", "{}", opts, "do thing")

	// Build expected prefix (deterministic up through the ContinueConversation flag).
	// Map order for ExtraArgs is non-deterministic but we don't set any here, so OK.
	want := []string{
		"/bin/claude",
		"--session-id", "sid",
		"--dangerously-skip-permissions",
		"--settings", "{}",
		"--model", "sonnet",
		"--system-prompt", customSP,
		"--append-system-prompt", "extra",
		"--add-dir", "/a",
		"--add-dir", "/b",
		"--allowedTools", "Read",
		"--allowedTools", "Bash",
		"--disallowedTools", "Write",
		"--mcp-config", "/etc/mcp.json",
		"--resume", "abc",
		"--continue",
		"do thing",
	}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv mismatch.\n got: %#v\nwant: %#v", argv, want)
	}

	// Sanity: when SystemPrompt is nil pointer, --system-prompt is omitted.
	opts.SystemPrompt = nil
	argv = buildPTYArgv("/bin/claude", "sid", "{}", opts, "do thing")
	if containsArg(argv, "--system-prompt") {
		t.Fatalf("--system-prompt should be omitted when SystemPrompt is nil, got %v", argv)
	}

	// Sanity: when SystemPrompt is &"", --system-prompt is forwarded with empty value.
	opts.SystemPrompt = &empty
	argv = buildPTYArgv("/bin/claude", "sid", "{}", opts, "do thing")
	if !hasFlagPair(argv, "--system-prompt", "") {
		t.Fatalf("expected --system-prompt with empty value to be present, got %v", argv)
	}
}

func TestBuildPTYArgv_OmitsSessionIDWhenEmpty(t *testing.T) {
	// Resume without fork: caller passes empty sessionID so --session-id is
	// omitted (claude rejects --session-id alongside --resume unless forking).
	opts := &AgentOptions{Resume: "old-session"}
	argv := buildPTYArgv("/bin/claude", "", "{}", opts, "p")
	if containsArg(argv, "--session-id") {
		t.Fatalf("--session-id must be omitted when sessionID is empty, got %v", argv)
	}
	if !hasFlagPair(argv, "--resume", "old-session") {
		t.Fatalf("expected --resume old-session, got %v", argv)
	}
	// argv[0] must be the binary, argv[1] must be a flag (not a dangling id).
	if argv[1] != "--dangerously-skip-permissions" {
		t.Fatalf("expected first flag to be --dangerously-skip-permissions, got %v", argv)
	}
}

func TestBuildPTYArgv_ForkSession(t *testing.T) {
	// Resume + fork: caller owns a fresh sessionID and passes it; both
	// --resume and --fork-session must be present.
	opts := &AgentOptions{Resume: "old", ForkSession: true}
	argv := buildPTYArgv("/bin/claude", "new-uuid", "{}", opts, "p")
	if !hasFlagPair(argv, "--session-id", "new-uuid") {
		t.Fatalf("expected --session-id new-uuid, got %v", argv)
	}
	if !hasFlagPair(argv, "--resume", "old") {
		t.Fatalf("expected --resume old, got %v", argv)
	}
	if !containsArg(argv, "--fork-session") {
		t.Fatalf("expected --fork-session, got %v", argv)
	}
}

func TestBuildPTYArgv_ExtraArgsNormalized(t *testing.T) {
	v := "value"
	opts := &AgentOptions{
		ExtraArgs: map[string]*string{
			"flag-with-value":      &v,
			"--flag-already-dashed": nil,
		},
	}
	argv := buildPTYArgv("/bin/claude", "sid", "{}", opts, "p")
	// extraargs ordering is map iteration order so just check both forms exist.
	if !hasFlagPair(argv, "--flag-with-value", "value") {
		t.Fatalf("missing --flag-with-value value pair: %v", argv)
	}
	if !containsArg(argv, "--flag-already-dashed") {
		t.Fatalf("missing --flag-already-dashed: %v", argv)
	}
	// And the boolean flag should NOT be followed by a value next to it.
	for i, a := range argv {
		if a == "--flag-already-dashed" && i+1 < len(argv) && argv[i+1] == "value" {
			t.Fatalf("--flag-already-dashed should not be followed by a value, got %v", argv)
		}
	}
}

func TestWarnHelper(t *testing.T) {
	// Silent when Stderr is nil.
	warn(nil, "should not panic")
	warn(&AgentOptions{}, "also silent")

	// Records when Stderr is set.
	var lines []string
	opts := &AgentOptions{Stderr: func(s string) { lines = append(lines, s) }}
	warn(opts, "first")
	warn(opts, "second")
	if !reflect.DeepEqual(lines, []string{"first", "second"}) {
		t.Fatalf("warn did not forward to Stderr correctly: %v", lines)
	}
}

func TestWarnIgnoredOptions_FiresOnce(t *testing.T) {
	var lines []string
	stderr := func(s string) { lines = append(lines, s) }
	opts := &AgentOptions{
		Stderr:         stderr,
		MaxTurns:       3,
		PermissionMode: "auto",
	}
	warnIgnoredOptions(opts)
	// Expect one line per set option.
	if len(lines) != 2 {
		t.Fatalf("expected 2 warnings, got %d: %v", len(lines), lines)
	}
}

// --- helpers ---

func containsArg(argv []string, want string) bool {
	for _, a := range argv {
		if a == want {
			return true
		}
	}
	return false
}

func hasFlagPair(argv []string, flag, value string) bool {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == flag && argv[i+1] == value {
			return true
		}
	}
	return false
}
