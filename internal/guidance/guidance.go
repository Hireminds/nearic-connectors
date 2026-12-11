// Package guidance adds client-specific recovery steps to runtime responses.
package guidance

import "github.com/Hireminds/nearic-connectors/internal/core"

func Native(q core.RuntimeRequest, r core.RuntimeResult) core.RuntimeResult {
	return describe(q, r, "nearic_use", "nearic_continue with its requestId")
}

func CLI(q core.RuntimeRequest, r core.RuntimeResult) core.RuntimeResult {
	return describe(q, r, "the same Nearic executable with connect --json", "continue --request-id ID --json on that executable (replace ID with the returned requestId)")
}

func describe(q core.RuntimeRequest, r core.RuntimeResult, connect, resume string) core.RuntimeResult {
	if r["outcome"] == "installation_unavailable" && r["message"] == nil {
		r["message"] = "Nearic could not access the local installation profile. Sign-in state is unknown. Check profile access on the execution host."
	}
	r = applyVoiceGuidance(q, r, connect)
	// A resumed operation may already have reached the BOX.
	if q.Action != "ping" || q.RequestID != "" || r["requestId"] != nil {
		return r
	}
	switch r["outcome"] {
	case "authentication_required":
		r["message"] = "Sign in to Nearic. No ping was sent. Start " + connect + " in this conversation. On authorization_pending show the verificationUri link, userCode, installationId and fingerprint for approval. Resume with " + resume + ". Ping the requested BOX once connected."
	case "connect_required":
		r["message"] = "This conversation needs a BOX connection. No ping was sent. Ask the owner before reconnecting a detached conversation. With approval, start " + connect + " here to reuse saved access and then ping the requested BOX once."
	}
	return r
}
