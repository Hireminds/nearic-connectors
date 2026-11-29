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
)

type BindingRequest struct {
	Step      BindingStep
	RequestID string
	IntentID  string
	Source    BindingSource
	Selection BindingSelection
}

// Payload encodes the prepare_bind and bind fields for the adapter to sign.
// The adapter provides the wire mapping for result reads and cancellations.
func (request BindingRequest) Payload() ([]byte, error) {
	payload := struct {
		Operation         string        `json:"operation"`
		RequestID         string        `json:"requestId"`
		DeviceID          string        `json:"deviceId,omitempty"`
		IntentID          string        `json:"intentId,omitempty"`
		ExpectedBindingID *string       `json:"expectedBindingId"`
		Source            BindingSource `json:"context"`
	}{
		RequestID: request.RequestID,
		Source:    request.Source,
	}
	if request.Selection.ExpectedBindingID != "" {
		payload.ExpectedBindingID = &request.Selection.ExpectedBindingID
	}
	switch request.Step {
	case BindingPrepare:
		payload.Operation, payload.DeviceID = "prepare_bind", request.Selection.DeviceID
	case BindingConfirm:
		payload.Operation, payload.IntentID = "bind", request.IntentID
	default:
		return nil, ErrInvalidBindingRequest
	}
	return json.Marshal(payload)
}

// BindingGeneration describes the active generation. An empty ID indicates
// the BOX has no active binding.
type BindingGeneration struct {
	ID string
}

type BindingResult struct {
	RequestID   string         `json:"requestId"`
	Outcome     BindingOutcome `json:"outcome"`
	DeviceID    string         `json:"deviceId"`
	BindingID   string         `json:"bindingId"`
	ConfirmedAt time.Time      `json:"confirmedAt"`
	RetryUntil  time.Time      `json:"retryUntil"`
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

// SignedBindingExchange contains a freshly signed request. Decode is supplied
// for reading and cancelling while their wire representation is open.
type SignedBindingExchange struct {
	Request *http.Request
	Decode  func(statusCode int, body []byte) (BindingReply, error)
}

// BindingRequestFactory is implemented by the trusted caller. It chooses the
// configured endpoint and signs the request for the supplied source.
type BindingRequestFactory func(context.Context, BindingRequest) (SignedBindingExchange, error)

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
	exchange, err := client.prepare(ctx, request)
	if err != nil {
		return BindingReply{}, err
	}
	if exchange.Request == nil || !validHTTPSURL(exchange.Request.URL) {
		return BindingReply{}, ErrInvalidBindingRequest
	}
	if request.Step == BindingPrepare || request.Step == BindingConfirm {
		if exchange.Request.Method != http.MethodPost {
			return BindingReply{}, ErrInvalidBindingRequest
		}
	} else if exchange.Decode == nil {
		return BindingReply{}, ErrInvalidBindingRequest
	}

	response, err := client.client.Do(exchange.Request.WithContext(ctx))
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

	var reply BindingReply
	if exchange.Decode != nil {
		reply, err = exchange.Decode(response.StatusCode, body)
	} else {
		err = json.Unmarshal(body, &reply)
	}
	if err != nil {
		return BindingReply{}, fmt.Errorf("%w: malformed reply", ErrInvalidBindingResponse)
	}
	return validateBindingReply(request, response.StatusCode, reply)
}

func validateBindingReply(request BindingRequest, statusCode int, reply BindingReply) (BindingReply, error) {
	if reply.Outcome == "" && request.Step == BindingPrepare && statusCode < 300 && reply.IntentID != "" {
		reply.Outcome = BindingOK
	}
	if reply.RequestID != "" && reply.RequestID != request.RequestID ||
		reply.DeviceID != "" && reply.DeviceID != request.Selection.DeviceID ||
		reply.Source != nil && *reply.Source != request.Source ||
		request.IntentID != "" && reply.IntentID != "" && reply.IntentID != request.IntentID {
		return BindingReply{}, fmt.Errorf("%w: reply does not match the operation", ErrInvalidBindingResponse)
	}

	switch reply.Outcome {
	case BindingOK:
		if statusCode >= 300 || reply.DeviceID != request.Selection.DeviceID {
			return BindingReply{}, ErrInvalidBindingResponse
		}
		if request.Step == BindingPrepare {
			if strings.TrimSpace(reply.IntentID) == "" || reply.ExpiresAt.IsZero() {
				return BindingReply{}, ErrInvalidBindingResponse
			}
			break
		}
		if reply.RequestID == "" || strings.TrimSpace(reply.BindingID) == "" ||
			reply.BindingID == request.Selection.ExpectedBindingID || reply.ConfirmedAt.IsZero() ||
			request.Step == BindingReadResult && reply.CurrentBinding == nil {
			return BindingReply{}, ErrInvalidBindingResponse
		}
	case BindingPending:
		if statusCode >= 300 || request.Step != BindingReadResult || reply.RequestID == "" {
			return BindingReply{}, ErrInvalidBindingResponse
		}
		return BindingReply{BindingResult: BindingResult{RequestID: request.RequestID, Outcome: reply.Outcome}}, nil
	case BindingAccessDenied, BindingAccessRevoked, BindingContextUnverified, BindingRequestConflict:
		if reply.RequestID == "" && (statusCode < 400 || statusCode >= 500) {
			return BindingReply{}, ErrInvalidBindingResponse
		}
		return BindingReply{BindingResult: BindingResult{RequestID: request.RequestID, Outcome: reply.Outcome}}, nil
	case BindingConflict, BindingConfirmationCancelled, BindingConfirmationExpired:
		if reply.RequestID == "" {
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
