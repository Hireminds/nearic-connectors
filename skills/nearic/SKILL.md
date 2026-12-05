---
name: nearic
description: Connect this conversation to a Nearic BOX, continue or cancel a waiting connection, or request a live diagnostic. Use for «подключи колонку», «проверь связь с BOX» and similar requests.
---

Act in the current conversation. Choose one integration per request, even when both a project skill and a plugin are installed. Prefer the native Nearic tools. In Codex choose the local `nearic_runtime` server. Use the older hosted integration only when the user has chosen that integration. If the local plugin fails, report the failure and help repair its installation.

| Request | Native tool | Addressable CLI |
| --- | --- | --- |
| Connect this chat | `nearic_use` | `nearic connect` |
| Check the BOX now, only on a diagnostic request | `nearic_status` | `nearic ping` |
| Continue or recover a saved operation | `nearic_continue` | `nearic continue` |
| Cancel at the user's request | `nearic_cancel` | `nearic cancel` |

Use the CLI only when this host supplies the conversation to shell commands. In Claude Code use `"$NEARIC_CLAUDE_BIN"` in place of `nearic` when provided by the plugin. When the full operator package owns the command name, use the standalone `nearic-runtime` for the table above. An older signed shell installation uses `nearic init` for connection. If the available integration is unclear, check its tools or CLI help first. If missing, offer the Nearic plugin for this client or the standalone CLI where supported. OpenClaw needs its Gateway adapter for the conversation address. Keep credentials and state outside the project.

Start without arguments. On `connected`, tell the user the selected BOX name and finish the connection request. Leave voice settings alone.

- On `authorization_pending`, immediately show the returned browser link, user code and any installation comparison fields. Explain what to approve. While the conversation stays active, wait the indicated interval and continue the saved request here until resolved or the client deadline. Keep secrets, callback URLs, tokens and conversation IDs out of chat.
- On `check_owner_access`, show the returned cabinet instructions and installation details. Stop the expired or cancelled action.
- On `selection_required`, show the available names, ask which BOX to use, then continue with its returned `deviceId` (CLI `--device`). For older integrations with only connect and status, repeat the requested action with that selection. On `no_devices`, explain that this account has no available BOX.
- On `pending`, respect `retryAfterMs` and continue with the returned `requestId` (CLI `--request-id`). For older MCP integrations read a pending diagnostic with `nearic_status` and that same request ID. A fresh diagnostic that returns `channel_required` needs one connection followed by the requested diagnostic.
- After a timeout or interruption, offer **Continue** in this conversation. Resume by conversation alone when the ID is unavailable. Never start another diagnostic to recover an earlier answer.
- Report a live response only for a successful diagnostic, including firmware and uptime. Distinguish unavailable BOX, missing fresh answer, cancellation, expiry, refusal and revoked access. On `context_unverified`, explain that the host needs a conversation-aware adapter. Never infer or supply a conversation address.
