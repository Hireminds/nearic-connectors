---
name: nearic
description: Connect this conversation to the user's Nearic BOX or check whether the BOX responds now. Use for requests to connect, ping, or get a live device status, including «подключи колонку» and «проверь связь с BOX».
---

Run the requested action in the current conversation. Prefer the Nearic MCP tools. If the host provides an addressable shell instead, run the equivalent command as a single Bash call.

| Action | MCP | Shell |
| --- | --- | --- |
| Connect this chat | `nearic_use` | `nearic init` |
| Ask the BOX for a fresh status | `nearic_status` | `nearic ping` |

Start without arguments. For a fresh ping that returns `channel_required`, connect this chat once, then repeat the ping after `connected`. Do this within the original request. If a BOX was already selected, use it for both steps.

On `selection_required`, show the returned device names, ask which BOX to use, then continue with its returned `deviceId` (shell: `--device DEVICE_ID`). On `no_devices`, tell the user their account has no available BOX.

For a connection request, report the selected BOX. For a ping, report the fresh device response. Registration alone or an earlier status cannot confirm the current ping. To read an earlier result, use its request ID in the original chat. Only start a channel automatically for a fresh ping returning `channel_required`.

Stop and report an access refusal, unverified context or network failure. If the host only provides `nearic_check_context`, use it for diagnostics. Never request keys, tokens or a conversation ID.
