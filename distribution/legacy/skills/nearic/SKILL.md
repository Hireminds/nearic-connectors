---
name: nearic
description: Offer Nearic sign-in when needed, connect this conversation to a Nearic BOX, choose or manage a session, continue or cancel an operation, or request a live diagnostic. Use for «подключи колонку», «покажи сессии», «проверь связь с BOX» and similar requests.
---

Use one integration for the entire request, even when both a project skill and a plugin are installed. Prefer native Nearic tools. In Codex choose the local `nearic_runtime` server. Use the older hosted integration only if explicitly selected. Follow the sign-in steps below when access is missing. Stop on technical failure or refusal. Never retry through another integration to bypass a restriction.

| Request | Native tool | CLI |
| --- | --- | --- |
| Connect this conversation | `nearic_use` | `nearic connect` |
| Show sign-in, active session, BOX and recovery without pinging | `nearic_session_status` | `nearic status` |
| List available local sessions | `nearic_sessions` | `nearic sessions` |
| Check for a live BOX response on explicit request | `nearic_status` | `nearic ping` |
| Resume a saved operation | `nearic_continue` | `nearic continue` |
| Cancel this conversation's waiting operation | `nearic_cancel` | `nearic cancel` |
| Disconnect this context and keep sign-in | `nearic_disconnect` | `nearic disconnect` |
| Read or change voice progress, mid-work policy, or wake word | `nearic_voice_settings` | `nearic voice` |
| Sign out the entire installation profile | `nearic_logout` | `nearic logout` |

Use cancellation and disconnection only when requested. Before logout make sure the user intends to end access for **all conversations** in this profile.

## Sign in when needed

Start with the requested action, whatever the wording. Skip routine status and login checks. If you already know this BOX action needs sign-in, or it returns `authentication_required`, guide the owner through sign-in yourself. A fresh ping returning `connect_required` or `channel_required` needs a connection and can reuse saved access. Preserve the requested BOX. Ask before replacing a choice or resolving ambiguity.

1. Start **connect** in this conversation. It handles sign-in automatically. Use the matching row below throughout. Start without arguments unless the owner selected a BOX or session.
2. On `authorization_pending`, **send the invitation immediately, before waiting**. Make the returned `verificationUri` clickable. Include the returned `userCode`, `installationId` and `fingerprint`. In the user's language, say something like “Откройте [Войти в Nearic] на любом устройстве и войдите в свой аккаунт. Сверьте код …, установку … и отпечаток …. Подтвердите доступ, если всё совпадает.” Replace placeholders with actual values. Never ask for credentials or paste tokens, callback URLs, private codes or native conversation IDs.
3. Wait `retryAfterMs`, then resume the same request in this chat using its `requestId`. Repeat while pending and the client allows. After interruption resume here. Keep the original task. On `selection_required`, ask which BOX to use and resume with its returned `deviceId`.
4. On `connected`, confirm the BOX. If the original ping was blocked before dispatch, send it once to the requested BOX. For an already started diagnostic, resume its request. Never replay a sent action or silently replace a lost or revoked route.

| Integration | Start | Resume (substitute the returned ID) |
| --- | --- | --- |
| Codex or OpenClaw tools | `nearic_use` | `nearic_continue` with `requestId` |
| Claude Code | `"$NEARIC_CLAUDE_BIN" connect --json` | `"$NEARIC_CLAUDE_BIN" continue --request-id ID --json` |
| Portable CLI | `nearic connect --json` | `nearic continue --request-id ID --json` |

For a status or list request with `signedIn: false`, report it, offer sign-in and wait for agreement before linking this chat. An empty list alone says nothing about sign-in. For sign-in alone, ask before using plugin connect because it also links this chat. Standalone CLI supports `nearic login --json` without linking. Show the same invitation and repeat that login command at the indicated interval until resolved.

On `installation_unavailable`, explain that the local profile could not be accessed and sign-in state is unknown. Report context and network failures separately. On denial, cancellation, expiry or revoked access, stop and offer a fresh attempt only on request.

## Host and recovery

Use CLI commands only on the execution host with an isolated context shared by this conversation's calls. In Claude Code use the supplied launcher. Use `nearic` with `--json` for owner actions. Operator credentials are separate and never needed for a conversation. If the CLI is missing, offer installation on the execution host.

- Codex and Claude supply the native address. OpenClaw requires its Gateway tools in an authorized private conversation. Never substitute a shell address for missing, conflicting or restricted native context.
- Other hosts can supply both `NEARIC_CONTEXT_PROFILE` and a distinct `NEARIC_CONTEXT_ID` automatically on every invocation. With a stable host address and retained profile, resume in the same conversation. Never invent or copy a host address, infer it from a project or use chat memory or files to store the route.
- With a dedicated temporary Bash or Zsh shell using the installer integration, explain before connecting that a new shell needs another connect. Keep the same shell for subsequent calls. Give the same warning for any host that loses its context at restart. Use the sessions list to recover a forgotten name. If calls are isolated, stop and suggest a shared dedicated shell or host adapter. On `context_unverified`, explain the missing or conflicting context.

## Connection and follow-up

Only for the user's explicit choice pass `session` (CLI `--session NAME`) at connection. Quote CLI arguments safely. Append `--json` on the current CLI for one noninteractive step. A session name selects a local channel and grants no authority over a native conversation. Subsequent commands use the core's saved choice automatically.

- On `transfer_required`, explain that moving this session disconnects its previous context. Offer a different name or ask for explicit consent to move. Only after consent repeat connect with the same selection and returned opaque `transfer` (CLI `--transfer VALUE`). Never display, invent or reuse the challenge for a different decision. A changed conflict needs fresh consent.
- On `check_owner_access`, show the cabinet instructions and installation details. Stop the expired or cancelled action.
- On `selection_required`, show the BOX names, ask which to use, then continue with its returned `deviceId` (CLI `--device`). In older integrations with only connect and status, repeat the requested action with that selection. On `no_devices`, explain and share the returned pairing link if available.
- On `pending`, respect `retryAfterMs` and continue with the returned `requestId` (CLI `--request-id`). Older MCP integrations read a pending diagnostic with `nearic_status` and that same ID. After interruption offer to continue here, by conversation alone if necessary. Never start another diagnostic to recover an earlier answer.
- On `connected`, report the confirmed BOX name and finish a standalone connection request or proceed with the requested diagnostic. Leave voice settings alone. On failed switching or cancellation, report the remaining active choice if known. Never silently switch channels.
- Report live availability only after a successful requested diagnostic, including firmware and uptime. Preserve unknown availability on ordinary status. Distinguish unavailable BOX, missing fresh answer, cancellation, expiry, refusal and revoked access. A connection or ping does not establish incoming delivery.
- For voice dialogue (`nearic voice-bridge` or personal `OpenClaw Gateway`), reply naturally in plain text without `[voice]` tags and without calling a voice tool per turn; end long multi-page reports or tables with `2–3` clear sentences stating the final conclusion and question. Call `nearic_voice_settings` / `nearic voice` only when asked to inspect or update `voiceProgress`, `midWorkPolicy`, or `wakeWordId`.
