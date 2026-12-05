package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

const runtimeScope = "nearic:channel:ping"
const runtimeClient = "nearic-pilot"

type runtimeLogin struct {
	ID, Code          string
	ExchangeUncertain bool
	Prompt            DevicePrompt
	Next              time.Time
	Interval          time.Duration
}

func (s *runtimeSession) form(ctx context.Context, endpoint string, params url.Values, secret string) (*http.Request, error) {
	return SignRequest(ctx, endpoint, "application/x-www-form-urlencoded", []byte(params.Encode()), s.p.Key, s.p.KeyID, secret)
}

func (s *runtimeSession) oauth(id string) (*DeviceAuthorizationClient, error) {
	return NewDeviceAuthorizationClient(DeviceAuthorizationConfig{
		AuthorizationEndpoint: s.origin + "/oauth/device/code",
		TokenEndpoint:         s.origin + "/oauth/token",
		ClientID:              runtimeClient, Scope: runtimeScope,
		PrepareTokenRequest: func(ctx context.Context, endpoint string, params url.Values) (*http.Request, error) {
			secret := params.Get("device_code")
			if secret == "" {
				secret = params.Get("refresh_token")
			}
			params.Set("request_id", id)
			return s.form(ctx, endpoint, params, secret)
		},
	}, s.client)
}

var safeCode = regexp.MustCompile(`^[A-Za-z0-9 -]{1,32}$`)

func (s *runtimeSession) startLogin(ctx context.Context) error {
	id := NewOperationID()
	client, err := s.oauth(id)
	if err != nil {
		return err
	}
	values := url.Values{
		"client_id": {runtimeClient}, "scope": {runtimeScope},
		"installation_id": {s.p.ID}, "key_id": {s.p.KeyID},
		"installation_public_key":      {s.public},
		"installation_key_fingerprint": {s.fingerprint},
	}
	req, err := s.form(ctx, client.config.AuthorizationEndpoint, values, s.fingerprint)
	if err != nil {
		return err
	}
	a, err := client.start(ctx, values, req)
	if err != nil {
		return err
	}
	p := a.Prompt()
	if p.VerificationURI != s.origin+"/oauth/device" || !safeCode.MatchString(p.UserCode) {
		return ErrInvalidDeviceAuthorizationResponse
	}
	if p.VerificationURIComplete != "" && p.VerificationURIComplete != p.VerificationURI+"?user_code="+url.QueryEscape(p.UserCode) {
		return ErrInvalidDeviceAuthorizationResponse
	}
	s.p.Pending = &runtimeLogin{ID: id, Code: a.deviceCode, Prompt: p, Next: time.Now().Add(a.interval), Interval: a.interval}
	return s.save()
}

func (s *runtimeSession) invitation() RuntimeResult {
	a := s.p.Pending
	link := a.Prompt.VerificationURIComplete
	if link == "" {
		link = a.Prompt.VerificationURI
	}
	return RuntimeResult{
		"outcome": "authorization_pending", "verificationUri": link, "userCode": a.Prompt.UserCode,
		"installationId": s.p.ID, "fingerprint": s.fingerprint,
		"retryAfterMs": max(1, time.Until(a.Next).Milliseconds()), "expiresAt": a.Prompt.ExpiresAt,
	}
}

func (s *runtimeSession) clearAccess(reason string) (RuntimeResult, error) {
	// Terminate all waiters for this installation before another account can enter.
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`UPDATE runtime_actions
 SET finished=1,data=json_set(data,'$.Result',json_object('outcome',?))
 WHERE finished=0 AND route IN
 (SELECT channel_key FROM conversations WHERE origin=? AND installation=?)`, reason, s.origin, s.p.ID)
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec(`UPDATE local_sessions SET owner=NULL,generation=? WHERE owner IN (SELECT channel_key FROM conversations WHERE origin=? AND installation=?)`, NewOperationID(), s.origin, s.p.ID); err != nil {
		return nil, err
	}
	s.p.Pending = nil
	s.p.Token = DeviceAccessToken{}
	s.p.Rotation = ""
	// The service binds an installation to its original account even after
	// revocation. Explicit logout must allow enrollment by another owner.
	if reason == "logged_out" {
		s.p, err = newProfile()
		if err != nil {
			return nil, err
		}
	}
	data, err := json.Marshal(s.p)
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec("UPDATE runtime_profile SET data=? WHERE origin=?", data, s.origin); err != nil {
		return nil, err
	}
	return outcome(reason), tx.Commit()
}

func (s *runtimeSession) accept(t DeviceAccessToken) (RuntimeResult, error) {
	if t.GrantID == "" || t.TokenType != "Bearer" || t.Scope != runtimeScope || t.RefreshToken == "" || t.AccessToken == "" || t.RefreshToken == t.AccessToken || t.ExpiresIn <= 0 {
		return nil, ErrInvalidDeviceAuthorizationResponse
	}
	if s.p.Token.GrantID != "" && (s.p.Token.GrantID != t.GrantID || s.p.Token.RefreshToken == t.RefreshToken) {
		return nil, ErrInvalidDeviceAuthorizationResponse
	}
	s.p.Token = t
	s.p.Expires = time.Now().Add(t.ExpiresIn)
	s.p.Rotation = ""
	s.p.Pending = nil
	return outcome("authorized"), s.save()
}

func (s *runtimeSession) authorize(ctx context.Context) (RuntimeResult, error) {
	if s.p.Token.GrantID != "" {
		if s.p.Rotation == "" && time.Until(s.p.Expires) > time.Minute {
			return outcome("authorized"), nil
		}
		if s.p.Rotation == "" {
			s.p.Rotation = NewOperationID()
			if err := s.save(); err != nil {
				return nil, err
			}
		}
		client, err := s.oauth(s.p.Rotation)
		if err != nil {
			return nil, err
		}
		t, err := client.Refresh(ctx, s.p.Token.RefreshToken)
		if errors.Is(err, ErrDeviceAuthorizationDenied) {
			return s.clearAccess("access_revoked")
		}
		if err != nil {
			return nil, err
		}
		return s.accept(t)
	}
	if s.p.Pending == nil {
		if err := s.startLogin(ctx); err != nil {
			return nil, err
		}
	}
	a := s.p.Pending
	if !time.Now().Before(a.Prompt.ExpiresAt) {
		if a.ExchangeUncertain {
			return s.clearAccess("check_owner_access")
		}
		return s.clearAccess("authorization_expired")
	}
	if time.Now().Before(a.Next) {
		return s.invitation(), nil
	}
	client, err := s.oauth(a.ID)
	if err != nil {
		return nil, err
	}
	// If the process exits after the server issues a grant, the owner
	// must still be able to locate it after the device code expires.
	uncertain := a.ExchangeUncertain
	a.ExchangeUncertain = true
	a.Next = time.Now().Add(a.Interval)
	if err = s.save(); err != nil {
		return nil, err
	}
	var response deviceTokenResponse
	status, err := client.postToken(ctx, url.Values{"client_id": {runtimeClient}, "grant_type": {deviceCodeGrantType}, "device_code": {a.Code}}, &response)
	if err != nil {
		return nil, err
	}
	if status == 200 && response.Error == "" {
		t, err := client.parseToken(response)
		if err != nil {
			return nil, err
		}
		return s.accept(t)
	}
	if status != 400 {
		return nil, ErrInvalidDeviceAuthorizationResponse
	}
	switch response.Error {
	case "slow_down":
		a.Interval = delayedPoll(a.Interval, slowDownIncrement)
	case "authorization_pending":
	case "expired_token":
		if uncertain {
			return s.clearAccess("check_owner_access")
		}
		return s.clearAccess("authorization_expired")
	case "access_denied", "invalid_grant":
		if uncertain && response.Error == "invalid_grant" {
			return s.clearAccess("check_owner_access")
		}
		return s.clearAccess("access_denied")
	default:
		return nil, ErrInvalidDeviceAuthorizationResponse
	}
	a.ExchangeUncertain = false
	a.Next = time.Now().Add(a.Interval)
	return s.invitation(), s.save()
}

func (s *runtimeSession) ownerNotice() RuntimeResult {
	return RuntimeResult{"outcome": "check_owner_access", "installationId": s.p.ID, "fingerprint": s.fingerprint,
		"message": fmt.Sprintf("Откройте %s/oauth/device и раздел «Доступ Nearic CLI». Сверьте установку %s и отпечаток %s. Если разрешение выдано, откройте «Управлять доступом» и отзовите ненужный доступ.", s.origin, s.p.ID, s.fingerprint)}
}
