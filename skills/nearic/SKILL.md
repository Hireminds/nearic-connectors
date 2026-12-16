---
name: nearic
description: Use Nearic CLI to connect this conversation to a Nearic BOX, sign in, choose or transfer a session, check account or device status, continue a request, handle voice turns, or disconnect. Use for requests such as “Подключи мою Nearic BOX” and “Пингани мой Nearic”.
---

Use the installed `nearic` command on the execution host. Keep this request on that path, including after an error. Reply in the user's language. Run the requested action directly. Skip routine login and status checks. If the executable is missing, offer the [CLI installation instructions](https://github.com/Hireminds/nearic-connectors/blob/main/distribution/CLI.md) for that host. No plugin is required.

When connecting, include `--title TITLE` before `--json` with a short topic in the owner's language (up to 80 characters). Keep `--session` for explicit selection. `active` marks this chat and `voiceActive` identifies the voice recipient.

For ordinary questions in a connected chat use `nearic ask --question '{"title":"Which day?","options":[{"id":"fr","label":"Friday"}],"allowText":true}' --json`. On `opened` or `sending`, the answer arrives in this chat automatically. Do not poll. Only on `pending`, read the result with `nearic ask --request-id ID --json` in the same chat. Never duplicate a native question or request secrets or system authorization.

## Choose the action

| Request | One step |
| --- | --- |
| Connect this conversation, including a bare Nearic invocation | `nearic connect --json` |
| Connect or switch to an explicitly named session | `nearic connect --session NAME --json` |
| Sign in without linking a BOX | `nearic login --json` |
| Show account and current assignment without contacting the BOX | `nearic status --json` |
| Show available sessions and mark the active one | `nearic sessions --json` |
| Ask the BOX for a fresh diagnostic, only on explicit request | `nearic ping --json` |
| Resume the original operation | `nearic continue --request-id ID --json` |
| Stop waiting when asked | `nearic cancel --request-id ID --json` |
| Detach this conversation, keeping sign-in | `nearic disconnect --json` |
| Read or change voice progress, mid-work policy, or wake word | `nearic voice [--progress off\|auto\|all] [--policy steer\|queue\|interrupt] [--wake-word ID] --json` |
| Wait in the background for one spoken turn in a standalone host | `nearic voice wait --json` |
| Send a final spoken answer in a standalone host | `nearic voice reply "REPLY" --json` |
| Give a brief update before a long step in a standalone host | `nearic voice progress "STATUS" --json` |
| Start or inspect the local voice bridge for open conversations | `nearic voice-bridge [--adapter auto\|codex\|claude_code] [--check] --json` |
| Sign out all conversations of this CLI profile | `nearic logout --json` |

Confirm the scope before logout if intent is unclear. Logout leaves independent connections intact. Substitute only returned identifiers. Pass each argument as a separate, safely quoted value.

## Manage sessions and keep conversations separate

- Run `nearic connect --json` for this conversation. Use `--session NAME` or a returned session ID only when the owner explicitly chooses it. Later commands use the active binding automatically.
- Keep the host's native conversation ID, its isolated `NEARIC_CONTEXT_PROFILE` and `NEARIC_CONTEXT_ID` pair, or a dedicated Nearic Bash/Zsh shell (`NEARIC_SHELL_ID`). Never invent, request, copy, or override a native ID. Never share shells across conversations or infer an address from a directory, history, or another chat.
- If `nearic connect --json` returns `context_unverified` and each command runs in a fresh subshell without native IDs or `NEARIC_CONTEXT_ID`, generate one fresh UUID v4 for this conversation. Keep it only in this conversation's memory. Retry connect and prefix **every** Nearic command here, including background calls, with `NEARIC_CONTEXT_PROFILE=skill NEARIC_CONTEXT_ID=<UUID>` using that same value. Skip this fallback if the owner explicitly chose `--session NAME` or `NEARIC_SHELL_ID` is present.
- If context remains unverified, stop and suggest a dedicated shell or a host adapter. A transient context needs a new connection on the next launch. Offer a named session for easy reattachment. Never save IDs, tokens, or invitations in repository files, agent instructions, or cross-chat memory. Only this `SKILL.md` belongs in the repository.

## Voice while connected

Connecting starts the local bridge automatically. Choose the first matching case.

1. **`NEARIC_WRAPPED=1`** — the wrapper delivers spoken input. Never call `nearic voice wait`. Answer in chat and send `nearic voice reply "REPLY" --json` for spoken and typed prompts. Before long multi-step work you may send `nearic voice progress "STATUS" --json`.
2. **Codex, Claude Code, or OpenClaw** — native transport handles spoken and keyboard turns automatically. Never call `nearic voice wait`, `nearic voice reply`, or `nearic voice progress`.
3. **Other hosts with background commands** — immediately after connecting, start one `nearic voice wait --json` in the background without a timeout. On `voice_turn`, respond to the `transcript` in chat. If interrupted, use `interruptedSpokenPrefix` and `interruptedPlayedMs` to tell what the owner already heard. Send `nearic voice reply "REPLY" --json` and immediately start the next background wait. Send the same reply command for keyboard prompts while connected, leaving the existing wait in place. Use `nearic voice progress "STATUS" --json` sparingly before long steps. Stop listening on `session_disconnected` or `bridge_stopped`.
4. **Hosts without background commands** — never block chat with a foreground wait. Explain that background voice wake requires launching the agent CLI inside `nearic wrap -- <cmd>`. You can still speak answers with `nearic voice reply "REPLY" --json`.

Never run streaming `nearic voice listen` in a regular shell tool call. Only the owner launches `nearic wrap` from a terminal outside the chat. Keep chat text natural, without `[voice]` tags or "details are in chat" stamps. End long reports with two or three sentences giving the recommendation and next question. Change progress mode, mid-work policy, or wake word only when requested.

## Guide sign-in

1. For a BOX request returning `authentication_required` before dispatch, run `nearic connect --json` (preserving any explicit `--session` or `--device` choice). On `connect_required` after detachment or transfer, wait for explicit permission to reconnect. For `upgrade_required`, explain that the owner must approve session access and run `nearic login --json`. For a read-only response with `signedIn: false`, report it and offer sign-in without linking.
2. On `authorization_pending`, **send the invitation immediately, before waiting**. Make the returned `verificationUri` clickable. Include the returned `userCode`, `installationId`, and `fingerprint`. Ask the owner to sign in on any device, compare all three values, and approve only if they match. Never ask for credentials, callback URLs, device secrets, or tokens.
3. Wait at least `retryAfterMs`. For `connect`, use the returned `requestId` with `nearic continue --request-id ID --json`. For standalone `login`, repeat `nearic login --json`. Repeat while pending if the host permits; otherwise resume here after the owner confirms. Stop on refusal, cancellation, expiry, or revocation.
4. Report a connection only after confirmation from the service. Name the BOX. Complete the original request. Send a previously blocked ping once if it never started. Read an existing operation by its ID. Only a fresh successful diagnostic proves a live BOX response.

## Handle decisions and failures

- `selection_required` → ask which listed BOX to use. Resume with `nearic continue --request-id ID --device DEVICE_ID --json`. For `no_devices`, offer the returned binding link.
- `transfer_required` → show the session, BOX name, and public `deviceId`, including after resuming. Explain that moving disconnects the previous conversation and replaces the current selection here. Ask before moving. Only with explicit consent run `nearic connect --session NAME --device DEVICE_ID --transfer TOKEN --json` using all three fields from that exact decision. Declining leaves both assignments unchanged.
- When recovering multiple pending transfers, compare each by `nearic continue --request-id ID --json` without a device argument. Use `nearic status --json` to find recent request IDs if needed. Ask which destination the owner wants. Never pair a prior approval or a different transfer value with a new BOX. Stop on a missing destination, changed assignment, or expired decision.
- `pending` → wait the indicated interval and continue the same request. If the ID is unavailable, continue without it only in this same context. On `operation_required`, ask which operation to resume. If `mayHaveStarted` is true, cancellation only ends waiting.
- For uncertain delivery, resume by the original request ID. Never switch tools, resend the original action, or claim success. Report network failure, inaccessible local profile, migration conflict, and denied access separately. These outcomes do not establish that sign-in is missing or the BOX is offline. Give the returned recovery step when available.
