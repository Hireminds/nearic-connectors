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
	ID, Route, Action, Device, Channel, Grant string
	Deadline                                  time.Time
	Sent, Cancelling                          bool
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
	result["requestId"] = a.ID
	a.Result = result
	return result, s.store(a, true)
}

func (s *runtimeSession) action(ctx context.Context, q RuntimeRequest) (RuntimeResult, error) {
	namespace, _ := json.Marshal([]string{q.Platform, q.Profile})
	address := RouteAddress{s.origin, s.p.ID, s.fingerprint, string(namespace), q.Conversation}
	fresh := q.RequestID == "" && (q.Action == "connect" || q.Action == "ping")
	route, err := address.Key(ctx, s.db, fresh)
	if errors.Is(err, sql.ErrNoRows) {
		return outcome("request_not_found"), nil
	}
	if err != nil {
		return nil, err
	}
	var data string
	var done bool
	err = s.db.QueryRowContext(ctx, `SELECT data,finished FROM runtime_actions WHERE route=? AND (?='' OR id=?) ORDER BY rowid DESC LIMIT 1`, route, q.RequestID, q.RequestID).Scan(&data, &done)
	var a runtimeAction
	if err == nil {
		if err = json.Unmarshal([]byte(data), &a); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if fresh && (a.ID == "" || done) {
		done = false
		a = runtimeAction{ID: NewOperationID(), Route: route, Action: q.Action, Device: q.DeviceID, Deadline: time.Now().Add(10 * time.Minute)}
		if err = s.store(&a, false); err != nil {
			return nil, err
		}
	} else if a.ID == "" {
		return outcome("request_not_found"), nil
	}
	if q.Action != "continue" && q.Action != "cancel" && q.Action != a.Action || q.DeviceID != "" && a.Device != "" && q.DeviceID != a.Device {
		return outcome("request_conflict"), nil
	}
	if done {
		return s.reopen(ctx, &a)
	}
	if q.Action == "cancel" || a.Cancelling {
		return s.cancel(ctx, &a)
	}
	if time.Now().After(a.Deadline) {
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
	if a.Channel == "" {
		if a.Device == "" {
			channels, err := ChannelsFor(ctx, s.db, route, a.Grant, "")
			if err != nil {
				return nil, err
			}
			if len(channels) == 1 {
				a.Device = channels[0].Device.ID
			}
			if len(channels) > 1 {
				devices := make([]ChannelDevice, 0, len(channels))
				for _, c := range channels {
					devices = append(devices, c.Device)
				}
				return RuntimeResult{"outcome": "selection_required", "devices": devices, "requestId": a.ID}, nil
			}
		}
		if err = s.store(&a, false); err != nil {
			return nil, err
		}
		result, err := UseChannel(ctx, s.client, route, a.Device, s.signed)
		if err != nil {
			return nil, err
		}
		switch result.Outcome {
		case "connected":
			if err = RememberChannel(ctx, s.db, route, a.Grant, result); err != nil {
				return nil, err
			}
			a.Channel = result.ChannelID
			a.Device = result.Device.ID
			if a.Action == "connect" {
				return s.finish(&a, RuntimeResult{"outcome": "connected", "channelId": a.Channel, "device": result.Device})
			}
		case "selection_required":
			return RuntimeResult{"outcome": result.Outcome, "devices": result.Devices, "requestId": a.ID}, nil
		case "access_revoked", "authorization_required":
			return s.clearAccess(result.Outcome)
		default:
			return s.finish(&a, outcome(result.Outcome))
		}
	}
	return s.diagnose(ctx, &a)
}

// A locally retained success identifies the original result. Recheck the
// current grant at Service before revealing it, even in a resumed conversation.
func (s *runtimeSession) reopen(ctx context.Context, a *runtimeAction) (RuntimeResult, error) {
	if a.Result == nil {
		return nil, errUnsafeRoutes
	}
	a.Result["requestId"] = a.ID
	if a.Result["outcome"] != "ok" && a.Result["outcome"] != "connected" {
		return a.Result, nil
	}
	if a.Grant == "" || a.Grant != s.p.Token.GrantID {
		return outcome("access_revoked"), nil
	}
	auth, err := s.authorize(ctx)
	if err != nil || auth["outcome"] != "authorized" {
		return auth, err
	}
	if a.Sent {
		return s.diagnose(ctx, a)
	}
	channel, err := UseChannel(ctx, s.client, a.Route, a.Device, s.signed)
	if err != nil {
		return nil, err
	}
	if channel.Outcome == "access_revoked" || channel.Outcome == "authorization_required" {
		return s.clearAccess(channel.Outcome)
	}
	if channel.Outcome != "connected" {
		return outcome(channel.Outcome), nil
	}
	if channel.ChannelID != a.Channel {
		return outcome("request_conflict"), nil
	}
	return a.Result, nil
}

func (s *runtimeSession) signed(ctx context.Context, path string, body []byte) (*http.Request, error) {
	return SignRequest(ctx, s.origin+path, "application/json", body, s.p.Key, s.p.KeyID, s.p.Token.AccessToken)
}

func (s *runtimeSession) diagnose(ctx context.Context, a *runtimeAction) (RuntimeResult, error) {
	operation := "read_status_result"
	if !a.Sent {
		operation = "get_status"
		a.Sent = true
		a.Deadline = time.Now().Add(24 * time.Hour)
		if err := s.store(a, false); err != nil {
			return nil, err
		}
	}
	body, err := json.Marshal(map[string]string{"operation": operation, "requestId": a.ID, "channelId": a.Channel, "deviceId": a.Device})
	if err != nil {
		return nil, err
	}
	req, err := s.signed(ctx, "/connector/v1/operation", body)
	if err != nil {
		return nil, err
	}
	result, err := NewChannelStatusTransport(s.client, a.Channel).DoStatus(req, a.ID)
	if err != nil {
		return nil, err
	}
	reply := RuntimeResult{"outcome": string(result.Outcome), "requestId": a.ID, "channelId": a.Channel}
	switch result.Outcome {
	case StatusPending:
		reply["retryAfterMs"] = result.RetryAfterMS
		return reply, nil
	case StatusOK:
		reply["firmwareVersion"] = result.FirmwareVersion
		reply["uptimeMs"] = result.UptimeMS
	case StatusAccessRevoked:
		return s.clearAccess("access_revoked")
	}
	return s.finish(a, reply)
}

func (s *runtimeSession) cancel(ctx context.Context, a *runtimeAction) (RuntimeResult, error) {
	if s.p.Pending == nil {
		return s.finish(a, outcome("cancelled"))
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
	if status == 200 && response.Outcome == "cancelled" {
		s.p.Pending = nil
		if err := s.save(); err != nil {
			return nil, err
		}
		return s.finish(a, outcome("cancelled"))
	}
	if response.Error == "invalid_grant" {
		return s.finish(a, outcome("check_owner_access"))
	}
	return nil, ErrInvalidDeviceAuthorizationResponse
}
