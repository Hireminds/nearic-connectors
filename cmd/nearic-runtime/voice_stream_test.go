package main

import (
	"testing"
)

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
