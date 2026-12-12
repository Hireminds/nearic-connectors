---
name: nearic
description: Use Nearic CLI to connect this conversation to a Nearic BOX, sign in, choose or transfer a session, check account or device status, continue a request, or disconnect. Use for requests such as “Подключи мою Nearic BOX” and “Пингани мой Nearic”.
---

Use the installed `nearic` command on the execution host. Keep this request on that path, including after an error. Reply in the user's language. Run the requested action directly. Skip routine login and status checks. If the executable is missing, offer the [CLI installation instructions](https://github.com/Hireminds/nearic-connectors/blob/main/distribution/CLI.md) for that host. No plugin is required.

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
| Wait for next spoken turn from BOX in hosts without a native voice adapter | `nearic voice wait --json` |
| Send spoken reply back to BOX for a turn received via `nearic voice wait` | `nearic voice reply --turn TURN_ID "REPLY" --json` |
| Start or inspect the local voice bridge for open conversations | `nearic voice-bridge [--adapter auto\|codex\|claude_code] [--check] --json` |
| Sign out all conversations of this CLI profile | `nearic logout --json` |

Confirm the scope before logout if intent is unclear. Logout leaves independent connections intact. Substitute only returned identifiers. Pass each argument as a separate, safely quoted value.

## Manage sessions and keep conversations separate

1. **Automatic per-conversation session vs explicit `--session`:** Run `nearic connect --json` without `--session` for normal use; Nearic Service binds an isolated session to this conversation's host context automatically. Pass `--session NAME` (or a `sessionId` from `nearic sessions --json`) **only** when the owner explicitly names or picks a session — explicit `--session` always takes priority. Once connected, all subsequent commands (`nearic ping --json`, `nearic status --json`, `nearic disconnect --json`) use the active session automatically without repeating `--session`.
2. **Host conversation context:** Codex and Claude Code supply native conversation context automatically. Other hosts supply an isolated pair of `NEARIC_CONTEXT_PROFILE` and `NEARIC_CONTEXT_ID` per conversation, or run inside a dedicated Bash/Zsh shell initialized by Nearic (`NEARIC_SHELL_ID`). Never invent, request, copy, or override a native host ID, and never share one shell across two different conversations or infer a session from the project directory, chat history, or last active chat.
3. **Transient one-launch shells:** If the host context lasts only one launch, let the owner know that the next launch will need `nearic connect` again, and offer a memorable named session (`nearic connect --session NAME --json`) so they can reattach in one command without signing in again. With no isolated context at all, or on `context_unverified`, stop before dispatch and suggest a dedicated Nearic-enabled Bash/Zsh shell or a host adapter setting `NEARIC_CONTEXT_PROFILE` and `NEARIC_CONTEXT_ID`.
4. **Keep repository and cross-chat memory clean:** Never store session IDs, shell IDs, tokens, or pairing invitations in repository files, `AGENTS.md`, `CLAUDE.md`, or cross-chat global memory. Only this `SKILL.md` file belongs in a repository.
5. **Natural voice dialogue & clean chat history:** Connecting a conversation (`nearic_use` in plugin hosts or `nearic connect --json` via CLI) automatically starts the local `nearic-bridge` daemon under the hood (and stops it automatically when 0 bound sessions remain on this machine):
   - In **Codex**, **Claude Code**, and **OpenClaw**, both spoken utterances from BOX and keyboard-typed prompts in the currently active connected conversation stream spoken responses back to BOX automatically — never look for a separate `nearic_speak` tool and never call `nearic voice reply` in those hosts.
   - In **other local/VPS agent environments** that use this standalone CLI skill without a native plugin/adapter, receive incoming voice turns with `nearic voice wait --json` (returns `turnId` and `transcript`) and send the spoken reply back to BOX with `nearic voice reply --turn TURN_ID "REPLY" --json` (Nearic Service summarizes long/code replies automatically).
   - Never insert `[voice]` tags or `"details are in chat"` stamps into your response.
   - When producing a long multi-page specification, Markdown table, or report, finish the document with `2–3` clear concluding sentences stating the main recommendation and next question for the owner so the voice gateway can speak a natural summary.
   - Use `nearic_voice_settings` (or `nearic voice --progress off|auto|all --json`) when the owner asks to inspect or change voice settings, or when switching `voiceProgress` between a long multi-step refactor (`all` / `auto`) and quiet conversational Q&A (`off`); change `midWorkPolicy` (`steer`, `queue`, `interrupt`) or `wakeWordId` (`nearic`, `claw`, `claude`, `codex`, `tamagent`) only when requested by the owner.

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
