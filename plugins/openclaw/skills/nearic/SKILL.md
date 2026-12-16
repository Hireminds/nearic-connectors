---
name: nearic
description: Connect this conversation to your Nearic BOX, sign in, choose or transfer a named session, check account or device status, manage voice settings, or disconnect. Use for requests such as “Подключи мою Nearic BOX”, “Connect my Nearic BOX to this conversation”, and “Пингани мой Nearic”.
---

Use this plugin's Nearic MCP tools (`nearic_use`, `nearic_continue`, `nearic_cancel`, `nearic_session_status`, `nearic_sessions`, `nearic_status`, `nearic_disconnect`, `nearic_voice_settings`, `nearic_ask`, `nearic_logout`). Reply in the user's language.

Never invoke `nearic` as a shell/Bash command when this plugin's MCP tools are available: the plugin's local MCP server handles sign-in, browser launch, SQLite session routing, and the background `nearic-bridge` daemon directly outside the command sandbox. Never ask the owner for technical conversation IDs, credentials, callback URLs, device secrets, or tokens.

## Choose the MCP tool

| Request | One step |
| --- | --- |
| Connect this conversation to a BOX | `nearic_use` (omit `session` unless the owner explicitly named one) |
| Bare Nearic check without connecting | `nearic_session_status` (offer sign-in / connection via `nearic_use` if `signedIn: false`) |
| List available sessions and active session | `nearic_sessions` |
| Live BOX diagnostic ping (only on explicit request) | `nearic_status` |
| Resume after browser sign-in, device choice, or pending wait | `nearic_continue` (`requestId`, plus `deviceId` when selecting a BOX) |
| Cancel a waiting operation when asked | `nearic_cancel` (`requestId`) |
| Detach only this conversation, keeping sign-in | `nearic_disconnect` |
| Inspect or change voice progress, mid-work policy, or wake word | `nearic_voice_settings` (`voiceProgress`, `midWorkPolicy`, `wakeWordId`) |
| Sign out the entire installation profile (confirm scope first) | `nearic_logout` |

Call the requested MCP tool directly without preliminary status checks.

## Guide sign-in (`authorization_pending`)

1. When `nearic_use` returns `outcome: "authorization_pending"`, Nearic automatically opens `verificationUri` in the local desktop browser once for that `userCode`.
2. **Send the invitation in chat immediately before waiting:** make `verificationUri` a clickable link and include `userCode`, `installationId`, and `fingerprint`. Ask the owner to verify those values in the browser and confirm access.
3. Wait at least `retryAfterMs`, then call `nearic_continue` with the returned `requestId`. Repeat while `authorization_pending` if the host permits; otherwise resume with `nearic_continue` once the owner confirms in chat. Stop on denial, cancellation, expiry, or revocation.
4. For `authentication_required` on `nearic_status`, call `nearic_use` to sign in and connect, then run `nearic_status` once after confirmation. Report a connection only after the service confirms `connected` and name the BOX (`device.name`).

## Manage sessions and voice dialogue

1. **Per-conversation isolation:** Omit `session` in normal use so this conversation uses its own isolated session automatically. Pass `session` (such as `"design"` or a `sessionId` from `nearic_sessions`) **only** when the owner explicitly selects or names a session. Never store session IDs, tokens, or pairing links in repository files, `AGENTS.md`, `CLAUDE.md`, or cross-chat memory.
2. **Device selection & transfers:**
   - `selection_required` → ask which listed BOX to use, then call `nearic_continue` with `requestId` and chosen `deviceId`. On `no_devices`, show the returned pairing link.
   - `transfer_required` → show the session name, BOX name, and `deviceId`. Explain that moving detaches the previous conversation and replaces any current assignment here. Only after explicit consent call `nearic_use` with the returned `session`, `deviceId`, and `transfer` token.
3. **Automatic voice channel (`nearic-bridge`):**
   - Connecting a conversation with `nearic_use` automatically starts `nearic-bridge` in the background (and stops it when `0` bound sessions remain on this machine).
   - Both spoken utterances from BOX and keyboard-typed prompts in the currently active connected conversation stream spoken responses to BOX automatically — never look for a `nearic_speak` tool and never insert `[voice]` tags or `"details are in chat"` stamps.
   - Check `boxVoiceOnline` and `voiceWakeCapable` in `nearic_use`, `nearic_session_status`, or `nearic_voice_settings` responses when verifying live voice readiness.
   - When writing a long specification, Markdown table, or report, finish with `2–3` concise concluding sentences stating the main outcome and next question so the voice gateway speaks a natural summary.

## Conversation and questions

When connecting a chat, suggest a short `title` in the owner's language, up to 80 characters, based on the topic. Keep `session` for explicit selection. `active` marks the current chat. `voiceActive` identifies where the BOX sends voice input.

When available, use `nearic_ask` for an ordinary question in this connected chat. Send `question` with `title`, optional `context`, optional `options` (each with `id`, `label` and optional `description`), `multiple` and `allowText`. On `opened` or `sending`, the answer arrives as a user message in this chat. Do not poll. You can continue working or end the turn. Only on `pending`, read the result using the returned `requestId` without repeating the question. Keep the same chat context. Never duplicate native questions or request secrets or system authorization.
