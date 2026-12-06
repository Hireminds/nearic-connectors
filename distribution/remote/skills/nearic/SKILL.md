---
name: nearic
description: Connect this conversation to the owner's Nearic BOX, see the current account and session, choose a BOX, manage sessions, or check live connectivity.
---

Use this plugin's Nearic MCP tools. The host supplies the conversation address on each call. Never ask for, guess, save, or pass a chat ID, credential, or transport session ID. Never switch to a local executable, another account, or the last active chat to recover a missing route.

## First action and sign-in

Call the requested tool directly. No preliminary status check is required. For a bare Nearic invocation, offer to connect this chat. For an explicit connection request, call `nearic_use`. For a live check, call `nearic_status`.

If the host needs authorization or the tool reports `authentication_required`, immediately offer the host's **Connect Nearic** sign-in action. Use the actual authorization prompt or link supplied by the host. If absent, guide the owner to the Nearic connection control in this client. Never construct a login URL or ask for a callback, password, code, or token. Wait for browser consent. Resume the original action in this conversation once, checking whether the host already resumed it. A declined, expired, cancelled, or revoked grant stops the request.

On `context_unverified`, explain that the client did not provide a verifiable conversation address. Stop the addressed operation. A new login alone cannot supply that address. Report network failures separately. A missing address or failed request says nothing about BOX availability.

## Actions

- `nearic_session_status` reads account and conversation state without contacting the BOX. Offer sign-in if signed out. A request to see the account never authorizes a new assignment.
- `nearic_sessions` lists sessions. Use a session selector only when the owner chooses one. Normal subsequent calls need no selector.
- `nearic_use` connects here. On `no_devices`, offer the supplied pairing link. On `selection_required`, ask which listed BOX to use, then continue with its returned device ID. Do not silently replace a missing BOX.
- On `transfer_required`, explain which existing conversation loses its assignment. Only after explicit consent repeat the same selection with the returned transfer challenge. Keep this decision private and specific to the stated move. If it expires or conflicts, ask again.
- `nearic_continue` resumes a pending operation here. Use its returned request ID when supplied, respect retry timing and ask which operation if ambiguous. Never issue a second diagnostic just to recover a missing answer.
- `nearic_cancel` stops a waiting operation on request. If already sent, the device may still run it.
- `nearic_disconnect` disconnects this conversation only. On `connect_required` after an explicit disconnect or transfer, ask before reconnecting unless the owner already requested connection.
- `nearic_logout` affects every conversation using this connection. Explain the scope and require the owner's explicit decision. Report whether the service confirmed revocation. Removing the host's OAuth entry is a separate client action.
- `nearic_status` requests a live response only for explicit diagnostics. If a new conversation needs connection, guide connection here and finish that check after consent and any selection. Report firmware and uptime only from the successful requested response. Distinguish silence, offline, timeout and access denial. A successful connection or silent ping does not prove incoming delivery or change voice routing.
