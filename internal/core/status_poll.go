package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

// StatusReadRequest prepares a freshly authorized request to read an existing
// status operation. The caller supplies the endpoint and freshly signed
// read_status_result body with the original device and verified source.
type StatusReadRequest func(ctx context.Context, requestID string) (*http.Request, error)

// ReadStatusResult reads an operation without dispatching a command, including
// when the response to its original submission was lost.
func (transport *StatusTransport) ReadStatusResult(
	ctx context.Context, requestID string, prepareRead StatusReadRequest,
) (StatusResult, error) {
	if transport == nil || transport.client == nil || requestID == "" || prepareRead == nil {
		return StatusResult{}, ErrInvalidStatusRequest
	}
	if cause := context.Cause(ctx); cause != nil {
		return StatusResult{}, cause
	}
	request, err := prepareRead(ctx, requestID)
	if err != nil {
		return StatusResult{}, err
	}
	if request == nil || request.Body == nil {
		return StatusResult{}, ErrInvalidStatusRequest
	}
	// Inspect the bytes that will be sent and preserve them for the signature.
	body, err := io.ReadAll(io.LimitReader(request.Body, maxConnectorResponseSize+1))
	request.Body.Close()
	if err != nil || len(body) > maxConnectorResponseSize {
		return StatusResult{}, ErrInvalidStatusRequest
	}
	var fields map[string]json.RawMessage
	var operation, id, deviceID string
	if json.Unmarshal(body, &fields) != nil ||
		json.Unmarshal(fields["operation"], &operation) != nil || operation != "read_status_result" ||
		json.Unmarshal(fields["requestId"], &id) != nil || id != requestID ||
		json.Unmarshal(fields["deviceId"], &deviceID) != nil || strings.TrimSpace(deviceID) == "" {
		return StatusResult{}, ErrInvalidStatusRequest
	}
	if transport.channelID != "" {
		var channel string
		if len(fields["context"]) != 0 || json.Unmarshal(fields["channelId"], &channel) != nil || channel != transport.channelID {
			return StatusResult{}, ErrInvalidStatusRequest
		}
	} else {
		var source BindingSource
		if len(fields["channelId"]) != 0 || json.Unmarshal(fields["context"], &source) != nil || strings.TrimSpace(source.Client) == "" ||
			strings.TrimSpace(source.InstallationID) == "" || strings.TrimSpace(source.ThreadID) == "" {
			return StatusResult{}, ErrInvalidStatusRequest
		}
	}
	request = request.WithContext(ctx)
	request.Body = io.NopCloser(bytes.NewReader(body))
	request.GetBody = nil
	result, err := transport.DoStatus(request, requestID)
	if cause := context.Cause(ctx); cause != nil {
		return StatusResult{}, cause
	}
	if err != nil {
		return StatusResult{}, err
	}
	// Early denials and missing results may omit the ID.
	result.RequestID = requestID
	return result, nil
}

// WaitStatus reads the terminal result of an operation accepted by DoStatus.
// Pass the same operation context, including its deadline, used for submission.
// On a transport failure, the caller can resume reading with the same request ID.
func (transport *StatusTransport) WaitStatus(
	ctx context.Context, pending StatusResult, prepareRead StatusReadRequest,
) (StatusResult, error) {
	if transport == nil || transport.client == nil || pending.Outcome != StatusPending ||
		pending.RequestID == "" || pending.ChannelID != transport.channelID || prepareRead == nil {
		return StatusResult{}, ErrInvalidStatusRequest
	}

	requestID := pending.RequestID
	for {
		if pending.RetryAfterMS == 0 || pending.RetryAfterMS > uint64(math.MaxInt64/time.Millisecond) {
			return StatusResult{}, fmt.Errorf("%w: invalid retry interval", ErrInvalidStatusResponse)
		}
		if err := waitForPoll(ctx, time.Duration(pending.RetryAfterMS)*time.Millisecond); err != nil {
			return StatusResult{}, err
		}
		result, err := transport.ReadStatusResult(ctx, requestID, prepareRead)
		if err != nil {
			return StatusResult{}, err
		}
		if result.Outcome != StatusPending {
			return result, nil
		}
		pending = result
	}
}
