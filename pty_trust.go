package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ensureTrustedCwd marks absCwd as a trusted project in ~/.claude.json so
// that the interactive `claude` TUI does not stop at its "do you trust this
// directory?" prompt on first run. Without this, a fresh working directory
// (e.g. t.TempDir() in tests, or any first-time automation directory) would
// block forever waiting for the user to press Enter.
//
// This is consistent with the PTY backend's overall "fully open permissions"
// posture (we always pass --dangerously-skip-permissions). It is a global
// side effect on the user's claude config; callers who do not want this
// must avoid using the PTY backend in fresh directories.
//
// Safe under concurrent invocation via flock on the config file. The write
// is atomic via tmp-file + rename. If the config file does not yet exist
// (fresh claude install), this is a no-op — claude itself will create it on
// first run and the trust prompt will fire then; we cannot pre-trust without
// also fabricating a partial config that might confuse claude's own setup.
func ensureTrustedCwd(absCwd string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("user home: %w", err)
	}
	cfgPath := filepath.Join(home, ".claude.json")

	// If config doesn't exist, this is a fresh install — caller will have
	// to interact with claude once to bootstrap. Don't fabricate one.
	if _, err := os.Stat(cfgPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}

	// Acquire exclusive lock on the config file for the whole RMW window.
	lockFile, err := os.OpenFile(cfgPath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", cfgPath, err)
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("flock %s: %w", cfgPath, err)
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", cfgPath, err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return fmt.Errorf("parse %s: %w", cfgPath, err)
	}
	if cfg == nil {
		cfg = map[string]any{}
	}

	projects, _ := cfg["projects"].(map[string]any)
	if projects == nil {
		projects = map[string]any{}
	}
	entry, _ := projects[absCwd].(map[string]any)
	if entry == nil {
		entry = map[string]any{}
	}

	// Already trusted — no-op write.
	if v, ok := entry["hasTrustDialogAccepted"].(bool); ok && v {
		return nil
	}
	entry["hasTrustDialogAccepted"] = true
	projects[absCwd] = entry
	cfg["projects"] = projects

	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	// Atomic write: tmp file in same dir + rename.
	tmp := cfgPath + ".sdkgo.tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return fmt.Errorf("write tmp: %w", err)
	}
	if err := os.Rename(tmp, cfgPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}
