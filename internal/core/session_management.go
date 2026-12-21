package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
)

const sessionPath = "/connector/v1/sessions"

var errSessionResponse = errors.New("invalid session response")

// Preserve the numeric status for diagnostics without retaining the response body.
type sessionResponseError struct {
	status int
	err    error
}

func (e *sessionResponseError) Error() string { return e.err.Error() }
func (e *sessionResponseError) Unwrap() error { return e.err }

// Explicit wire types prevent accidental disclosure of host addresses, names,
// signing material or unrecognised service response fields.
type sessionAddress struct {
	SourceKey  string `json:"sourceKey,omitempty"`
	ContextKey string `json:"contextKey,omitempty"`
}
type sessionRequest struct {
	sessionAddress
	Title         string    `json:"title,omitempty"`
	Question      *Question `json:"question,omitempty"`
	Native        bool      `json:"native,omitempty"`
	ReplyVia      string    `json:"replyVia,omitempty"`
	AnswerID      string    `json:"answerId,omitempty"`
	Resolution    string    `json:"resolution,omitempty"`
	Action        string    `json:"action"`
	RequestID     string    `json:"requestId,omitempty"`
	DeviceID      string    `json:"deviceId,omitempty"`
	Session       string    `json:"session,omitempty"`
	SelectionKey  string    `json:"selectionKey,omitempty"`
	Transfer      string    `json:"transfer,omitempty"`
	VoiceProgress string    `json:"voiceProgress,omitempty"`
	MidWorkPolicy string    `json:"midWorkPolicy,omitempty"`
	WakeWordID    string    `json:"wakeWordId,omitempty"`
}

type sessionView struct {
	Title        string `json:"title"`
	VoiceActive  *bool  `json:"voiceActive"`
	SessionID    string `json:"sessionId"`
	SelectionKey string `json:"selectionKey"`
	ChannelID    string `json:"channelId"`
	DeviceID     string `json:"deviceId"`
	DeviceName   string `json:"deviceName"`
	Active       bool   `json:"active"`
}
type pendingView struct {
	RequestID string `json:"requestId"`
	Action    string `json:"action"`
	Outcome   string `json:"outcome,omitempty"`
}
type sessionReply struct {
	QuestionID       string          `json:"questionId"`
	Answer           *QuestionAnswer `json:"answer"`
	MayHaveStarted   bool
	VoiceWakeCapable *bool `json:"voiceWakeCapable"`
	BoxVoiceOnline   *bool `json:"boxVoiceOnline"`
	sessionView
	Outcome, RequestID, Account, Effect, Transfer, PreviousContextKey, FirmwareVersion string
	Inbound                                                                            string
	SignedIn                                                                           bool
	SnapshotVersion                                                                    int
	RetryAfterMs                                                                       uint64
	UptimeMs                                                                           *uint64
	Device                                                                             *ChannelDevice
	Devices                                                                            []ChannelDevice
	Sessions                                                                           []sessionView
	Operations                                                                         []pendingView
	SessionVoice                                                                       *SessionVoiceView
	DeviceVoice                                                                        *DeviceVoiceView
	DesiredWakeWord                                                                    *DesiredWakeWordView
	WakeWords                                                                          []WakeWordCatalogView
}

func (s *runtimeSession) signed(ctx context.Context, path string, body []byte) (*http.Request, error) {
	return SignRequest(ctx, s.origin+path, "application/json", body, s.p.Key, s.p.KeyID, s.p.Token.AccessToken)
}

func (s *runtimeSession) postSessions(ctx context.Context, body []byte) (sessionReply, error) {
	var v sessionReply
	req, err := s.signed(ctx, sessionPath, body)
	if err != nil {
		return v, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return v, err
	}
	defer resp.Body.Close()
	data, err := readConnectorResponse(resp.Body)
	if err != nil {
		return v, &sessionResponseError{resp.StatusCode, err}
	}
	if json.Unmarshal(data, &v) != nil || v.Outcome == "" {
		return v, &sessionResponseError{resp.StatusCode, errSessionResponse}
	}
	switch resp.StatusCode {
	case 200, 202:
		return v, nil
	case 401:
		return sessionReply{Outcome: "access_revoked"}, nil
	case 400, 403, 404, 409:
		switch v.Outcome {
		case "access_denied", "access_revoked", "invalid_request", "context_unverified", "request_not_found", "request_conflict", "import_required", "connect_required":
			return sessionReply{Outcome: v.Outcome}, nil
		}
	}
	return v, &sessionResponseError{resp.StatusCode, errSessionResponse}
}

func (s *runtimeSession) sessionInfo(ns string, v sessionView) (RuntimeResult, error) {
	if !channelUUID.MatchString(v.SessionID) {
		return nil, errSessionResponse
	}
	name, err := s.displayName(ns, v)
	if err != nil {
		return nil, err
	}
	result := RuntimeResult{"session": name, "sessionId": v.SessionID}
	if validTitle(v.Title) {
		result["title"] = v.Title
	}
	if v.VoiceActive != nil {
		result["voiceActive"] = *v.VoiceActive
	}
	if v.ChannelID != "" {
		if !channelUUID.MatchString(v.ChannelID) {
			return nil, errSessionResponse
		}
		result["channelId"] = v.ChannelID
	}
	if v.DeviceID != "" {
		if !channelUUID.MatchString(v.DeviceID) || strings.TrimSpace(v.DeviceName) == "" {
			return nil, errSessionResponse
		}
		result["deviceId"], result["deviceName"] = v.DeviceID, v.DeviceName
	}
	return result, nil
}

func (s *runtimeSession) present(ns string, q sessionRequest, v sessionReply) (RuntimeResult, error) {
	result := outcome(v.Outcome)
	if v.RequestID != "" {
		if !channelUUID.MatchString(v.RequestID) || q.RequestID != "" && v.RequestID != q.RequestID {
			return nil, errSessionResponse
		}
		result["requestId"] = v.RequestID
	}
	resuming := q.Action == "continue" || q.Action == "cancel"
	diagnostic := q.Action == "ping" || q.Action == "readPing" || resuming
	switch v.Outcome {
	case "access_revoked", "authorization_required":
		return s.clearAccess("access_revoked")
	case "status", "sessions":
		if q.Action != v.Outcome || !v.SignedIn {
			return nil, errSessionResponse
		}
		result["signedIn"] = true
		if v.Account != "" {
			result["account"] = v.Account
		}
		if v.Outcome == "status" {
			if q.ContextKey == "" && v.SessionID != "" {
				return nil, errSessionResponse
			}
			addStatus(result, ns)
			if v.Inbound == "ready" {
				result["inbound"] = "ready"
			}
			if v.VoiceWakeCapable != nil {
				result["voiceWakeCapable"] = *v.VoiceWakeCapable
			}
			if v.BoxVoiceOnline != nil {
				result["boxVoiceOnline"] = *v.BoxVoiceOnline
			}
		} else {
			list := make([]RuntimeResult, 0, len(v.Sessions))
			for _, item := range v.Sessions {
				info, err := s.sessionInfo(ns, item)
				if err != nil {
					return nil, err
				}
				info["active"] = item.Active
				list = append(list, info)
			}
			sort.Slice(list, func(i, j int) bool { return list[i]["session"].(string) < list[j]["session"].(string) })
			result["sessions"] = list
		}
	case "connected":
		if (!resuming && q.Action != "connect") || !matchesSelection(q, v) {
			return nil, errSessionResponse
		}
		if v.RequestID == "" || !channelUUID.MatchString(v.ChannelID) || !channelUUID.MatchString(v.SessionID) || v.Device == nil || !v.Device.valid() || q.DeviceID != "" && v.Device.ID != q.DeviceID {
			return nil, errSessionResponse
		}
		result["device"], result["channelId"] = v.Device, v.ChannelID
		if v.VoiceWakeCapable != nil {
			result["voiceWakeCapable"] = *v.VoiceWakeCapable
		}
		if v.BoxVoiceOnline != nil {
			result["boxVoiceOnline"] = *v.BoxVoiceOnline
		}
	case "transfer_required":
		if (!resuming && q.Action != "connect") || !matchesSelection(q, v) || v.RequestID == "" {
			return nil, errSessionResponse
		}
		if !channelUUID.MatchString(v.Transfer) || v.SessionID == "" {
			return nil, errSessionResponse
		}
		if v.Effect != "move_session" || v.Device == nil || !v.Device.valid() ||
			v.DeviceID != v.Device.ID || v.DeviceName != v.Device.Name || (q.DeviceID != "" && q.DeviceID != v.DeviceID) {
			return nil, errSessionResponse
		}
		result["transfer"], result["device"], result["effect"] = v.Transfer, v.Device, v.Effect
		result["message"] = "Show this session, BOX name and deviceId. Moving it disconnects the previous conversation and replaces this conversation's assignment. Confirm this exact choice with the owner before using its transfer value."
	case "selection_required":
		if v.RequestID == "" || len(v.Devices) == 0 {
			return nil, errSessionResponse
		}
		seen := map[string]bool{}
		for _, d := range v.Devices {
			if !d.valid() || seen[d.ID] {
				return nil, errSessionResponse
			}
			seen[d.ID] = true
		}
		result["devices"] = v.Devices
	case "operation_required":
		if len(v.Operations) == 0 {
			return nil, errSessionResponse
		}
	case "no_devices":
		result["bindingUrl"] = s.origin + "/box"
	case "pending":
		if !diagnostic || v.RequestID == "" || !channelUUID.MatchString(v.ChannelID) || v.RetryAfterMs == 0 || v.RetryAfterMs > 600000 {
			return nil, errSessionResponse
		}
		result["retryAfterMs"] = v.RetryAfterMs
		result["channelId"] = v.ChannelID
	case "ok":
		if !diagnostic || v.RequestID == "" || !channelUUID.MatchString(v.ChannelID) || strings.TrimSpace(v.FirmwareVersion) == "" || v.UptimeMs == nil {
			return nil, errSessionResponse
		}
		result["channelId"], result["firmwareVersion"], result["uptimeMs"] = v.ChannelID, v.FirmwareVersion, *v.UptimeMs
	case "cancelled":
		result["mayHaveStarted"] = v.MayHaveStarted
	case "voice_settings":
		if !resuming && q.Action != "voiceSettings" {
			return nil, errSessionResponse
		}
		if _, err := presentVoiceSettings(v, result); err != nil {
			return nil, err
		}
	case "disconnected", "device_unavailable", "device_busy", "no_fresh_response", "expired", "confirmation_expired", "confirmation_cancelled", "already_sent":
	case "binding_required", "binding_conflict", "connect_required", "channel_required", "access_denied", "context_unverified", "request_not_found", "request_conflict", "invalid_request", "import_required", "authentication_required":
		return outcome(v.Outcome), nil
	default:
		return nil, errSessionResponse
	}
	if len(v.Operations) > 0 {
		if (v.Outcome != "operation_required" && v.Outcome != "status") || q.ContextKey == "" {
			return nil, errSessionResponse
		}
		for _, op := range v.Operations {
			if !channelUUID.MatchString(op.RequestID) || (op.Action != "connect" && op.Action != "disconnect" && op.Action != "ping" && op.Action != "voiceSettings") {
				return nil, errSessionResponse
			}
		}
		if v.Outcome == "operation_required" {
			return chooseOperation(v.Operations), nil
		}
		result["operations"] = v.Operations
	}
	if v.SessionID != "" {
		info, err := s.sessionInfo(ns, v.sessionView)
		if err != nil {
			return nil, err
		}
		for k, val := range info {
			result[k] = val
		}
	}
	return result, nil
}

func matchesSelection(q sessionRequest, v sessionReply) bool {
	return (q.Session == "" || q.Session == v.SessionID) &&
		(q.SelectionKey == "" || q.SelectionKey == v.SelectionKey)
}

func addStatus(result RuntimeResult, ns string) {
	restore := "automatic"
	switch ns {
	case "":
		restore = "unavailable"
	case `["terminal","shell"]`:
		restore = "shell"
	}
	result["restore"], result["availability"], result["inbound"] = restore, "unknown", "unsupported"
}
