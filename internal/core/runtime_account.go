package core

import (
	"context"
	"encoding/json"
	"net/http"
)

// Read the owner only on an explicit account request. Never infer identity
// from the browser session or cache it across grant changes.
func (s *runtimeSession) account(ctx context.Context) (RuntimeResult, error) {
	if s.p.Token.GrantID == "" {
		return RuntimeResult{"outcome": "account", "signedIn": false}, nil
	}
	auth, err := s.authorize(ctx)
	if err != nil || auth["outcome"] != "authorized" {
		return auth, err
	}
	req, err := s.signed(ctx, "/connector/v1/account", []byte("{}"))
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := readConnectorResponse(resp.Body)
	if err != nil {
		return nil, err
	}
	var profile struct {
		Outcome            string
		ProfileShared      *bool
		Email, DisplayName *string
	}
	if json.Unmarshal(data, &profile) != nil {
		return nil, ErrInvalidChannelResponse
	}
	if resp.StatusCode == http.StatusForbidden {
		switch profile.Outcome {
		case "access_revoked":
			return s.clearAccess(profile.Outcome)
		case "access_denied", "context_unverified":
			return outcome(profile.Outcome), nil
		}
	}
	if resp.StatusCode != http.StatusOK || profile.Outcome != "ok" || profile.ProfileShared == nil {
		return nil, ErrInvalidChannelResponse
	}
	result := RuntimeResult{"outcome": "account", "signedIn": true, "profileShared": *profile.ProfileShared, "email": nil, "displayName": nil}
	if *profile.ProfileShared {
		if profile.Email != nil {
			result["email"] = *profile.Email
		}
		if profile.DisplayName != nil {
			result["displayName"] = *profile.DisplayName
		}
	}
	return result, nil
}
