//go:build linux || darwin

package codex

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestChannelKeyScopeAndResume(t *testing.T) {
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
	other := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize))
	id := channelKey(key, "alpha", "chat-A")
	if !threadID.MatchString(id) || id != channelKey(key, "alpha", "chat-A") || id == channelKey(key, "alpha", "chat-B") ||
		id == channelKey(key, "beta", "chat-A") || id == channelKey(key, "", "chat-A") || id == channelKey(other, "alpha", "chat-A") {
		t.Fatal("the conversation key must survive restart and separate conversations, namespaces and installations")
	}
}

func TestSharedCodexAndDedicatedHostChannels(t *testing.T) {
	const a = "00000000-0000-4000-8000-000000000001"
	const b = "00000000-0000-4000-8000-000000000002"
	const box = "00000000-0000-4000-8000-000000000003"
	for _, dedicated := range []bool{false, true} {
		var calls, out bytes.Buffer
		for i, tc := range []struct{ meta, args string }{
			{a, "{}"}, {b, "{}"}, {a, `{"deviceId":"` + box + `"}`}, {a, `{"threadId":"` + a + `"}`},
			{a, `{"channelKey":"` + a + `"}`}, {"", "{}"},
		} {
			fmt.Fprintf(&calls, `{"id":%d,"method":"tools/call","params":{"name":"nearic_use","arguments":%s,"_meta":{"threadId":%q}}}`+"\n", i, tc.args, tc.meta)
		}
		var ids []string
		execute := func(_ context.Context, op verifiedOperation) toolsResult {
			ids = append(ids, op.thread)
			if (op.namespace == "workspace") != dedicated || op.name != use {
				t.Fatal("wrong host context")
			}
			return toolsResult{Outcome: "no_devices"}
		}
		var err error
		if dedicated {
			err = serveSessionChannel(context.Background(), &calls, &out, "test", "workspace", a, execute)
		} else {
			err = serveOperations(context.Background(), &calls, &out, "test", func(_ io.Reader, _ io.Writer) error { return nil }, execute)
		}
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"no_devices", "no_devices", "no_devices", "invalid_arguments", "invalid_arguments", "context_unverified"}
		wantIDs := []string{a, b, a}
		if dedicated {
			want[1] = "context_unverified"
			want[5] = "no_devices"
			wantIDs = []string{a, a, a}
		}
		if strings.Join(ids, "/") != strings.Join(wantIDs, "/") {
			t.Fatalf("conversation sequence %v", ids)
		}
		d := json.NewDecoder(&out)
		for _, outcome := range want {
			result, failure := decodeToolResult(t, d)
			if result.Outcome != outcome || failure != (outcome != "no_devices") {
				t.Fatalf("got %s, error %t; want %s", result.Outcome, failure, outcome)
			}
		}
	}
}
