package claude

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// forcedDenyTools is the built-in deny list that the PTY backend always
// unions into permissions.deny[]. These tools would otherwise block a
// non-interactive single-shot run by prompting the user.
var forcedDenyTools = []string{"AskUserQuestion", "ExitPlanMode"}

// buildPTYSettings returns the JSON string to pass to `claude --settings`.
//
// It merges:
//  1. User-supplied opts.Settings (treated as a path if it points to an
//     existing readable file ending in .json, otherwise as a raw JSON literal).
//  2. opts.DisallowedTools (folded into permissions.deny[]).
//  3. A built-in forced deny list: "AskUserQuestion", "ExitPlanMode".
//
// Merge semantics: start from user JSON object. Take its existing
// permissions.deny[] (string array) if present, then UNION with
// DisallowedTools and the forced built-in list (de-dup, stable order:
// existing-user-deny first, then DisallowedTools in input order, then any
// forced names not already present). Other fields in user JSON are preserved
// as-is.
//
// If opts is nil or opts.Settings is empty (and there are no DisallowedTools),
// start from an empty object and write {"permissions":{"deny":[...forced]}}.
//
// Output is compact JSON (no extra whitespace) with sorted top-level keys
// (encoding/json sorts map keys by default).
func buildPTYSettings(opts *AgentOptions) (string, error) {
	var (
		settingsRaw     string
		disallowedTools []string
	)
	if opts != nil {
		settingsRaw = opts.Settings
		disallowedTools = opts.DisallowedTools
	}

	root, err := loadUserSettings(settingsRaw)
	if err != nil {
		return "", err
	}

	// Extract existing permissions object (if any) preserving its other fields.
	var permsMap map[string]any
	if existing, ok := root["permissions"]; ok {
		obj, ok := existing.(map[string]any)
		if !ok {
			return "", fmt.Errorf("buildPTYSettings: permissions field must be an object, got %T", existing)
		}
		permsMap = obj
	} else {
		permsMap = map[string]any{}
	}

	// Extract existing deny list (must be []string-shaped if present).
	var userDeny []string
	if existing, ok := permsMap["deny"]; ok {
		arr, ok := existing.([]any)
		if !ok {
			return "", fmt.Errorf("buildPTYSettings: permissions.deny must be a JSON array, got %T", existing)
		}
		userDeny = make([]string, 0, len(arr))
		for i, v := range arr {
			s, ok := v.(string)
			if !ok {
				return "", fmt.Errorf("buildPTYSettings: permissions.deny[%d] must be a string, got %T", i, v)
			}
			userDeny = append(userDeny, s)
		}
	}

	merged := mergeDeny(userDeny, disallowedTools, forcedDenyTools)
	// Convert back to []any so json.Marshal preserves the order.
	denyAny := make([]any, len(merged))
	for i, s := range merged {
		denyAny[i] = s
	}
	permsMap["deny"] = denyAny
	root["permissions"] = permsMap

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(root); err != nil {
		return "", fmt.Errorf("buildPTYSettings: marshal: %w", err)
	}
	// json.Encoder appends a trailing newline; strip it for the compact form.
	out := strings.TrimRight(buf.String(), "\n")
	return out, nil
}

// loadUserSettings interprets the user-supplied Settings string. Empty input
// yields an empty object. A string ending in ".json" is treated as a path:
// if the file exists it is parsed; if it does not exist that is an error.
// Otherwise the string is parsed as a JSON literal. The top level must be
// a JSON object.
func loadUserSettings(raw string) (map[string]any, error) {
	if raw == "" {
		return map[string]any{}, nil
	}

	var data []byte
	if strings.HasSuffix(raw, ".json") {
		// Treat as a path. Even if it looks superficially like JSON, the
		// .json suffix is the user's signal that they meant a file.
		b, err := os.ReadFile(raw)
		if err != nil {
			return nil, fmt.Errorf("buildPTYSettings: settings path %q: %w", raw, err)
		}
		data = b
	} else {
		data = []byte(raw)
	}

	// Probe for top-level type before decoding into map; json.Unmarshal into
	// a map will simply fail with a generic error for arrays/scalars.
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("buildPTYSettings: settings JSON is empty")
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("buildPTYSettings: settings JSON top level must be an object")
	}

	var root map[string]any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("buildPTYSettings: parse settings JSON: %w", err)
	}
	if root == nil {
		// `null` decoded into a map; treat as object error for explicitness.
		return nil, fmt.Errorf("buildPTYSettings: settings JSON top level must be an object")
	}
	return root, nil
}

// mergeDeny preserves the order of `existing`, then appends entries from
// `disallowed` not already present, then `forced` entries not already present.
func mergeDeny(existing, disallowed, forced []string) []string {
	seen := make(map[string]struct{}, len(existing)+len(disallowed)+len(forced))
	out := make([]string, 0, len(existing)+len(disallowed)+len(forced))

	add := func(s string) {
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}

	for _, s := range existing {
		add(s)
	}
	for _, s := range disallowed {
		add(s)
	}
	for _, s := range forced {
		add(s)
	}
	return out
}
