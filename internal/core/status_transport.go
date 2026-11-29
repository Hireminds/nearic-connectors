package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	statusExchangeTimeout = 5 * time.Second
	maxStatusResponseSize = 64 << 10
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
	StatusConfirmationExpired   StatusOutcome = "confirmation_expired"
	StatusConfirmationCancelled StatusOutcome = "confirmation_cancelled"
)

// StatusResult describes a response to the caller's exchange. RequestID is
// empty when the service rejected the request before looking up the operation.
// FirmwareVersion and UptimeMS describe an OK result. RetryAfterMS describes
// a pending result.
type StatusResult struct {
	RequestID       string
	Outcome         StatusOutcome
	FirmwareVersion string
	UptimeMS        uint64
	RetryAfterMS    uint64
}

// StatusTransport executes a single exchange with Nearic Service.
type StatusTransport struct {
	client *http.Client
}

// NewStatusTransport uses the supplied client's TLS configuration and limits
// exchanges to five seconds or the client's shorter timeout.
func NewStatusTransport(client *http.Client) *StatusTransport {
	configured := http.Client{}
	if client != nil {
		configured = *client
	}
	configured.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if configured.Timeout <= 0 || configured.Timeout > statusExchangeTimeout {
		configured.Timeout = statusExchangeTimeout
	}
	return &StatusTransport{client: &configured}
}

// DoStatus sends a prepared request with its original context. The caller
// supplies the endpoint and authorization using the connector's trust boundary.
func (transport *StatusTransport) DoStatus(request *http.Request, requestID string) (StatusResult, error) {
	if transport == nil || transport.client == nil || requestID == "" ||
		request == nil || request.Method != http.MethodPost || request.URL == nil {
		return StatusResult{}, ErrInvalidStatusRequest
	}
	endpoint := request.URL
	if endpoint.Scheme != "https" || endpoint.Hostname() == "" ||
		endpoint.User != nil || endpoint.Opaque != "" || endpoint.Fragment != "" {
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
	body, err := io.ReadAll(io.LimitReader(response.Body, maxStatusResponseSize+1))
	if err != nil {
		return StatusResult{}, fmt.Errorf("read Nearic status response: %w", err)
	}
	if len(body) > maxStatusResponseSize {
		return StatusResult{}, fmt.Errorf("%w: response too large", ErrInvalidStatusResponse)
	}

	return decodeStatusResponse(body, requestID, response.StatusCode)
}

func decodeStatusResponse(body []byte, requestID string, statusCode int) (StatusResult, error) {
	var response struct {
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
	if response.RequestID != requestID {
		if response.RequestID == "" && statusCode >= 400 && statusCode < 500 {
			switch response.Outcome {
			case StatusAccessRevoked, StatusAccessDenied, StatusContextUnverified, StatusRequestConflict:
				return StatusResult{Outcome: response.Outcome}, nil
			}
		}
		return StatusResult{}, fmt.Errorf("%w: request ID mismatch", ErrInvalidStatusResponse)
	}

	result := StatusResult{RequestID: response.RequestID, Outcome: response.Outcome}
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
		StatusRequestConflict, StatusConfirmationExpired, StatusConfirmationCancelled:
	default:
		return StatusResult{}, fmt.Errorf("%w: unsupported outcome", ErrInvalidStatusResponse)
	}
	return result, nil
}
