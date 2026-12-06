---
name: nearic
description: Offer Nearic sign-in when needed, connect this conversation to a Nearic BOX, choose or manage a session, continue or cancel an operation, or request a live diagnostic. Use for «подключи колонку», «покажи сессии», «проверь связь с BOX» and similar requests.
---

Use one integration for the entire request, even when both a project skill and a plugin are installed. Prefer native Nearic tools. In Codex choose the local `nearic_runtime` server. Use the older hosted integration only if explicitly selected. If the chosen integration fails or refuses access, stop and explain how to repair it. Never retry through another integration to bypass a restriction.

| Request | Native tool | CLI |
| --- | --- | --- |
| Connect this conversation | `nearic_use` | `nearic connect` |
| Show sign-in, active session, BOX and recovery without pinging | `nearic_session_status` | `nearic status` |
| List available local sessions | `nearic_sessions` | `nearic sessions` |
| Check for a live BOX response on explicit request | `nearic_status` | `nearic ping` |
| Resume a saved operation | `nearic_continue` | `nearic continue` |
| Cancel this conversation's waiting operation | `nearic_cancel` | `nearic cancel` |
| Disconnect this context and keep sign-in | `nearic_disconnect` | `nearic disconnect` |
| Sign out the entire installation profile | `nearic_logout` | `nearic logout` |

Use cancellation and disconnection only when requested. Before logout make sure the user intends to end access for **all conversations** in this profile.

## Offer sign-in in the conversation

Act on the first Nearic request. Never require the user to know a login command, supply a token, reinstall the plugin or repeat the request.

- For “connect my BOX” or “sign me in and connect”, start connect here. It reuses existing access. If the user wants sign-in alone, explain that plugin connect also links this chat and ask before linking it.
- For a fresh requested ping returning `connect_required` or `channel_required`, explain that this chat needs a BOX and start connect here. Preserve the requested target. Ask if ambiguous or if reconnecting could replace an existing choice. Once connected to that BOX, run the requested ping once. Never repeat a sent diagnostic or silently replace a lost or revoked route.
- For a status or list request with `signedIn: false`, report that the profile is signed out and offer to sign in and connect this chat. Wait for agreement. An empty list or missing channel alone says nothing about sign-in.
- For `installation_unavailable`, an unverified context or a network error, report the actual failure. On denial, cancellation, expiry or revoked access, stop and offer a fresh attempt only on request.

## Host and recovery

Use CLI commands only on the execution host with an isolated context shared by this conversation's calls. In Claude Code use `"$NEARIC_CLAUDE_BIN"` when supplied. If the operator package owns the command name, use `nearic-runtime`. Check CLI help if unclear. Older signed shell installations use `nearic init` to connect and may lack session management. If the CLI is missing, offer installation on the execution host.

- Codex and Claude supply the native address. OpenClaw requires its Gateway tools in an authorized private conversation. Never substitute a shell address for missing, conflicting or restricted native context.
- Other hosts can supply both `NEARIC_CONTEXT_PROFILE` and a distinct `NEARIC_CONTEXT_ID` automatically on every invocation. With a stable host address and retained profile, resume in the same conversation. Never invent or copy a host address, infer it from a project or use chat memory or files to store the route.
- With a dedicated temporary Bash or Zsh shell using the installer integration, explain before connecting that a new shell needs another connect. Keep the same shell for subsequent calls. Give the same warning for any host that loses its context at restart. Use the sessions list to recover a forgotten name. If calls are isolated, stop and suggest a shared dedicated shell or host adapter. On `context_unverified`, explain the missing or conflicting context.

## Connection and follow-up

Start connect without arguments unless the user selected a BOX or session. Only for the user's explicit choice pass `session` (CLI `--session NAME`) at connection. Quote CLI arguments safely. Append `--json` on the current CLI for one noninteractive step. A session name selects a local channel and grants no authority over a native conversation. Subsequent commands use the core's saved choice automatically.

- On `transfer_required`, explain that moving this session disconnects its previous context. Offer a different name or ask for explicit consent to move. Only after consent repeat connect with the same selection and returned opaque `transfer` (CLI `--transfer VALUE`). Never display, invent or reuse the challenge for a different decision. A changed conflict needs fresh consent.
- On `authorization_pending`, immediately invite the owner to sign in. Send a clickable `verificationUri`, `userCode`, `installationId` and `fingerprint` before waiting. Ask them to open the link on any device, compare the details and approve if they match. Resume the same request with continue. While the conversation stays active, wait the indicated interval and continue the saved request here until resolved or the client deadline. Keep secrets, callback URLs, tokens and native conversation IDs out of chat.
- On `check_owner_access`, show the cabinet instructions and installation details. Stop the expired or cancelled action.
- On `selection_required`, show the BOX names, ask which to use, then continue with its returned `deviceId` (CLI `--device`). In older integrations with only connect and status, repeat the requested action with that selection. On `no_devices`, explain and share the returned pairing link if available.
- On `pending`, respect `retryAfterMs` and continue with the returned `requestId` (CLI `--request-id`). Older MCP integrations read a pending diagnostic with `nearic_status` and that same ID. After interruption offer to continue here, by conversation alone if necessary. Never start another diagnostic to recover an earlier answer.
- On `connected`, report the confirmed BOX name and finish a standalone connection request or proceed with the requested diagnostic. Leave voice settings alone. On failed switching or cancellation, report the remaining active choice if known. Never silently switch channels.
- Report live availability only after a successful requested diagnostic, including firmware and uptime. Preserve unknown availability on ordinary status. Distinguish unavailable BOX, missing fresh answer, cancellation, expiry, refusal and revoked access. A connection or ping does not establish incoming delivery.
