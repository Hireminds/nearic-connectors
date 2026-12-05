package core

import (
	"context"
	"encoding/json"
	"net/http"
)

const channelCheckPath = "/connector/v1/channels/check"

// Check is read-only even after a BOX reset. Only an explicit new operation
// can call UseChannel and establish a route.
func (s *runtimeSession) check(ctx context.Context, a *runtimeAction) (ChannelResult, error) {
	fields := map[string]string{"channelKey": a.Key}
	if a.Channel != "" {
		fields["deviceId"] = a.Device
		fields["channelId"] = a.Channel
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return ChannelResult{}, err
	}
	req, err := s.signed(ctx, channelCheckPath, body)
	if err != nil {
		return ChannelResult{}, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return ChannelResult{}, err
	}
	defer resp.Body.Close()
	data, err := readConnectorResponse(resp.Body)
	if err != nil {
		return ChannelResult{}, err
	}
	var result ChannelResult
	if json.Unmarshal(data, &result) != nil {
		return ChannelResult{}, ErrInvalidChannelResponse
	}
	if resp.StatusCode == http.StatusUnauthorized && result.Outcome == "authorization_required" {
		return ChannelResult{Outcome: "access_revoked"}, nil
	}
	if resp.StatusCode == http.StatusForbidden {
		switch result.Outcome {
		case "access_revoked", "access_denied", "context_unverified":
			return ChannelResult{Outcome: result.Outcome}, nil
		}
	}
	if resp.StatusCode != http.StatusOK {
		return ChannelResult{}, ErrInvalidChannelResponse
	}
	if a.Channel != "" {
		if result.Outcome != "connected" || result.ChannelID != a.Channel || result.Device == nil || !result.Device.valid() || result.Device.ID != a.Device {
			return ChannelResult{}, ErrInvalidChannelResponse
		}
		return result, nil
	}
	if result.Outcome != "ok" || result.Devices == nil {
		return ChannelResult{}, ErrInvalidChannelResponse
	}
	seen := make(map[string]bool)
	for _, device := range result.Devices {
		if !device.valid() || seen[device.ID] {
			return ChannelResult{}, ErrInvalidChannelResponse
		}
		seen[device.ID] = true
	}
	return result, nil
}

func (s *runtimeSession) choose(ctx context.Context, a *runtimeAction, devices []ChannelDevice) (RuntimeResult, error) {
	if len(devices) == 0 {
		return s.finish(a, RuntimeResult{"outcome": "no_devices", "bindingUrl": s.origin + "/box"})
	}
	if a.Device == "" {
		channels, err := ChannelsFor(ctx, s.db, a.Key, a.Grant, "")
		if err != nil {
			return nil, err
		}
		owned := make(map[string]bool, len(devices))
		for _, device := range devices {
			owned[device.ID] = true
		}
		var available []string
		for _, channel := range channels {
			if owned[channel.Device.ID] {
				available = append(available, channel.Device.ID)
			}
		}
		if len(available) == 1 {
			a.Device = available[0]
		}
		if len(available) == 0 && len(channels) > 0 {
			return s.finish(a, outcome("access_denied"))
		}
		if len(available) == 0 && len(devices) == 1 {
			a.Device = devices[0].ID
		}
	}
	if a.Device == "" {
		return RuntimeResult{"outcome": "selection_required", "devices": devices, "requestId": a.ID}, nil
	}
	for _, device := range devices {
		if device.ID == a.Device {
			return nil, nil
		}
	}
	return s.finish(a, outcome("access_denied"))
}
