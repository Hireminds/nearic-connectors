package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

const ChannelUsePath = "/connector/v1/channels/use"

var channelUUID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
var ErrInvalidChannelResponse = errors.New("invalid Nearic channel response")

type ChannelDevice struct {
	ID   string `json:"deviceId"`
	Name string `json:"name"`
}

type ChannelResult struct {
	Outcome   string          `json:"outcome"`
	ChannelID string          `json:"channelId,omitempty"`
	Device    *ChannelDevice  `json:"device,omitempty"`
	Devices   []ChannelDevice `json:"devices,omitempty"`
}

func (device ChannelDevice) valid() bool {
	return channelUUID.MatchString(device.ID) && strings.TrimSpace(device.Name) != ""
}

// UseChannel opens a conversation channel without changing the device's active
// binding. Repeating the same key under the same grant is safe after a lost reply.
func UseChannel(ctx context.Context, client *http.Client, key, deviceID string,
	sign func(context.Context, string, []byte) (*http.Request, error),
) (ChannelResult, error) {
	if !channelUUID.MatchString(key) || (deviceID != "" && !channelUUID.MatchString(deviceID)) || sign == nil {
		return ChannelResult{}, errors.New("invalid Nearic channel request")
	}
	body, err := json.Marshal(struct {
		Key    string `json:"channelKey"`
		Device string `json:"deviceId,omitempty"`
	}{key, deviceID})
	if err != nil {
		return ChannelResult{}, err
	}
	req, err := sign(ctx, ChannelUsePath, body)
	if err != nil {
		return ChannelResult{}, err
	}
	if req == nil || req.Method != http.MethodPost || !validHTTPSURL(req.URL) {
		return ChannelResult{}, errors.New("invalid Nearic channel endpoint")
	}
	resp, err := newConnectorHTTPClient(client).Do(req)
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
	// Strip unrelated fields from denials. Only return server-confirmed choices.
	if resp.StatusCode != http.StatusOK {
		switch result.Outcome {
		case "invalid_request", "access_denied", "access_revoked", "context_unverified", "authorization_required":
			if resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403 {
				return ChannelResult{Outcome: result.Outcome}, nil
			}
		}
		return ChannelResult{}, ErrInvalidChannelResponse
	}
	switch result.Outcome {
	case "connected":
		if channelUUID.MatchString(result.ChannelID) && result.Device != nil && result.Device.valid() &&
			(deviceID == "" || result.Device.ID == deviceID) && len(result.Devices) == 0 {
			return result, nil
		}
	case "no_devices":
		if deviceID == "" && result.ChannelID == "" && result.Device == nil && len(result.Devices) == 0 {
			return ChannelResult{Outcome: result.Outcome}, nil
		}
	case "selection_required":
		if deviceID == "" && result.ChannelID == "" && result.Device == nil && len(result.Devices) > 1 {
			seen := make(map[string]bool, len(result.Devices))
			for _, device := range result.Devices {
				if !device.valid() || seen[device.ID] {
					return ChannelResult{}, ErrInvalidChannelResponse
				}
				seen[device.ID] = true
			}
			return result, nil
		}
	}
	return ChannelResult{}, ErrInvalidChannelResponse
}
