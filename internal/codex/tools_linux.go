package codex

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

func (inst *installation) serveSSH(ctx context.Context, in io.Reader, out io.Writer, version string) error {
	return serve(ctx, in, out, version, []tool{
		{prepare, "Prepare a binding for the BOX explicitly selected by the owner. Supply the active binding ID when switching. Show the owner the verification link returned by Nearic.", schema([]string{"deviceId"}, "expectedBindingId")},
		{confirm, "Finalize the intent from this conversation after the user explicitly asks to continue following Nearic browser approval.", schema(nil)},
		{cancel, "Cancel the pending Nearic intent for this conversation when the owner requests cancellation.", schema(nil)},
		{status, "Ask the selected BOX for live status. Supplying a requestId reads only an earlier result for the same BOX and conversation.", schema([]string{"deviceId"}, "requestId")},
	}, inst.callTool)
}

type boundClient struct {
	*installation
	source core.BindingSource
	access grant
	key    ed25519.PrivateKey
	http   *http.Client
}

func (inst *installation) callTool(parent context.Context, call rpcRequest) toolsResult {
	thread := call.Params.Meta.ThreadID
	if !threadID.MatchString(thread) {
		return toolsResult{Outcome: "context_unverified"}
	}
	args, ok := toolArguments(call)
	if !ok {
		return toolsResult{Outcome: "invalid_arguments"}
	}
	unlock, err := inst.lock()
	if err != nil {
		return toolsResult{Outcome: "installation_busy"}
	}
	defer unlock()
	key, _, fingerprint, err := inst.identity()
	if err != nil {
		return toolsResult{Outcome: "context_unverified"}
	}
	access, ok := inst.loadGrant(fingerprint)
	if !ok {
		return toolsResult{Outcome: "authorization_required", Message: "Run nearic login in the SSH terminal."}
	}
	httpClient, err := inst.httpClient()
	if err != nil {
		return toolsResult{Outcome: "installation_unavailable"}
	}
	session := &boundClient{
		installation: inst, source: core.BindingSource{Client: "codex", InstallationID: inst.InstallationID, ThreadID: thread},
		access: access, key: key, http: httpClient,
	}
	ctx, cancelCall := context.WithTimeout(parent, 15*time.Second)
	defer cancelCall()
	switch call.Params.Name {
	case status:
		return session.status(ctx, args["deviceId"], args["requestId"])
	default:
		return session.binding(ctx, call.Params.Name, args)
	}
}

func toolArguments(call rpcRequest) (map[string]string, bool) {
	name := call.Params.Name
	switch name {
	case confirm, cancel:
		return nil, len(call.Params.Arguments) == 0
	case prepare, status:
	default:
		return nil, false
	}
	values := map[string]string{}
	for field, raw := range call.Params.Arguments {
		if field != "deviceId" && !(name == prepare && field == "expectedBindingId") && !(name == status && field == "requestId") {
			return nil, false
		}
		var value string
		if json.Unmarshal(raw, &value) != nil || !threadID.MatchString(value) {
			return nil, false
		}
		values[field] = value
	}
	return values, values["deviceId"] != ""
}

func newRequestID() string {
	var random [16]byte
	_, _ = rand.Read(random[:])
	random[6] = (random[6] & 0x0f) | 0x40
	random[8] = (random[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", random[:4], random[4:6], random[6:8], random[8:10], random[10:])
}

func (session *boundClient) request(ctx context.Context, body []byte) (*http.Request, error) {
	return session.signed(ctx, session.OperationPath, body, session.key, session.access.Token)
}

func (session *boundClient) status(ctx context.Context, deviceID, readID string) toolsResult {
	transport := core.NewStatusTransport(session.http)
	makeRequest := func(ctx context.Context, operation, id string) (*http.Request, error) {
		body, err := json.Marshal(struct {
			Operation string             `json:"operation"`
			RequestID string             `json:"requestId"`
			DeviceID  string             `json:"deviceId"`
			Source    core.BindingSource `json:"context"`
		}{operation, id, deviceID, session.source})
		if err != nil {
			return nil, err
		}
		return session.request(ctx, body)
	}
	read := func(ctx context.Context, id string) (*http.Request, error) {
		return makeRequest(ctx, "read_status_result", id)
	}

	var result core.StatusResult
	var err error
	id := readID
	if id == "" {
		id = newRequestID()
		request, buildErr := makeRequest(ctx, "get_status", id)
		if buildErr != nil {
			return toolsResult{Outcome: "installation_unavailable"}
		}
		result, err = transport.DoStatus(request, id)
		if err != nil && ctx.Err() == nil && !errors.Is(err, core.ErrInvalidStatusResponse) {
			// A lost write response never dispatches a second BOX command.
			result, err = transport.ReadStatusResult(ctx, id, read)
		}
	} else {
		result, err = transport.ReadStatusResult(ctx, id, read)
	}
	if err == nil && result.Outcome == core.StatusPending {
		result, err = transport.WaitStatus(ctx, result, read)
	}
	if err != nil {
		return toolsResult{Outcome: exchangeFailure(ctx, err), RequestID: id}
	}
	response := toolsResult{Outcome: string(result.Outcome)}
	if result.RequestID != "" && result.Outcome != core.StatusAccessRevoked && result.Outcome != core.StatusContextUnverified {
		response.RequestID = id
	}
	if result.Outcome == core.StatusOK {
		response.FirmwareVersion, response.UptimeMS = result.FirmwareVersion, &result.UptimeMS
	}
	return response
}

type intentState struct {
	GrantID   string
	PrepareID string
	ConfirmID string
	CancelID  string
	Selection core.BindingSelection
	ExpiresAt time.Time
}

func (session *boundClient) binding(ctx context.Context, action string, args map[string]string) toolsResult {
	filename := "intent-" + session.source.ThreadID + ".json"
	var state intentState
	err := session.readJSON(filename, &state)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return toolsResult{Outcome: "installation_unavailable"}
	}
	if state.GrantID != session.access.ID {
		state = intentState{}
	}
	client := core.NewBindingClient(session.http, func(ctx context.Context, operation core.BindingRequest) (*http.Request, error) {
		body, err := operation.Payload()
		if err != nil {
			return nil, err
		}
		return session.request(ctx, body)
	})

	if action == prepare {
		selection := core.BindingSelection{DeviceID: args["deviceId"], ExpectedBindingID: args["expectedBindingId"]}
		if state.PrepareID == "" || !time.Now().Before(state.ExpiresAt) {
			state = intentState{
				GrantID: session.access.ID, PrepareID: newRequestID(), ConfirmID: newRequestID(), CancelID: newRequestID(),
				Selection: selection, ExpiresAt: time.Now().Add(5 * time.Minute),
			}
			if err := session.writeJSON(filename, state); err != nil {
				return toolsResult{Outcome: "installation_unavailable"}
			}
		}
		if state.Selection != selection {
			return toolsResult{Outcome: "binding_pending", Message: "Finish or cancel the current intent before selecting a different BOX."}
		}
	}
	if state.PrepareID == "" {
		return toolsResult{Outcome: "request_not_found"}
	}

	// Prepare is idempotent under the persisted request ID. Reuse its snapshot
	// to recover the intent instead of accepting an intent ID from the agent.
	prepared, err := client.PrepareBinding(ctx, session.source, state.PrepareID, state.Selection)
	if err != nil {
		return toolsResult{Outcome: exchangeFailure(ctx, err)}
	}
	if prepared.Outcome != core.BindingOK {
		if prepared.Outcome == core.BindingConflict {
			_ = os.Remove(filepath.Join(session.dir, filename))
		}
		return toolsResult{Outcome: string(prepared.Outcome)}
	}
	if action == prepare {
		if !threadID.MatchString(prepared.Intent.ID()) || !time.Now().Before(prepared.Intent.ExpiresAt()) {
			return toolsResult{Outcome: "confirmation_expired"}
		}
		state.ExpiresAt = prepared.Intent.ExpiresAt()
		if err := session.writeJSON(filename, state); err != nil {
			return toolsResult{Outcome: "installation_unavailable"}
		}
		verify := session.Origin + strings.Replace(session.OwnerIntentPath, "{intentId}", prepared.Intent.ID(), 1)
		return toolsResult{Outcome: "confirmation_pending", Message: "Review the BOX and conversation in the Nearic owner session: " + verify + ". Return to this conversation after approving."}
	}

	var result core.BindingResult
	if action == confirm {
		// The tool asks to finalize owner approval. Only the server can verify
		// and atomically consume the separate browser action for this intent.
		var attempt core.BindingAttempt
		attempt, result, err = client.ConfirmBinding(ctx, session.source, prepared.Intent, state.ConfirmID, true)
		if err != nil && attempt.RequestID() != "" && ctx.Err() == nil {
			result, err = client.ReadBindingResult(ctx, session.source, attempt)
		}
	} else {
		result, err = client.CancelBinding(ctx, session.source, prepared.Intent, state.CancelID)
	}
	if err != nil {
		return toolsResult{Outcome: exchangeFailure(ctx, err)}
	}
	switch result.Outcome {
	case core.BindingOK, core.BindingConfirmationCancelled, core.BindingConfirmationExpired, core.BindingConflict:
		if err := os.Remove(filepath.Join(session.dir, filename)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return toolsResult{Outcome: "installation_unavailable"}
		}
	case core.BindingPending:
		return toolsResult{Outcome: "confirmation_pending", Message: "No stored confirmation yet. Check owner approval and continue in this conversation."}
	case core.BindingAccessDenied:
		return toolsResult{Outcome: "access_denied", Message: "Verify owner approval and BOX access in Nearic."}
	}
	return toolsResult{Outcome: string(result.Outcome), BindingID: result.BindingID}
}

func exchangeFailure(ctx context.Context, err error) string {
	var network net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &network) && network.Timeout()) {
		return "transport_timeout"
	}
	if ctx.Err() != nil {
		return "cancelled"
	}
	if errors.Is(err, core.ErrInvalidStatusResponse) || errors.Is(err, core.ErrInvalidBindingResponse) {
		return "invalid_service_response"
	}
	return "transport_error"
}
