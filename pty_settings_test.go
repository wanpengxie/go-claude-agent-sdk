package claude

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildPTYSettings(t *testing.T) {
	samplePath, err := filepath.Abs("testdata/settings/sample.json")
	if err != nil {
		t.Fatalf("resolve sample.json path: %v", err)
	}

	tests := []struct {
		name    string
		opts    *AgentOptions
		want    string
		wantErr bool
		errSub  string
	}{
		{
			name: "empty options",
			opts: &AgentOptions{},
			want: `{"permissions":{"deny":["AskUserQuestion","ExitPlanMode"]}}`,
		},
		{
			name: "nil options",
			opts: nil,
			want: `{"permissions":{"deny":["AskUserQuestion","ExitPlanMode"]}}`,
		},
		{
			name: "only disallowed tools",
			opts: &AgentOptions{DisallowedTools: []string{"Bash"}},
			want: `{"permissions":{"deny":["Bash","AskUserQuestion","ExitPlanMode"]}}`,
		},
		{
			name: "disallowed tools order preserved",
			opts: &AgentOptions{DisallowedTools: []string{"Write", "Edit", "Bash"}},
			want: `{"permissions":{"deny":["Write","Edit","Bash","AskUserQuestion","ExitPlanMode"]}}`,
		},
		{
			name: "user settings with deny and hooks",
			opts: &AgentOptions{
				Settings:        `{"permissions":{"deny":["Foo"]},"hooks":{"X":[]}}`,
				DisallowedTools: []string{"Bar"},
			},
			want: `{"hooks":{"X":[]},"permissions":{"deny":["Foo","Bar","AskUserQuestion","ExitPlanMode"]}}`,
		},
		{
			name: "user already contains forced name",
			opts: &AgentOptions{
				Settings: `{"permissions":{"deny":["AskUserQuestion","MyTool"]}}`,
			},
			want: `{"permissions":{"deny":["AskUserQuestion","MyTool","ExitPlanMode"]}}`,
		},
		{
			name: "user has permissions object without deny",
			opts: &AgentOptions{
				Settings: `{"permissions":{"allow":["Read"]}}`,
			},
			want: `{"permissions":{"allow":["Read"],"deny":["AskUserQuestion","ExitPlanMode"]}}`,
		},
		{
			name: "preserve unrelated top-level keys",
			opts: &AgentOptions{
				Settings: `{"env":{"FOO":"bar"},"model":"sonnet"}`,
			},
			want: `{"env":{"FOO":"bar"},"model":"sonnet","permissions":{"deny":["AskUserQuestion","ExitPlanMode"]}}`,
		},
		{
			name: "settings from file fixture",
			opts: &AgentOptions{Settings: samplePath},
			want: `{"hooks":{"Stop":[]},"model":"claude-sonnet-4-5","permissions":{"deny":["FromFile","AskUserQuestion","ExitPlanMode"]}}`,
		},
		{
			name: "settings from file fixture with disallowed tools",
			opts: &AgentOptions{
				Settings:        samplePath,
				DisallowedTools: []string{"Bash", "FromFile"}, // FromFile dedup'd
			},
			want: `{"hooks":{"Stop":[]},"model":"claude-sonnet-4-5","permissions":{"deny":["FromFile","Bash","AskUserQuestion","ExitPlanMode"]}}`,
		},
		{
			name:    "settings path with .json suffix that does not exist",
			opts:    &AgentOptions{Settings: "testdata/settings/does-not-exist.json"},
			wantErr: true,
			errSub:  "does-not-exist.json",
		},
		{
			name:    "invalid JSON literal",
			opts:    &AgentOptions{Settings: `{not-valid`},
			wantErr: true,
			errSub:  "parse settings JSON",
		},
		{
			name:    "JSON top-level is array",
			opts:    &AgentOptions{Settings: `["a","b"]`},
			wantErr: true,
			errSub:  "must be an object",
		},
		{
			name:    "JSON top-level is null",
			opts:    &AgentOptions{Settings: `null`},
			wantErr: true,
			errSub:  "must be an object",
		},
		{
			name:    "permissions.deny is non-array",
			opts:    &AgentOptions{Settings: `{"permissions":{"deny":"Bash"}}`},
			wantErr: true,
			errSub:  "permissions.deny",
		},
		{
			name:    "permissions.deny array contains non-string",
			opts:    &AgentOptions{Settings: `{"permissions":{"deny":["Bash",42]}}`},
			wantErr: true,
			errSub:  "permissions.deny[1]",
		},
		{
			name:    "permissions is non-object",
			opts:    &AgentOptions{Settings: `{"permissions":"oops"}`},
			wantErr: true,
			errSub:  "permissions field must be an object",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got, err := buildPTYSettings(tc.opts)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil; output=%q", got)
				}
				if tc.errSub != "" && !strings.Contains(err.Error(), tc.errSub) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.errSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("mismatch:\n got:  %s\n want: %s", got, tc.want)
			}
		})
	}
}

func TestBuildPTYSettings_CompactNoTrailingNewline(t *testing.T) {
	got, err := buildPTYSettings(&AgentOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.ContainsAny(got, "\n\t") {
		t.Fatalf("output contains whitespace: %q", got)
	}
	if strings.HasSuffix(got, "\n") {
		t.Fatalf("output has trailing newline: %q", got)
	}
	// Trivial sanity: starts with `{` and ends with `}`.
	if !strings.HasPrefix(got, "{") || !strings.HasSuffix(got, "}") {
		t.Fatalf("output is not a JSON object: %q", got)
	}
}
