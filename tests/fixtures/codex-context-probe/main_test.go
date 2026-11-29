package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

func TestProbeRequiresHostMetadataAndEmptyToolArguments(t *testing.T) {
	calls := 0
	client := core.NewBindingClient(nil, func(context.Context, core.BindingRequest) (*http.Request, error) {
		calls++
		return nil, errors.New("unexpected operation")
	})
	for _, body := range []string{
		`{"params":{"name":"verify_nearic_context","arguments":{"threadId":"00000000-0000-4000-8000-000000000001"}}}`,
		`{"params":{"name":"verify_nearic_context","arguments":{"note":"extra"},"_meta":{"threadId":"00000000-0000-4000-8000-000000000001"}}}`,
		`{"params":{"name":"verify_nearic_context","arguments":{},"_meta":{"sessionId":"00000000-0000-4000-8000-000000000001"}}}`,
	} {
		var call request
		if err := json.Unmarshal([]byte(body), &call); err != nil {
			t.Fatal(err)
		}
		if result := checkContext(client, call, "diagnostic-request"); result["isError"] != true {
			t.Fatal("probe accepted a call without the required host context")
		}
	}
	if calls != 0 {
		t.Fatalf("attempted %d HTTPS operations for rejected tool calls", calls)
	}
}
