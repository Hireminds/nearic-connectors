package guidance

import (
	"strings"
	"testing"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

func TestNoReconnectAdviceForSavedWork(t *testing.T) {
	for _, tc := range []struct{ action, requested, returned string }{
		{"continue", "", ""}, {"ping", "previous", ""}, {"ping", "", "previous"},
	} {
		q := core.RuntimeRequest{Action: tc.action, RequestID: tc.requested}
		r := core.RuntimeResult{"outcome": "connect_required"}
		if tc.returned != "" {
			r["requestId"] = tc.returned
		}
		if Native(q, r)["message"] != nil {
			t.Fatal(tc, r)
		}
	}
}

func TestProfileFailureDoesNotInviteLogin(t *testing.T) {
	r := Native(core.RuntimeRequest{Action: "ping"}, core.RuntimeResult{"outcome": "installation_unavailable"})
	message, _ := r["message"].(string)
	if !strings.Contains(message, "unknown") || strings.Contains(message, "nearic_use") {
		t.Fatal(r)
	}
}
