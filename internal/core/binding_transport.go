package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type BindingStep uint8

const (
	BindingPrepare BindingStep = iota + 1
	BindingConfirm
	BindingReadResult
	BindingCancel
)

type BindingOutcome string

const (
	BindingOK                    BindingOutcome = "ok"
	BindingPending               BindingOutcome = "pending"
	BindingConflict              BindingOutcome = "binding_conflict"
	BindingConfirmationCancelled BindingOutcome = "confirmation_cancelled"
	BindingConfirmationExpired   BindingOutcome = "confirmation_expired"
	BindingAccessDenied          BindingOutcome = "access_denied"
	BindingAccessRevoked         BindingOutcome = "access_revoked"
	BindingContextUnverified     BindingOutcome = "context_unverified"
	BindingRequestConflict       BindingOutcome = "request_conflict"
	BindingRequestNotFound       BindingOutcome = "request_not_found"
)

type BindingRequest struct {
	Step      BindingStep
	RequestID string
	IntentID  string
	Source    BindingSource
	Selection BindingSelection
}

// Payload encodes the binding operation for the adapter to sign.
func (request BindingRequest) Payload() ([]byte, error) {
	type operationPayload struct {
		Operation string        `json:"operation"`
		RequestID string        `json:"requestId"`
		DeviceID  string        `json:"deviceId,omitempty"`
		IntentID  string        `json:"intentId,omitempty"`
		Source    BindingSource `json:"context"`
	}
	payload := operationPayload{
		RequestID: request.RequestID,
		Source:    request.Source,
	}
	switch request.Step {
	case BindingPrepare:
		payload.Operation, payload.DeviceID = "prepare_bind", request.Selection.DeviceID
	case BindingConfirm:
		payload.Operation, payload.IntentID = "bind", request.IntentID
	case BindingReadResult:
		payload.Operation, payload.IntentID = "read_bind_result", request.IntentID
		return json.Marshal(payload)
	case BindingCancel:
		payload.Operation, payload.IntentID = "cancel_bind", request.IntentID
		return json.Marshal(payload)
	default:
		return nil, ErrInvalidBindingRequest
	}
	// Preparation and confirmation require an explicit null for the first binding.
	precondition := struct {
		operationPayload
		ExpectedBindingID *string `json:"expectedBindingId"`
	}{operationPayload: payload}
	if request.Selection.ExpectedBindingID != "" {
		precondition.ExpectedBindingID = &request.Selection.ExpectedBindingID
	}
	return json.Marshal(precondition)
}

// BindingGeneration describes the active generation. An empty ID indicates
// the BOX has no active binding.
type BindingGeneration struct {
	ID string
}

type BindingResult struct {
	RequestID    string         `json:"requestId"`
	Outcome      BindingOutcome `json:"outcome"`
	DeviceID     string         `json:"deviceId"`
	BindingID    string         `json:"bindingId"`
	ConfirmedAt  time.Time      `json:"confirmedAt"`
	RetryUntil   time.Time      `json:"retryUntil"`
	RetryAfterMS uint64         `json:"retryAfterMs"`
	// CurrentBinding describes the active generation separately from BindingID,
	// which describes the original confirmation. Nil means it was not supplied.
	CurrentBinding *BindingGeneration `json:"-"`
}

type BindingReply struct {
	BindingResult
	IntentID  string         `json:"intentId"`
	ExpiresAt time.Time      `json:"expiresAt"`
	Source    *BindingSource `json:"context"`
}

// BindingRequestFactory is implemented by the trusted caller. It chooses the
// configured endpoint and signs the request for the supplied source.
type BindingRequestFactory func(context.Context, BindingRequest) (*http.Request, error)

type BindingClient struct {
	client  *http.Client
	prepare BindingRequestFactory
}

func NewBindingClient(client *http.Client, prepare BindingRequestFactory) *BindingClient {
	return &BindingClient{client: newConnectorHTTPClient(client), prepare: prepare}
}

func (client *BindingClient) exchange(ctx context.Context, request BindingRequest) (BindingReply, error) {
	if client == nil || client.client == nil || client.prepare == nil {
		return BindingReply{}, ErrInvalidBindingRequest
	}
	if cause := context.Cause(ctx); cause != nil {
		return BindingReply{}, cause
	}
	signed, err := client.prepare(ctx, request)
	if err != nil {
		return BindingReply{}, err
	}
	if signed == nil || signed.Method != http.MethodPost || !validHTTPSURL(signed.URL) {
		return BindingReply{}, ErrInvalidBindingRequest
	}

	response, err := client.client.Do(signed.WithContext(ctx))
	if response != nil {
		defer response.Body.Close()
	}
	if cause := context.Cause(ctx); cause != nil {
		return BindingReply{}, cause
	}
	if err != nil {
		return BindingReply{}, fmt.Errorf("send Nearic binding request: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 && response.StatusCode < 400 {
		return BindingReply{}, fmt.Errorf("%w: unexpected HTTP %d", ErrInvalidBindingResponse, response.StatusCode)
	}
	body, err := readConnectorResponse(response.Body)
	if cause := context.Cause(ctx); cause != nil {
		return BindingReply{}, cause
	}
	if err == errConnectorResponseTooLarge {
		return BindingReply{}, fmt.Errorf("%w: response too large", ErrInvalidBindingResponse)
	}
	if err != nil {
		return BindingReply{}, fmt.Errorf("read Nearic binding response: %w", err)
	}

	reply, err := decodeBindingReply(request.Step, body)
	if err != nil {
		return BindingReply{}, fmt.Errorf("%w: malformed reply", ErrInvalidBindingResponse)
	}
	return validateBindingReply(request, response.StatusCode, reply)
}

func decodeBindingReply(step BindingStep, body []byte) (BindingReply, error) {
	var wire struct {
		BindingReply
		Original         *BindingReply   `json:"original"`
		CurrentBindingID json.RawMessage `json:"currentBindingId"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return BindingReply{}, err
	}
	if wire.Original != nil {
		if step != BindingReadResult || wire.Outcome != "" || wire.RequestID != "" {
			return BindingReply{}, ErrInvalidBindingResponse
		}
		reply := *wire.Original
		switch reply.Outcome {
		case BindingOK, BindingPending, BindingConflict, BindingConfirmationCancelled, BindingConfirmationExpired:
		default:
			return BindingReply{}, ErrInvalidBindingResponse
		}
		if len(wire.CurrentBindingID) > 0 {
			if reply.Outcome != BindingOK {
				return BindingReply{}, ErrInvalidBindingResponse
			}
			var id *string
			if err := json.Unmarshal(wire.CurrentBindingID, &id); err != nil {
				return BindingReply{}, err
			}
			reply.CurrentBinding = &BindingGeneration{}
			if id != nil {
				if strings.TrimSpace(*id) == "" {
					return BindingReply{}, ErrInvalidBindingResponse
				}
				reply.CurrentBinding.ID = *id
			}
		}
		return reply, nil
	}
	if len(wire.CurrentBindingID) > 0 {
		return BindingReply{}, ErrInvalidBindingResponse
	}
	if step == BindingReadResult {
		switch wire.Outcome {
		case BindingAccessDenied, BindingAccessRevoked, BindingContextUnverified, BindingRequestConflict, BindingRequestNotFound:
		default:
			return BindingReply{}, ErrInvalidBindingResponse
		}
	}
	return wire.BindingReply, nil
}

func validateBindingReply(request BindingRequest, statusCode int, reply BindingReply) (BindingReply, error) {
	if reply.RequestID != "" && reply.RequestID != request.RequestID ||
		reply.DeviceID != "" && reply.DeviceID != request.Selection.DeviceID ||
		reply.Source != nil && *reply.Source != request.Source ||
		request.IntentID != "" && reply.IntentID != "" && reply.IntentID != request.IntentID {
		return BindingReply{}, fmt.Errorf("%w: reply does not match the operation", ErrInvalidBindingResponse)
	}

	switch reply.Outcome {
	case BindingOK:
		if statusCode != http.StatusOK || reply.RequestID == "" || reply.DeviceID != request.Selection.DeviceID {
			return BindingReply{}, ErrInvalidBindingResponse
		}
		if request.Step == BindingPrepare {
			if strings.TrimSpace(reply.IntentID) == "" || reply.ExpiresAt.IsZero() {
				return BindingReply{}, ErrInvalidBindingResponse
			}
			break
		}
		if strings.TrimSpace(reply.BindingID) == "" || reply.BindingID == request.Selection.ExpectedBindingID ||
			reply.ConfirmedAt.IsZero() || reply.RetryUntil.IsZero() ||
			request.Step == BindingReadResult && reply.CurrentBinding == nil {
			return BindingReply{}, ErrInvalidBindingResponse
		}
	case BindingPending:
		if statusCode != http.StatusAccepted || request.Step != BindingReadResult ||
			reply.RequestID == "" || reply.RetryAfterMS == 0 {
			return BindingReply{}, ErrInvalidBindingResponse
		}
		return BindingReply{BindingResult: BindingResult{
			RequestID: request.RequestID, Outcome: reply.Outcome, RetryAfterMS: reply.RetryAfterMS,
		}}, nil
	case BindingRequestNotFound:
		if request.Step != BindingReadResult || statusCode != http.StatusNotFound {
			return BindingReply{}, ErrInvalidBindingResponse
		}
		return BindingReply{BindingResult: BindingResult{RequestID: request.RequestID, Outcome: reply.Outcome}}, nil
	case BindingAccessDenied, BindingAccessRevoked, BindingContextUnverified, BindingRequestConflict:
		if reply.RequestID == "" && (statusCode < 400 || statusCode >= 500) {
			return BindingReply{}, ErrInvalidBindingResponse
		}
		return BindingReply{BindingResult: BindingResult{RequestID: request.RequestID, Outcome: reply.Outcome}}, nil
	case BindingConflict, BindingConfirmationCancelled, BindingConfirmationExpired:
		if reply.RequestID == "" || request.Step == BindingReadResult && statusCode != http.StatusOK {
			return BindingReply{}, ErrInvalidBindingResponse
		}
		reply.BindingID = ""
		reply.ConfirmedAt = time.Time{}
	default:
		return BindingReply{}, fmt.Errorf("%w: unsupported outcome", ErrInvalidBindingResponse)
	}
	reply.RequestID = request.RequestID
	return reply, nil
}
