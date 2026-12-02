package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func decodeToolResult(t *testing.T, decoder *json.Decoder) (toolsResult, bool) {
	t.Helper()
	var reply struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if err := decoder.Decode(&reply); err != nil || len(reply.Result.Content) != 1 {
		t.Fatalf("invalid tool response: %v", err)
	}
	var result toolsResult
	if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), &result); err != nil {
		t.Fatalf("invalid tool result: %v", err)
	}
	return result, reply.Result.IsError
}

func TestOperationMCPRejectsUnverifiedHostBeforeReading(t *testing.T) {
	message := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nearic_confirm_bind","_meta":{"threadId":"00000000-0000-4000-8000-000000000001"}}}`
	for name, verify := range map[string]func(io.Reader, io.Writer) error{
		"missing": nil,
		"denied":  func(io.Reader, io.Writer) error { return errUnverified },
	} {
		t.Run(name, func(t *testing.T) {
			input := strings.NewReader(message)
			var output bytes.Buffer
			execute := func(context.Context, verifiedOperation) toolsResult {
				t.Fatal("operation reached the executor from an unverified host")
				return toolsResult{}
			}
			err := serveOperations(context.Background(), input, &output, "fixture", verify, execute)
			if !errors.Is(err, errUnverified) || input.Len() != len(message) || output.Len() != 0 {
				t.Fatalf("unverified channel was handled, error=%v", err)
			}
		})
	}
}

func TestStatusWriteFailureClosesStdioWithInputStillOpen(t *testing.T) {
	input, feeder := io.Pipe()
	defer feeder.Close()
	defer input.Close()
	reader, output := io.Pipe()
	defer output.Close()
	writeErr := errors.New("output disconnected")
	reader.CloseWithError(writeErr)
	done := make(chan error, 1)
	go func() {
		done <- serve(context.Background(), input, output, "test", nil,
			func(context.Context, rpcRequest) toolsResult { return toolsResult{Outcome: "ok"} })
	}()
	const statusRequest = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nearic_status"}}` + "\n"
	if _, err := io.WriteString(feeder, statusRequest); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, writeErr) {
			t.Fatalf("want response writer error, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stdio still waiting for input after the response writer failed")
	}
}

func TestDesktopProbeReportsHostMetadataWithoutAuthorizing(t *testing.T) {
	const thread = "00000000-0000-4000-8000-000000000001"
	const challenge = "01000000000000000000000000000000"
	const meta = `,"_meta":{"threadId":"` + thread + `"}`
	calls := `{"jsonrpc":"2.0","id":0,"method":"tools/list"}
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nearic_check_context","arguments":{"challenge":"` + challenge + `"}` + meta + `}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"nearic_check_context","arguments":{"threadId":"` + thread + `"}}}
`
	for _, name := range []string{prepare, confirm, cancel, status} {
		calls += `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"` + name + `"` + meta + `}}` + "\n"
	}
	var output bytes.Buffer
	if err := ServeDesktopProbe(context.Background(), strings.NewReader(calls), &output, "fixture"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), thread) {
		t.Fatal("the diagnostic disclosed the raw conversation ID")
	}
	decoder := json.NewDecoder(&output)
	var list struct{ Result struct{ Tools []tool } }
	if err := decoder.Decode(&list); err != nil || len(list.Result.Tools) != 1 || list.Result.Tools[0].Name != probe {
		t.Fatalf("Desktop advertised a tool outside the diagnostic: %+v (%v)", list, err)
	}
	digest := sha256.Sum256([]byte(challenge + ":" + thread))
	for index := 0; index < 6; index++ {
		result, isError := decodeToolResult(t, decoder)
		if !isError || result.Outcome != "context_unverified" {
			t.Fatalf("unexpected probe result: %+v", result)
		}
		if index == 0 && result.ContextDigest != hex.EncodeToString(digest[:]) || index != 0 && result.ContextDigest != "" {
			t.Fatalf("unexpected context fingerprint on call %d", index+1)
		}
	}
}
