package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseWrapArgs(t *testing.T) {
	for _, tc := range []struct {
		args    string
		session string
		command string
	}{
		{"aider", "", "aider"},
		{"-- aider --model x", "", "aider --model x"},
		{"--session design -- opencode", "design", "opencode"},
		{"--session design opencode --flag", "design", "opencode --flag"},
		{"bash -c --session", "", "bash -c --session"},
	} {
		session, command, err := parseWrapArgs(strings.Fields(tc.args))
		if err != nil || session != tc.session || !reflect.DeepEqual(command, strings.Fields(tc.command)) {
			t.Fatalf("%q: %q %q %v", tc.args, session, command, err)
		}
	}
	for _, args := range []string{"", "--", "--session", "--session x", "--session x --", "--unknown aider"} {
		if _, _, err := parseWrapArgs(strings.Fields(args)); err == nil {
			t.Fatalf("%q accepted", args)
		}
	}
}

func TestWrappedContextWinsOverHostAgent(t *testing.T) {
	clearAddress(t)
	const id = "10000000-1111-4111-8111-111111111111"
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CODEX_THREAD_ID", id)
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("NEARIC_CONTEXT_PROFILE", "wrap")
	t.Setenv("NEARIC_CONTEXT_ID", "wrap-chat")
	q, err := commandRequest([]string{"connect"})
	if err != nil || q.Platform != "conflict" {
		t.Fatalf("unwrapped mix must stay a conflict: %+v %v", q, err)
	}
	t.Setenv("NEARIC_WRAPPED", "1")
	q, err = commandRequest([]string{"connect"})
	if err != nil || q.Platform != "portable" || q.Profile != "wrap" || q.Conversation != "wrap-chat" {
		t.Fatalf("%+v %v", q, err)
	}
}
