package core

import (
	"context"
	"errors"
	"strings"
	"time"
)

var (
	ErrInvalidBindingRequest   = errors.New("invalid Nearic binding request")
	ErrInvalidBindingResponse  = errors.New("invalid Nearic binding response")
	ErrBindingApprovalRequired = errors.New("Nearic binding confirmation requires owner approval")
	ErrBindingContextMismatch  = errors.New("Nearic binding source changed")
)

// BindingSource comes from the trusted caller's verified host context.
type BindingSource struct {
	Client         string `json:"client"`
	InstallationID string `json:"installationId"`
	ThreadID       string `json:"threadId"`
}

type BindingSelection struct {
	DeviceID string
	// An empty ExpectedBindingID asserts that the BOX has no active binding.
	ExpectedBindingID string
}

// BindingIntent carries the selection returned by preparation. Its snapshot
// is used for confirmation and cancellation.
type BindingIntent struct {
	id        string
	requestID string
	selection BindingSelection
	source    BindingSource
	expiresAt time.Time
}

func (intent BindingIntent) ID() string            { return intent.id }
func (intent BindingIntent) DeviceID() string      { return intent.selection.DeviceID }
func (intent BindingIntent) Source() BindingSource { return intent.source }
func (intent BindingIntent) ExpiresAt() time.Time  { return intent.expiresAt }

type BindingPreparation struct {
	Outcome BindingOutcome
	Intent  BindingIntent
}

// BindingAttempt identifies a confirmation whose result may be read after
// an interrupted exchange.
type BindingAttempt struct {
	requestID string
	intent    BindingIntent
}

func (attempt BindingAttempt) RequestID() string { return attempt.requestID }

// PrepareBinding opens an intent for the selected BOX and verified source.
func (client *BindingClient) PrepareBinding(
	ctx context.Context, source BindingSource, requestID string, selection BindingSelection,
) (BindingPreparation, error) {
	if strings.TrimSpace(source.Client) == "" || strings.TrimSpace(source.InstallationID) == "" ||
		strings.TrimSpace(source.ThreadID) == "" || strings.TrimSpace(requestID) == "" ||
		strings.TrimSpace(selection.DeviceID) == "" ||
		(selection.ExpectedBindingID != "" && strings.TrimSpace(selection.ExpectedBindingID) == "") {
		return BindingPreparation{}, ErrInvalidBindingRequest
	}
	request := BindingRequest{
		Step: BindingPrepare, Source: source, RequestID: requestID, Selection: selection,
	}
	reply, err := client.exchange(ctx, request)
	if err != nil {
		return BindingPreparation{}, err
	}
	preparation := BindingPreparation{Outcome: reply.Outcome}
	if reply.Outcome == BindingOK {
		preparation.Intent = BindingIntent{
			id: reply.IntentID, requestID: requestID, selection: selection, source: source, expiresAt: reply.ExpiresAt,
		}
	}
	return preparation, nil
}

// ConfirmBinding sends the owner's explicit decision for the prepared intent.
// Keep a returned attempt on a lost response and pass it to ReadBindingResult.
func (client *BindingClient) ConfirmBinding(
	ctx context.Context, source BindingSource, intent BindingIntent, requestID string, approved bool,
) (BindingAttempt, BindingResult, error) {
	if !approved {
		return BindingAttempt{}, BindingResult{}, ErrBindingApprovalRequired
	}
	request, err := intent.request(BindingConfirm, source, requestID)
	if err != nil {
		return BindingAttempt{}, BindingResult{}, err
	}
	attempt := BindingAttempt{requestID: requestID, intent: intent}
	reply, err := client.exchange(ctx, request)
	return attempt, reply.BindingResult, err
}

// ReadBindingResult checks the original confirmation without sending it again.
func (client *BindingClient) ReadBindingResult(
	ctx context.Context, source BindingSource, attempt BindingAttempt,
) (BindingResult, error) {
	request, err := attempt.intent.request(BindingReadResult, source, attempt.requestID)
	if err != nil {
		return BindingResult{}, err
	}
	reply, err := client.exchange(ctx, request)
	return reply.BindingResult, err
}

// CancelBinding asks the service to close a pending intent. The service can
// return a saved success if confirmation committed first.
func (client *BindingClient) CancelBinding(
	ctx context.Context, source BindingSource, intent BindingIntent, requestID string,
) (BindingResult, error) {
	request, err := intent.request(BindingCancel, source, requestID)
	if err != nil {
		return BindingResult{}, err
	}
	reply, err := client.exchange(ctx, request)
	return reply.BindingResult, err
}

func (intent BindingIntent) request(step BindingStep, source BindingSource, requestID string) (BindingRequest, error) {
	if intent.id == "" || strings.TrimSpace(requestID) == "" || requestID == intent.requestID {
		return BindingRequest{}, ErrInvalidBindingRequest
	}
	if intent.source != source {
		return BindingRequest{}, ErrBindingContextMismatch
	}
	return BindingRequest{
		Step: step, Source: intent.source, RequestID: requestID, Selection: intent.selection, IntentID: intent.id,
	}, nil
}
