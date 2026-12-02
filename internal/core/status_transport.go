package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

var (
	ErrInvalidStatusRequest  = errors.New("invalid Nearic status request")
	ErrInvalidStatusResponse = errors.New("invalid Nearic status response")
)

// StatusOutcome is the outcome reported by Nearic Service for an operation.
type StatusOutcome string

const (
	StatusOK                    StatusOutcome = "ok"
	StatusPending               StatusOutcome = "pending"
	StatusAccessRevoked         StatusOutcome = "access_revoked"
	StatusContextUnverified     StatusOutcome = "context_unverified"
	StatusBindingRequired       StatusOutcome = "binding_required"
	StatusBindingConflict       StatusOutcome = "binding_conflict"
	StatusDeviceBusy            StatusOutcome = "device_busy"
	StatusDeviceUnavailable     StatusOutcome = "device_unavailable"
	StatusNoFreshResponse       StatusOutcome = "no_fresh_response"
	StatusAccessDenied          StatusOutcome = "access_denied"
	StatusRequestConflict       StatusOutcome = "request_conflict"
	StatusRequestNotFound       StatusOutcome = "request_not_found"
	StatusConfirmationExpired   StatusOutcome = "confirmation_expired"
	StatusConfirmationCancelled StatusOutcome = "confirmation_cancelled"
)

// StatusResult describes a status outcome. DoStatus may leave RequestID empty
// after an early rejection. WaitStatus retains the accepted operation's ID.
// FirmwareVersion and UptimeMS describe an OK result. RetryAfterMS describes a
// pending result.
type StatusResult struct {
	ChannelID       string
	RequestID       string
	Outcome         StatusOutcome
	FirmwareVersion string
	UptimeMS        uint64
	RetryAfterMS    uint64
}

// StatusTransport exchanges prepared status requests with Nearic Service.
type StatusTransport struct {
	channelID string
	client    *http.Client
}

// NewStatusTransport uses the supplied client's TLS configuration and limits
// exchanges to five seconds or the client's shorter timeout.
func NewStatusTransport(client *http.Client) *StatusTransport {
	return &StatusTransport{client: newConnectorHTTPClient(client)}
}

// NewChannelStatusTransport correlates successful and accepted responses with
// both the signed channel and request. Early rejections may omit both.
func NewChannelStatusTransport(client *http.Client, channelID string) *StatusTransport {
	return &StatusTransport{client: newConnectorHTTPClient(client), channelID: channelID}
}

// DoStatus sends a prepared request with its original context. The caller
// supplies the endpoint and authorization using the connector's trust boundary.
func (transport *StatusTransport) DoStatus(request *http.Request, requestID string) (StatusResult, error) {
	if transport == nil || transport.client == nil || requestID == "" ||
		(transport.channelID != "" && !channelUUID.MatchString(transport.channelID)) ||
		request == nil || request.Method != http.MethodPost || !validHTTPSURL(request.URL) {
		return StatusResult{}, ErrInvalidStatusRequest
	}

	response, err := transport.client.Do(request)
	if err != nil {
		return StatusResult{}, fmt.Errorf("send Nearic status request: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode >= 300 && response.StatusCode < 400 {
		return StatusResult{}, fmt.Errorf("%w: unexpected HTTP %d", ErrInvalidStatusResponse, response.StatusCode)
	}
	body, err := readConnectorResponse(response.Body)
	if errors.Is(err, errConnectorResponseTooLarge) {
		return StatusResult{}, fmt.Errorf("%w: response too large", ErrInvalidStatusResponse)
	}
	if err != nil {
		return StatusResult{}, fmt.Errorf("read Nearic status response: %w", err)
	}

	return decodeStatusResponse(body, requestID, transport.channelID, response.StatusCode)
}

func decodeStatusResponse(body []byte, requestID, channelID string, statusCode int) (StatusResult, error) {
	var response struct {
		ChannelID       string        `json:"channelId"`
		RequestID       string        `json:"requestId"`
		Outcome         StatusOutcome `json:"outcome"`
		FirmwareVersion string        `json:"firmwareVersion"`
		UptimeMS        *uint64       `json:"uptimeMs"`
		RetryAfterMS    uint64        `json:"retryAfterMs"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return StatusResult{}, fmt.Errorf("%w: invalid JSON payload", ErrInvalidStatusResponse)
	}
	if statusCode >= 400 && (response.Outcome == StatusOK || response.Outcome == StatusPending) {
		return StatusResult{}, fmt.Errorf("%w: outcome %s on HTTP %d",
			ErrInvalidStatusResponse, response.Outcome, statusCode)
	}
	if response.Outcome == StatusRequestNotFound && statusCode != http.StatusNotFound {
		return StatusResult{}, fmt.Errorf("%w: outcome %s on HTTP %d",
			ErrInvalidStatusResponse, response.Outcome, statusCode)
	}
	if (response.ChannelID != "" || response.RequestID == requestID) && response.ChannelID != channelID {
		return StatusResult{}, fmt.Errorf("%w: channel ID mismatch", ErrInvalidStatusResponse)
	}
	if response.RequestID != requestID {
		if response.RequestID == "" && statusCode == http.StatusOK {
			switch response.Outcome {
			case StatusBindingRequired, StatusDeviceBusy:
				// The server rejects before it creates a status operation.
				return StatusResult{Outcome: response.Outcome}, nil
			}
		}
		if response.RequestID == "" && statusCode >= 400 && statusCode < 500 {
			switch response.Outcome {
			case StatusAccessRevoked, StatusAccessDenied, StatusContextUnverified, StatusRequestConflict,
				StatusRequestNotFound:
				return StatusResult{Outcome: response.Outcome}, nil
			}
		}
		return StatusResult{}, fmt.Errorf("%w: request ID mismatch", ErrInvalidStatusResponse)
	}

	result := StatusResult{RequestID: response.RequestID, ChannelID: response.ChannelID, Outcome: response.Outcome}
	switch response.Outcome {
	case StatusOK:
		if strings.TrimSpace(response.FirmwareVersion) == "" || response.UptimeMS == nil {
			return StatusResult{}, fmt.Errorf("%w: live status is incomplete", ErrInvalidStatusResponse)
		}
		result.FirmwareVersion = response.FirmwareVersion
		result.UptimeMS = *response.UptimeMS
	case StatusPending:
		if response.RetryAfterMS == 0 {
			return StatusResult{}, fmt.Errorf("%w: pending status is missing a retry interval", ErrInvalidStatusResponse)
		}
		result.RetryAfterMS = response.RetryAfterMS
	case StatusAccessRevoked, StatusContextUnverified, StatusBindingRequired, StatusBindingConflict,
		StatusDeviceBusy, StatusDeviceUnavailable, StatusNoFreshResponse, StatusAccessDenied,
		StatusRequestConflict, StatusRequestNotFound, StatusConfirmationExpired, StatusConfirmationCancelled:
	default:
		return StatusResult{}, fmt.Errorf("%w: unsupported outcome", ErrInvalidStatusResponse)
	}
	return result, nil
}
