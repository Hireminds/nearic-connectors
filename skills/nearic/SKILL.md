---
name: nearic
description: Use Nearic CLI to connect this conversation to a Nearic BOX, sign in, choose or transfer a session, check account or device status, continue a request, or disconnect. Use for requests such as “Подключи мою Nearic BOX” and “Пингани мой Nearic”.
---

Use the installed `nearic` command on the execution host. Keep this request on that path, including after an error. Reply in the user's language. Run the requested action directly. Skip routine login and status checks. If the executable is missing, offer the [CLI installation instructions](https://github.com/Hireminds/nearic-connectors/blob/main/distribution/CLI.md) for that host. No plugin is required.

## Choose the action

| Request | One step |
| --- | --- |
| Connect this conversation, including a bare Nearic invocation | `nearic connect --json` |
| Sign in without linking a BOX | `nearic login --json` |
| Show account and current assignment without contacting the BOX | `nearic status --json` |
| Show available sessions | `nearic sessions --json` |
| Ask the BOX for a fresh diagnostic, only on explicit request | `nearic ping --json` |
| Resume the original operation | `nearic continue --request-id ID --json` |
| Stop waiting when asked | `nearic cancel --request-id ID --json` |
| Detach this conversation, keeping sign-in | `nearic disconnect --json` |
| Sign out all conversations of this CLI profile | `nearic logout --json` |

Confirm the scope before logout if intent is unclear. Logout leaves independent connections intact. Substitute only returned identifiers. Pass each argument as a separate, safely quoted value.

## Guide sign-in

1. For a BOX request returning `authentication_required` before dispatch, run `nearic connect --json` here. Preserve any explicit BOX choice. On `connect_required` after detachment or transfer, wait for explicit permission to reconnect. For `upgrade_required`, explain that the owner must approve session access and run `nearic login --json`. For a read-only response with `signedIn: false`, report it and offer sign-in without linking.
2. On `authorization_pending`, **send the invitation immediately, before waiting**. Make the returned `verificationUri` clickable. Include the returned `userCode`, `installationId` and `fingerprint`. Ask the owner to sign in on any device, compare all three values and approve only if they match. Never ask for credentials, callback URLs, device secrets or tokens.
3. Wait at least `retryAfterMs`. For connect, use the returned `requestId` with continue. For standalone login, repeat `nearic login --json`. Repeat while pending if the host permits. Otherwise resume here after the owner confirms. Stop on refusal, cancellation, expiry or revocation.
4. Report a connection only after confirmation from the service. Name the BOX. Complete the original request. Send a previously blocked ping once if it never started. Read an existing operation by its ID. Only a fresh successful diagnostic proves a live BOX response.

## Handle decisions and failures

- `selection_required` → ask which listed BOX to use. Resume with `nearic continue --request-id ID --device DEVICE_ID --json`. For `no_devices`, offer the returned binding link.
- Use `nearic connect --session NAME --json` only for an explicit session choice. An existing session ID from the list also works. Subsequent commands use the service assignment automatically.
- `transfer_required` → show the session, BOX name and public `deviceId`, including after resuming. Explain that moving disconnects the previous conversation and replaces the current selection. Ask before moving. Only with explicit consent run `nearic connect --session NAME --device DEVICE_ID --transfer TOKEN --json` using all three fields from that exact decision. Declining leaves both assignments unchanged.
- When recovering multiple pending transfers, compare each by `nearic continue --request-id ID --json` without a device argument. Use `nearic status --json` to find recent request IDs if needed. Ask which destination the owner wants. Never pair a prior approval or a different transfer value with a new BOX. Stop on a missing destination, changed assignment or expired decision.
- `pending` → wait the indicated interval and continue the same request. If the ID is unavailable, continue without it only in this same context. On `operation_required`, ask which operation to resume. If `mayHaveStarted` is true, cancellation only ends waiting.
- For uncertain delivery, resume by the original request ID. Never switch tools, resend the original action, or claim success. Report network failure, inaccessible local profile, migration conflict and denied access separately. These outcomes do not establish that sign-in is missing or the BOX is offline. Give the returned recovery step when available.

## Keep conversations separate

The host supplies the address on each call. Codex and Claude Code can supply native context. Other hosts can supply an isolated pair of `NEARIC_CONTEXT_PROFILE` and `NEARIC_CONTEXT_ID`, or a dedicated supported shell per conversation. Never invent, request, copy or override a native ID. Never share one shell between conversations or infer a destination from the project directory, chat history or last use.

If the context lasts one launch, explain that the next launch needs an explicit connection again. Offer a named session for recovery. With no isolated context, or on `context_unverified`, stop and suggest a dedicated Bash or Zsh shell with Nearic installed, or a host adapter that supplies the pair. Keep all state, secrets and invitations out of repository files. Only this instruction file belongs in the project. Incoming delivery is unsupported.
