package core

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"time"
)

// StatusReadRequest prepares a freshly authorized request to read an existing
// status operation. The caller supplies the service endpoint and proof.
type StatusReadRequest func(ctx context.Context, requestID string) (*http.Request, error)

// WaitStatus reads the terminal result of an operation accepted by DoStatus.
// Pass the same operation context, including its deadline, used for submission.
// On a transport failure, the caller can resume reading with the same request ID.
func (transport *StatusTransport) WaitStatus(
	ctx context.Context, pending StatusResult, prepareRead StatusReadRequest,
) (StatusResult, error) {
	if transport == nil || transport.client == nil || pending.Outcome != StatusPending ||
		pending.RequestID == "" || prepareRead == nil {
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
		if cause := context.Cause(ctx); cause != nil {
			return StatusResult{}, cause
		}

		request, err := prepareRead(ctx, requestID)
		if err != nil {
			return StatusResult{}, err
		}
		if request == nil {
			return StatusResult{}, ErrInvalidStatusRequest
		}
		result, err := transport.DoStatus(request.WithContext(ctx), requestID)
		if cause := context.Cause(ctx); cause != nil {
			return StatusResult{}, cause
		}
		if err != nil {
			return StatusResult{}, err
		}
		if result.Outcome != StatusPending {
			// Early denials may omit the ID. Associate them with this read locally.
			result.RequestID = requestID
			return result, nil
		}
		pending = result
	}
}
