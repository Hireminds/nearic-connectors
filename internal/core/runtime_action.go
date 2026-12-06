package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"
)

type runtimeAction struct {
	// Route is always the original caller. Key identifies the selected BOX channel.
	Key, Name, Transfer, Generation           string
	ID, Route, Action, Device, Channel, Grant string
	Deadline                                  time.Time
	Sent, Accepted, Cancelling                bool
	RetryUntil                                time.Time
	Result                                    RuntimeResult
}

func (s *runtimeSession) store(a *runtimeAction, finished bool) error {
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO runtime_actions(id,route,data,finished) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data,finished=excluded.finished`, a.ID, a.Route, string(data), finished)
	return err
}

func (s *runtimeSession) finish(a *runtimeAction, result RuntimeResult) (RuntimeResult, error) {
	if result["outcome"] != "transfer_required" {
		result["requestId"] = a.ID
	}
	a.Result = result
	return result, s.store(a, true)
}

func (s *runtimeSession) action(ctx context.Context, q RuntimeRequest) (RuntimeResult, error) {
	if q.Action == "sessions" && q.Platform == "" {
		q.Platform, q.Profile = "terminal", "shell"
	}
	namespace, _ := json.Marshal([]string{q.Platform, q.Profile})
	if q.Action == "sessions" && q.Conversation == "" {
		return s.manage(ctx, q, "")
	}
	address := RouteAddress{s.origin, s.p.ID, s.fingerprint, string(namespace), q.Conversation}
	fresh := q.RequestID == "" && (q.Action == "connect" || q.Action == "ping")
	route, err := address.Key(ctx, s.db, fresh || q.Action == "status" || q.Action == "sessions" || q.Action == "disconnect")
	if errors.Is(err, sql.ErrNoRows) {
		return outcome("request_not_found"), nil
	}
	if err != nil {
		return nil, err
	}
	switch q.Action {
	case "status", "sessions", "disconnect":
		return s.manage(ctx, q, route)
	}
	// A switch can overlap an already dispatched ping. A fresh invocation may
	// resume only its own kind of work on the currently selected channel.
	var active localSession
	if fresh && q.Action == "ping" {
		active, err = s.active(route)
		if err != nil {
			return nil, err
		}
		if active.Channel == "" {
			if s.p.Token.GrantID == "" {
				return outcome("authentication_required"), nil
			}
			return outcome("connect_required"), nil
		}
		if q.DeviceID != "" && q.DeviceID != active.Device {
			return outcome("request_conflict"), nil
		}
		q.DeviceID = active.Device
	}
	var data string
	var done bool
	err = s.db.QueryRowContext(ctx, `SELECT data,finished FROM runtime_actions WHERE route=? AND (?='' OR id=?)
 AND (?=0 OR (finished=0 AND json_extract(data,'$.Action')=?
 AND (?<>'ping' OR json_extract(data,'$.Channel')=?)))
 ORDER BY finished,rowid DESC LIMIT 1`, route, q.RequestID, q.RequestID, fresh, q.Action, q.Action, active.Channel).Scan(&data, &done)
	var a runtimeAction
	if err == nil {
		if err = json.Unmarshal([]byte(data), &a); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if fresh && a.ID == "" {
		done = false
		a = runtimeAction{
			ID: NewOperationID(), Route: route, Action: q.Action, Device: q.DeviceID,
			Key: active.Key, Channel: active.Channel, Generation: active.Generation,
			Name: q.Session, Transfer: q.Transfer, Deadline: time.Now().Add(10 * time.Minute),
		}
		if err = s.store(&a, false); err != nil {
			return nil, err
		}
	} else if a.ID == "" {
		return outcome("request_not_found"), nil
	}
	if q.Action == "connect" && (q.Session != a.Name || q.Transfer != a.Transfer) {
		return outcome("request_conflict"), nil
	}
	if q.Action != "continue" && q.Action != "cancel" && q.Action != a.Action || q.DeviceID != "" && a.Device != "" && q.DeviceID != a.Device {
		return outcome("request_conflict"), nil
	}
	if done {
		return s.reopen(ctx, &a)
	}
	if q.Action == "cancel" {
		return s.cancel(ctx, &a)
	}
	if !a.Sent && !time.Now().Before(a.Deadline) {
		return s.finish(&a, outcome("expired"))
	}
	if q.DeviceID != "" {
		a.Device = q.DeviceID
		if err = s.store(&a, false); err != nil {
			return nil, err
		}
	}
	auth, err := s.authorize(ctx)
	if err != nil {
		return nil, err
	}
	if auth["outcome"] != "authorized" {
		auth["requestId"] = a.ID
		return auth, nil
	}
	if a.Grant != "" && a.Grant != s.p.Token.GrantID {
		return s.finish(&a, outcome("access_revoked"))
	}
	a.Grant = s.p.Token.GrantID
	if reply, err := s.resolve(ctx, &a); err != nil || reply != nil {
		return reply, err
	}
	if err = s.store(&a, false); err != nil {
		return nil, err
	}
	checked, err := s.check(ctx, &a)
	if err != nil {
		return nil, err
	}
	if checked.Outcome == "access_revoked" {
		return s.clearAccess(checked.Outcome)
	}
	if checked.Outcome != "ok" && checked.Outcome != "connected" {
		return s.finish(&a, outcome(checked.Outcome))
	}
	if a.Action == "ping" {
		return s.diagnose(ctx, &a)
	}
	if a.Channel != "" {
		return s.activate(ctx, &a, checked.Device)
	}
	reply, err := s.choose(ctx, &a, checked.Devices)
	if err != nil || reply != nil {
		return reply, err
	}
	if err = s.store(&a, false); err != nil {
		return nil, err
	}
	if !time.Now().Before(a.Deadline) {
		return s.finish(&a, outcome("expired"))
	}
	dispatch, cancel := context.WithDeadline(ctx, a.Deadline)
	defer cancel()
	result, err := UseChannel(dispatch, s.client, a.Key, a.Device, s.signed)
	if err != nil {
		return nil, err
	}
	switch result.Outcome {
	case "connected":
		if err = RememberChannel(ctx, s.db, a.Key, a.Grant, result); err != nil {
			return nil, err
		}
		a.Channel = result.ChannelID
		a.Device = result.Device.ID
		return s.activate(ctx, &a, result.Device)
	case "no_devices":
		return s.finish(&a, RuntimeResult{"outcome": "no_devices", "bindingUrl": s.origin + "/box"})
	case "selection_required":
		return RuntimeResult{"outcome": result.Outcome, "devices": result.Devices, "requestId": a.ID}, nil
	case "access_revoked", "authorization_required":
		return s.clearAccess(result.Outcome)
	default:
		return s.finish(&a, outcome(result.Outcome))
	}
}

// Local cancellation and enrollment decisions have no device payload.
// All grant-bound results require fresh authorization, including failures.
func (s *runtimeSession) reopen(ctx context.Context, a *runtimeAction) (RuntimeResult, error) {
	if a.Result == nil {
		return nil, errUnsafeRoutes
	}
	if a.Key == "" {
		a.Key = a.Route
	}
	if a.Result["outcome"] != "transfer_required" {
		a.Result["requestId"] = a.ID
	}
	if a.Grant == "" {
		return a.Result, nil
	}
	if a.Grant != s.p.Token.GrantID {
		return outcome("access_revoked"), nil
	}
	auth, err := s.authorize(ctx)
	if err != nil || auth["outcome"] != "authorized" {
		return auth, err
	}
	checked, err := s.check(ctx, a)
	if err != nil {
		return nil, err
	}
	switch checked.Outcome {
	case "access_revoked":
		return s.clearAccess(checked.Outcome)
	case "ok", "connected":
	default:
		return outcome(checked.Outcome), nil
	}
	if a.Result["outcome"] == "cancelled" {
		// A cancellation is historical. Report only the currently permitted selection.
		return s.cancelled(ctx, a)
	}
	if a.Result["outcome"] == "connected" {
		active, err := s.active(a.Route)
		if err != nil {
			return nil, err
		}
		if active.Key != a.Key || active.Channel != a.Channel || active.Device != a.Device {
			return outcome("connect_required"), nil
		}
		a.Result["session"] = active.Name
		a.Result["device"] = checked.Device
	}
	if a.Result["outcome"] == "ok" {
		return s.readDiagnostic(ctx, a)
	}
	return a.Result, nil
}

func (s *runtimeSession) signed(ctx context.Context, path string, body []byte) (*http.Request, error) {
	return SignRequest(ctx, s.origin+path, "application/json", body, s.p.Key, s.p.KeyID, s.p.Token.AccessToken)
}

func (s *runtimeSession) diagnose(ctx context.Context, a *runtimeAction) (RuntimeResult, error) {
	if a.Sent {
		// Recover a lost response by reading first. A missing record can only
		// restart an unacknowledged dispatch inside its original retry window.
		result, err := s.status(ctx, a, "read_status_result")
		if err != nil {
			return nil, err
		}
		active, err := s.active(a.Route)
		if err != nil {
			return nil, err
		}
		sameDestination := active.Owner == a.Route && active.Key == a.Key && active.Generation == a.Generation && active.Device == a.Device && active.Channel == a.Channel
		if !sameDestination || result.Outcome != StatusRequestNotFound || a.Accepted || !time.Now().Before(a.RetryUntil) {
			return s.statusReply(a, result)
		}
	} else {
		a.RetryUntil = time.Now().Add(10 * time.Second)
		if a.Deadline.Before(a.RetryUntil) {
			a.RetryUntil = a.Deadline
		}
		a.Sent = true
		if err := s.store(a, false); err != nil {
			return nil, err
		}
	}
	if !time.Now().Before(a.RetryUntil) {
		return s.finish(a, outcome("expired"))
	}
	dispatch, cancel := context.WithDeadline(ctx, a.RetryUntil)
	defer cancel()
	result, err := s.status(dispatch, a, "get_status")
	if err != nil {
		return nil, err
	}
	return s.statusReply(a, result)
}

func (s *runtimeSession) readDiagnostic(ctx context.Context, a *runtimeAction) (RuntimeResult, error) {
	result, err := s.status(ctx, a, "read_status_result")
	if err != nil {
		return nil, err
	}
	return s.statusReply(a, result)
}

func (s *runtimeSession) status(ctx context.Context, a *runtimeAction, operation string) (StatusResult, error) {
	body, err := json.Marshal(map[string]string{"operation": operation, "requestId": a.ID, "channelId": a.Channel, "deviceId": a.Device})
	if err != nil {
		return StatusResult{}, err
	}
	req, err := s.signed(ctx, "/connector/v1/operation", body)
	if err != nil {
		return StatusResult{}, err
	}
	return NewChannelStatusTransport(s.client, a.Channel).DoStatus(req, a.ID)
}

func (s *runtimeSession) statusReply(a *runtimeAction, result StatusResult) (RuntimeResult, error) {
	reply := RuntimeResult{"outcome": string(result.Outcome), "requestId": a.ID, "channelId": a.Channel}
	switch result.Outcome {
	case StatusPending:
		reply["retryAfterMs"] = result.RetryAfterMS
		a.Accepted = true
		return reply, s.store(a, false)
	case StatusOK:
		reply["firmwareVersion"] = result.FirmwareVersion
		reply["uptimeMs"] = result.UptimeMS
	case StatusAccessRevoked:
		return s.clearAccess("access_revoked")
	case StatusAccessDenied, StatusContextUnverified:
		return s.finish(a, outcome(string(result.Outcome)))
	}
	return s.finish(a, reply)
}

// Resolve abandoned actions before matching a new request or counting the
// remaining login waiters. An attempted diagnostic can still be read.
func (s *runtimeSession) expireAndRecover(ctx context.Context) (RuntimeResult, error) {
	_, err := s.db.Exec(`UPDATE runtime_actions
 SET finished=1,data=json_set(data,'$.Result',json_object('outcome','expired'))
 WHERE finished=0 AND json_extract(data,'$.Sent')=0 AND json_extract(data,'$.Cancelling')=0
 AND julianday(json_extract(data,'$.Deadline'))<=julianday('now')
 AND route IN (SELECT channel_key FROM conversations WHERE origin=? AND installation=?)`, s.origin, s.p.ID)
	if err != nil {
		return nil, err
	}
	// A lost cancellation reply must be resolved before any exchange can
	// consume that code or attach a later request to it.
	var data string
	err = s.db.QueryRow(`SELECT data FROM runtime_actions WHERE finished=0
 AND json_extract(data,'$.Cancelling')=1
 AND route IN (SELECT channel_key FROM conversations WHERE origin=? AND installation=?)`, s.origin, s.p.ID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var a runtimeAction
	if err = json.Unmarshal([]byte(data), &a); err != nil {
		return nil, err
	}
	return s.cancel(ctx, &a)
}

func (s *runtimeSession) cancel(ctx context.Context, a *runtimeAction) (RuntimeResult, error) {
	if s.p.Pending == nil {
		if _, err := s.finish(a, outcome("cancelled")); err != nil {
			return nil, err
		}
		return s.cancelled(ctx, a)
	}
	a.Cancelling = true
	if err := s.store(a, false); err != nil {
		return nil, err
	}
	var waiting int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM runtime_actions WHERE id<>? AND finished=0 AND route IN (SELECT channel_key FROM conversations WHERE origin=? AND installation=?)`, a.ID, s.origin, s.p.ID).Scan(&waiting)
	if err != nil {
		return nil, err
	}
	if waiting > 0 {
		return s.finish(a, outcome("cancelled"))
	}
	pending := s.p.Pending
	client, err := s.oauth(pending.ID)
	if err != nil {
		return nil, err
	}
	var response struct{ Outcome, Error string }
	status, err := client.postToken(ctx, url.Values{"client_id": {runtimeClient}, "grant_type": {"urn:nearic:grant-type:cancel_device_code"}, "device_code": {pending.Code}}, &response)
	if err != nil {
		return nil, err
	}
	reason := "cancelled"
	switch {
	case status == 200 && response.Outcome == "cancelled":
	case status == 400 && (response.Error == "expired_token" || response.Error == "access_denied"):
	case status == 400 && response.Error == "invalid_grant":
		reason = "check_owner_access"
	default:
		return nil, ErrInvalidDeviceAuthorizationResponse
	}
	s.p.Pending = nil
	if err := s.save(); err != nil {
		return nil, err
	}
	return s.finish(a, outcome(reason))
}

func (s *runtimeSession) cancelled(ctx context.Context, a *runtimeAction) (RuntimeResult, error) {
	result := RuntimeResult{"outcome": "cancelled", "requestId": a.ID}
	active, err := s.active(a.Route)
	if err != nil {
		return nil, err
	}
	if active.Key != "" {
		verified, err := s.verify(ctx, active)
		if err != nil || verified["outcome"] != "connected" {
			return verified, err
		}
		result["session"] = active.Name
	}
	return result, nil
}
