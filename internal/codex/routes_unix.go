//go:build linux || darwin

package codex

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

func (s *boundClient) channelOperation(ctx context.Context, call verifiedOperation) toolsResult {
	unavailable := toolsResult{Outcome: "installation_unavailable"}
	db, err := core.OpenRoutes(ctx)
	if err != nil {
		return unavailable
	}
	defer db.Close()
	a := core.RouteAddress{Origin: s.Origin, Installation: s.InstallationID, Fingerprint: s.access.Fingerprint, Namespace: call.namespace, Native: call.thread}
	device := call.args["deviceId"]
	key, err := a.Key(ctx, db, call.name == use)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return unavailable
	}
	if call.name == use {
		result, err := core.UseChannel(ctx, s.http, key, device, func(ctx context.Context, path string, body []byte) (*http.Request, error) {
			return s.signed(ctx, path, body, s.key, s.access.Token)
		})
		if err != nil {
			return toolsResult{Outcome: exchangeFailure(ctx, err)}
		}
		if result.Outcome == "connected" {
			if err := core.RememberChannel(ctx, db, key, s.access.ID, result); err != nil {
				if errors.Is(err, core.ErrInvalidChannelResponse) {
					return toolsResult{Outcome: "invalid_service_response"}
				}
				return unavailable
			}
		}
		return toolsResult{Outcome: result.Outcome, ChannelID: result.ChannelID, Device: result.Device, Devices: result.Devices}
	}
	channels, err := core.ChannelsFor(ctx, db, key, s.access.ID, device)
	if err != nil {
		return unavailable
	}
	switch len(channels) {
	case 0:
		if call.legacyStatus && device != "" {
			return s.status(ctx, device, "", call.args["requestId"])
		}
		return toolsResult{Outcome: "channel_required", Message: "Open a channel in this conversation with nearic_use or nearic init."}
	case 1:
		c := channels[0]
		return s.status(ctx, c.Device.ID, c.ID, call.args["requestId"])
	default:
		choices := make([]core.ChannelDevice, 0, len(channels))
		for _, c := range channels {
			choices = append(choices, c.Device)
		}
		return toolsResult{Outcome: "selection_required", Devices: choices}
	}
}
