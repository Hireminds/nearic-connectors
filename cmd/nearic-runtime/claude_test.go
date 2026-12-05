package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestClaudeCommandAddress(t *testing.T) {
	clearAddress(t)
	home := t.TempDir()
	profile := filepath.Join(home, ".claude")
	if err := os.Mkdir(profile, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	const first = "10000000-1111-4111-8111-111111111111"
	const second = "20000000-1111-4111-8111-111111111111"
	for _, session := range []string{first, second, first} {
		t.Setenv("CLAUDE_CODE_SESSION_ID", session)
		req, err := commandRequest([]string{"continue", "--request-id", first, "--device", second})
		canonical, _ := filepath.EvalSymlinks(profile)
		if err != nil || req.Platform != "claude" || req.Profile != canonical || req.Conversation != session ||
			req.Action != "continue" || req.RequestID != first || req.DeviceID != second {
			t.Fatalf("wrong route or action: %+v %v", req, err)
		}
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	req, err := commandRequest([]string{"connect"})
	if err != nil || req.Profile == "" || req.Profile == profile {
		t.Fatal("distinct profile lost")
	}
	for _, args := range [][]string{{"ping", "--session", second}, {"connect", "--device"}, {"continue", "--request-id", first, "--request-id", second}} {
		if _, err := commandRequest(args); err == nil {
			t.Fatal("accepted unexpected arguments")
		}
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	req, err = commandRequest([]string{"ping"})
	if err != nil || req.Conversation != "" {
		t.Fatal("missing session must fail closed")
	}
}
