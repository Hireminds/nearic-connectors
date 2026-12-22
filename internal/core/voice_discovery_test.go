package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScanArchivedConversationsDetectsJSONLAndZstAndRespectsActivePrecedence(t *testing.T) {
	home := t.TempDir()
	codexHome := filepath.Join(home, "custom-codex")
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CODEX_THREAD_ID", "")

	archivedJSONL := "11111111-2222-4333-8444-555555555551"
	archivedZst := "11111111-2222-4333-8444-555555555552"
	unarchivedBoth := "11111111-2222-4333-8444-555555555553"
	homeArchived := "11111111-2222-4333-8444-555555555554"

	activeDir := filepath.Join(codexHome, "sessions", "2026", "12", "22")
	archivedDir := filepath.Join(codexHome, "archived_sessions")
	defaultArchivedDir := filepath.Join(home, ".codex", "archived_sessions")
	for _, dir := range []string{activeDir, archivedDir, defaultArchivedDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(filepath.Join(archivedDir, "rollout-2026-12-22T10-00-00-"+archivedJSONL+".jsonl"), "{}\n")
	writeFile(filepath.Join(archivedDir, "rollout-2026-12-22T10-01-00-"+archivedZst+".jsonl.zst"), "zstd-bytes")
	writeFile(filepath.Join(archivedDir, "rollout-2026-12-22T10-02-00-"+unarchivedBoth+".jsonl"), "{}\n")
	writeFile(filepath.Join(activeDir, "rollout-2026-12-22T10-03-00-"+unarchivedBoth+".jsonl"), "{}\n")
	writeFile(filepath.Join(defaultArchivedDir, "rollout-2026-12-22T10-04-00-"+homeArchived+".jsonl.zst"), "zstd-bytes")
	writeFile(filepath.Join(archivedDir, "notes-not-a-rollout.txt"), "ignored")

	for _, plat := range []string{"", "auto", "codex"} {
		found := ScanArchivedConversations(plat)
		got := make(map[string]LocalConversationCandidate, len(found))
		for _, c := range found {
			got[c.ConversationID] = c
		}
		if len(got) != 3 {
			t.Fatalf("platform=%q: expected 3 archived candidates, got %d (%+v)", plat, len(got), found)
		}
		for _, want := range []string{archivedJSONL, archivedZst, homeArchived} {
			cand, ok := got[want]
			if !ok || cand.Platform != "codex" {
				t.Fatalf("platform=%q: missing archived candidate %s in %+v", plat, want, got)
			}
		}
		if _, leaked := got[unarchivedBoth]; leaked {
			t.Fatalf("platform=%q: active session %s must not be reported archived", plat, unarchivedBoth)
		}
	}

	if claudeOnly := ScanArchivedConversations("claude"); len(claudeOnly) != 0 {
		t.Fatalf("expected no archived candidates for claude, got %+v", claudeOnly)
	}

	sourceKey := mcpOpaqueKey("mcp-source-v1", "grant-arch", "codex")
	ctxKey := mcpOpaqueKey("mcp-context-v1", sourceKey, archivedZst)
	sid := NewOperationID()
	matched := MatchAccountSessionsToLocal("auto", []AccountSessionHint{{
		SessionID: sid, SourceKey: sourceKey, ContextKey: ctxKey, Generation: 1,
	}}, ScanArchivedConversations("auto"))
	if len(matched) != 1 || matched[0].SessionID != sid || matched[0].ConversationID != archivedZst {
		t.Fatalf("expected MatchAccountSessionsToLocal to match archived .jsonl.zst candidate, got %+v", matched)
	}
}
