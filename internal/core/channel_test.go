package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestUseChannelResponse(t *testing.T) {
	const key = "10000000-0000-8000-8000-000000000001"
	const box = "20000000-0000-4000-8000-000000000002"
	const channel = "30000000-0000-4000-8000-000000000003"
	const device = `{"deviceId":"` + box + `","name":"Studio"}`
	const other = `{"deviceId":"40000000-0000-4000-8000-000000000004","name":"Office"}`

	for _, tc := range []struct {
		name, selected, body, outcome string
		code                          int
	}{
		{"automatic", "", `{"outcome":"connected","device":` + device + `,"channelId":"` + channel + `"}`, "connected", 200},
		{"explicit", box, `{"outcome":"connected","device":` + device + `,"channelId":"` + channel + `"}`, "connected", 200},
		{"unowned", box, `{"outcome":"access_denied","device":` + other + `}`, "access_denied", 403},
		{"empty", "", `{"outcome":"no_devices"}`, "no_devices", 200},
		{"choose", "", `{"outcome":"selection_required","devices":[` + device + `,` + other + `]}`, "selection_required", 200},
		{"different box", box, `{"outcome":"connected","device":` + other + `,"channelId":"` + channel + `"}`, "", 200},
		{"missing channel", "", `{"outcome":"connected","device":` + device + `}`, "", 200},
		{"unexpected success", "", `{"outcome":"no_devices"}`, "", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				var fields map[string]string
				if request.URL.Path != ChannelUsePath || json.NewDecoder(request.Body).Decode(&fields) != nil || fields["channelKey"] != key {
					t.Error("invalid channel request")
				}
				delete(fields, "channelKey")
				if tc.selected != "" && fields["deviceId"] == tc.selected {
					delete(fields, "deviceId")
				} else if tc.selected != "" {
					t.Error("missing selected device")
				}
				if len(fields) != 0 {
					t.Error("unexpected request fields")
				}
				w.WriteHeader(tc.code)
				w.Write([]byte(tc.body))
			}))
			defer server.Close()
			result, err := UseChannel(context.Background(), server.Client(), key, tc.selected,
				func(ctx context.Context, path string, body []byte) (*http.Request, error) {
					return http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, bytes.NewReader(body))
				})
			if (err == nil) != (tc.outcome != "") || result.Outcome != tc.outcome {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if tc.outcome == "access_denied" && (result.Device != nil || len(result.Devices) > 0 || result.ChannelID != "") {
				t.Error("unowned device details returned")
			}
		})
	}
}
