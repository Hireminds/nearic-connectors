package main

import (
	"os"
	"path/filepath"
	"regexp"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

var claudeSessionID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// Claude stamps each Bash invocation with the active session.
func claudeAddress(req *core.RuntimeRequest) {
	session := os.Getenv("CLAUDE_CODE_SESSION_ID")
	if !claudeSessionID.MatchString(session) {
		return
	}
	profile := os.Getenv("CLAUDE_CONFIG_DIR")
	if profile == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return
		}
		profile = filepath.Join(home, ".claude")
	}
	if !filepath.IsAbs(profile) {
		return
	}
	canonical, err := filepath.EvalSymlinks(profile)
	if err != nil {
		return
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.IsDir() {
		return
	}
	req.Platform = "claude"
	req.Profile = canonical
	req.Conversation = session
}
