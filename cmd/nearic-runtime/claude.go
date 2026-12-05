package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

var claudeSessionID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// Claude stamps each Bash invocation with the active session. A long-lived
// server started by an earlier conversation cannot supply this address.
func claudeRequest(args []string) (core.RuntimeRequest, error) {
	var req core.RuntimeRequest
	invalid := errors.New("expected connect, ping, continue or cancel with optional --device ID and --request-id ID")
	if len(args) == 0 {
		return req, invalid
	}
	switch args[0] {
	case "connect", "ping", "continue", "cancel":
		req.Action = args[0]
	default:
		return req, invalid
	}
	for args = args[1:]; len(args) > 0; args = args[2:] {
		if len(args) < 2 || args[1] == "" {
			return req, invalid
		}
		switch {
		case args[0] == "--device" && req.DeviceID == "":
			req.DeviceID = args[1]
		case args[0] == "--request-id" && req.RequestID == "":
			req.RequestID = args[1]
		default:
			return req, invalid
		}
	}
	session := os.Getenv("CLAUDE_CODE_SESSION_ID")
	if !claudeSessionID.MatchString(session) {
		return req, nil
	}
	profile := os.Getenv("CLAUDE_CONFIG_DIR")
	if profile == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return req, nil
		}
		profile = filepath.Join(home, ".claude")
	}
	if !filepath.IsAbs(profile) {
		return req, nil
	}
	canonical, err := filepath.EvalSymlinks(profile)
	if err != nil {
		return req, nil
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.IsDir() {
		return req, nil
	}
	req.Platform = "claude"
	req.Profile = canonical
	req.Conversation = session
	return req, nil
}
