package claude

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// claudeExecutableCandidates lists install locations used by the native installer,
// Homebrew, npm and the legacy local install, in that order of preference.
func claudeExecutableCandidates(home string) []string {
	var out []string
	if home != "" {
		out = append(out,
			filepath.Join(home, ".local", "bin", "claude"),
			filepath.Join(home, ".claude", "local", "claude"),
		)
	}
	out = append(out, "/opt/homebrew/bin/claude", "/usr/local/bin/claude")
	if home != "" {
		out = append(out, filepath.Join(home, ".npm-global", "bin", "claude"))
	}
	return append(out, "/usr/bin/claude")
}

func executableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

// ResolveClaudeExecutable finds Claude Code for daemons whose PATH lacks the user's
// shell additions: an explicit NEARIC_CLAUDE_EXE wins, then PATH, then known locations.
func ResolveClaudeExecutable(explicit string) string {
	if v := strings.TrimSpace(explicit); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("NEARIC_CLAUDE_EXE")); v != "" {
		return v
	}
	if path, err := exec.LookPath("claude"); err == nil {
		return path
	}
	home, _ := os.UserHomeDir()
	for _, candidate := range claudeExecutableCandidates(home) {
		if executableFile(candidate) {
			return candidate
		}
	}
	return "claude"
}

// claudeChildEnv extends PATH with the executable's directory and the usual user
// locations so an npm-installed `claude` still finds `node` under launchd/systemd.
func claudeChildEnv(claudeBin string) []string {
	env := os.Environ()
	home, _ := os.UserHomeDir()
	extra := []string{}
	if filepath.IsAbs(claudeBin) {
		extra = append(extra, filepath.Dir(claudeBin))
	}
	if home != "" {
		extra = append(extra, filepath.Join(home, ".local", "bin"))
	}
	extra = append(extra, "/opt/homebrew/bin", "/usr/local/bin")
	current := os.Getenv("PATH")
	have := make(map[string]bool)
	for _, p := range filepath.SplitList(current) {
		have[p] = true
	}
	var add []string
	for _, p := range extra {
		if !have[p] {
			have[p] = true
			add = append(add, p)
		}
	}
	if len(add) == 0 {
		return env
	}
	merged := current
	for _, p := range add {
		if merged == "" {
			merged = p
		} else {
			merged += string(os.PathListSeparator) + p
		}
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "PATH=") {
			out = append(out, kv)
		}
	}
	return append(out, "PATH="+merged)
}
