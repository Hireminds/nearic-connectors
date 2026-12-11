package guidance

import "github.com/Hireminds/nearic-connectors/internal/core"

func applyVoiceGuidance(q core.RuntimeRequest, r core.RuntimeResult, connect string) core.RuntimeResult {
	if q.Action != "voiceSettings" {
		return r
	}
	switch r["outcome"] {
	case "connect_required":
		r["message"] = "Voice session settings require an active BOX connection in this conversation. Connect first using " + connect + ", then apply voice settings."
	case "voice_settings":
		if capable, ok := r["voiceWakeCapable"].(bool); ok && !capable && r["message"] == nil {
			r["message"] = "Voice settings saved. To receive spoken utterances from BOX when idle, keep `nearic voice-bridge` running on the execution host (or use a personal OpenClaw Gateway)."
		}
	}
	return r
}
