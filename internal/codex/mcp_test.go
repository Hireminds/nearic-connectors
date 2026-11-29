package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestDesktopProbeReportsHostMetadataWithoutAuthorizing(t *testing.T) {
	const thread = "00000000-0000-4000-8000-000000000001"
	const challenge = "01000000000000000000000000000000"
	calls := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nearic_check_context","arguments":{"challenge":"` + challenge + `"},"_meta":{"threadId":"` + thread + `"}}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"nearic_check_context","arguments":{"threadId":"` + thread + `"}}}
`
	var output bytes.Buffer
	if err := ServeDesktopProbe(context.Background(), strings.NewReader(calls), &output, "fixture"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), thread) {
		t.Fatal("the diagnostic disclosed the raw conversation ID")
	}
	digest := sha256.Sum256([]byte(challenge + ":" + thread))
	decoder := json.NewDecoder(&output)
	for index := 0; index < 2; index++ {
		var reply struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := decoder.Decode(&reply); err != nil || !reply.Result.IsError || len(reply.Result.Content) != 1 {
			t.Fatalf("invalid probe response: %v", err)
		}
		var result toolsResult
		if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), &result); err != nil || result.Outcome != "context_unverified" {
			t.Fatalf("unexpected probe result: %+v (%v)", result, err)
		}
		if index == 0 && result.ContextDigest != hex.EncodeToString(digest[:]) || index == 1 && result.ContextDigest != "" {
			t.Fatalf("unexpected context fingerprint on call %d", index+1)
		}
	}
}
