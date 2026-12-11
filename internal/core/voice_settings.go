package core

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

type SessionVoiceView struct {
	SessionID          string `json:"sessionId"`
	VoiceProgress      string `json:"voiceProgress"`
	MidWorkPolicy      string `json:"midWorkPolicy"`
	ProgressCooldownMs int    `json:"progressCooldownMs"`
	UpdatedBy          string `json:"updatedBy"`
}

type DeviceVoiceView struct {
	DeviceID          string  `json:"deviceId"`
	DesiredWordID     string  `json:"desiredWordId"`
	ReportedWordID    *string `json:"reportedWordId,omitempty"`
	ReportedSha256Hex *string `json:"reportedSha256Hex,omitempty"`
	ActivationMode    string  `json:"activationMode"`
	FollowUpWindowMs  int     `json:"followUpWindowMs"`
}

type DesiredWakeWordView struct {
	WordID      string `json:"wordId"`
	DisplayName string `json:"displayName"`
	Version     string `json:"version"`
	Sha256      string `json:"sha256,omitempty"`
}

type WakeWordCatalogView struct {
	WordID          string `json:"wordId"`
	DisplayName     string `json:"displayName"`
	Version         string `json:"version"`
	Sha256Hex       string `json:"sha256Hex"`
	SizeBytes       int    `json:"sizeBytes"`
	ThresholdScaled int    `json:"thresholdScaled"`
	IsDefault       bool   `json:"isDefault"`
}

func validateVoiceSettingsRequest(q RuntimeRequest) bool {
	ctrl := VoiceSessionControl{
		RequestID:     q.RequestID,
		DeviceID:      q.DeviceID,
		VoiceProgress: VoiceProgressMode(q.VoiceProgress),
		MidWorkPolicy: MidWorkPolicy(q.MidWorkPolicy),
		WakeWordID:    q.WakeWordID,
	}
	return ctrl.Validate() == nil
}

func presentVoiceSettings(v sessionReply, result RuntimeResult) (RuntimeResult, error) {
	if v.RequestID == "" || !channelUUID.MatchString(v.DeviceID) {
		return nil, errSessionResponse
	}
	result["deviceId"] = v.DeviceID
	result["voiceWakeCapable"] = v.VoiceWakeCapable
	if v.SessionVoice != nil {
		if !ValidVoiceProgressMode(VoiceProgressMode(v.SessionVoice.VoiceProgress)) ||
			!ValidMidWorkPolicy(MidWorkPolicy(v.SessionVoice.MidWorkPolicy)) {
			return nil, errSessionResponse
		}
		result["sessionVoice"] = v.SessionVoice
	}
	if v.DeviceVoice != nil {
		result["deviceVoice"] = v.DeviceVoice
	}
	if v.DesiredWakeWord != nil {
		if !ValidWakeWordID(v.DesiredWakeWord.WordID) {
			return nil, errSessionResponse
		}
		result["desiredWakeWord"] = v.DesiredWakeWord
	}
	if len(v.WakeWords) > 0 {
		result["wakeWords"] = v.WakeWords
	}
	return result, nil
}

// VoiceBridgeTLSConfig extracts any custom RootCAs configured on Runtime's HTTP transport.
func (r *Runtime) VoiceBridgeTLSConfig() *tls.Config {
	if r.client == nil {
		return nil
	}
	if tr, ok := r.client.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
		return tr.TLSClientConfig.Clone()
	}
	return nil
}

// VoiceBridgeEndpoint converts https://<host> to wss://<host>/connector/v1/voice/bridge.
func (r *Runtime) VoiceBridgeEndpoint() string {
	if strings.HasPrefix(r.origin, "https://") {
		return "wss://" + strings.TrimPrefix(r.origin, "https://") + ConnectorVoiceWSPath
	}
	if strings.HasPrefix(r.origin, "http://") {
		return "ws://" + strings.TrimPrefix(r.origin, "http://") + ConnectorVoiceWSPath
	}
	return r.origin + ConnectorVoiceWSPath
}

// LoadVoiceBridgeState authenticates using the local installation profile and enumerates bound sessions for the target platform.
func (r *Runtime) LoadVoiceBridgeState(ctx context.Context, platform string) (VoiceBridgeAuth, []BridgeSessionBinding, error) {
	db, err := OpenRoutes(ctx)
	if err != nil {
		return VoiceBridgeAuth{}, nil, err
	}
	defer db.Close()

	s := runtimeSession{Runtime: r, db: db}
	if err := s.load(ctx); err != nil {
		return VoiceBridgeAuth{}, nil, err
	}
	if s.p.Token.GrantID == "" {
		return VoiceBridgeAuth{}, nil, ErrVoiceAuthRevoked
	}
	authRes, err := s.ensureAccess(ctx)
	if err != nil {
		return VoiceBridgeAuth{}, nil, err
	}
	if authRes["outcome"] != "authorized" {
		if authRes["outcome"] == "access_revoked" {
			return VoiceBridgeAuth{}, nil, ErrVoiceAuthRevoked
		}
		return VoiceBridgeAuth{}, nil, errors.New("profile authorization required before starting voice-bridge")
	}

	auth := VoiceBridgeAuth{
		BearerToken: s.p.Token.AccessToken,
		PrivateKey:  s.p.Key,
		KeyID:       s.p.KeyID,
	}

	rows, err := db.QueryContext(ctx,
		`SELECT namespace, native, channel_key FROM conversations WHERE origin=? AND installation=? AND fingerprint=?`,
		s.origin, s.p.ID, s.fingerprint,
	)
	if err != nil {
		return auth, nil, err
	}
	type localRoute struct {
		ns, native, contextKey string
	}
	var routes []localRoute
	for rows.Next() {
		var item localRoute
		if err := rows.Scan(&item.ns, &item.native, &item.contextKey); err != nil {
			rows.Close()
			return auth, nil, err
		}
		var pair []string
		if json.Unmarshal([]byte(item.ns), &pair) == nil && len(pair) == 2 {
			if platform != "" && pair[0] != platform {
				continue
			}
		}
		routes = append(routes, item)
	}
	rows.Close()

	var bindings []BridgeSessionBinding
	for _, rt := range routes {
		srcKey, err := s.source(rt.ns)
		if err != nil || srcKey == "" {
			continue
		}
		body, _ := json.Marshal(sessionRequest{
			sessionAddress: sessionAddress{SourceKey: srcKey, ContextKey: rt.contextKey},
			Action:         "status",
		})
		reply, err := s.postSessions(ctx, body)
		if err != nil || reply.Outcome != "status" || reply.SessionID == "" {
			continue
		}
		bindings = append(bindings, BridgeSessionBinding{
			SessionID:        reply.SessionID,
			SourceKey:        srcKey,
			ContextKey:       rt.contextKey,
			ConversationID:   rt.native,
			VoiceWakeCapable: true,
		})
	}
	return auth, bindings, nil
}
