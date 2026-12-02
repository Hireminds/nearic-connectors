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

If MCP returns `pending` with a `requestId`, call `nearic_status` again with that same `requestId` in this chat. Continue reading that request within the same user turn until a terminal result or the client's deadline. Keep the chosen BOX if one was supplied. The service waits for the result on reads. Do not start another ping or ask the user to repeat the request. If the client deadline expires, report that no fresh answer was received.

On `selection_required`, show the returned device names, ask which BOX to use, then continue with its returned `deviceId` (shell: `--device DEVICE_ID`). On `no_devices`, tell the user their account has no available BOX.

For a connection request, report the selected BOX. For a ping, report the fresh device response. Registration alone or an earlier status cannot confirm the current ping. To read an earlier result, use its request ID in the original chat. Only start a channel automatically for a fresh ping returning `channel_required`.

If Nearic needs authorization in Codex Desktop, ask the user to connect the plugin through the browser once. The same access is used in other chats in this Codex profile. If the Linux installation reports that ping authorization is required, ask the user to run `nearic login` in their own terminal and approve it in a browser. One approval covers other chats on that installation. Stop and report an access refusal, unverified context or network failure. Never request keys, tokens or a conversation ID.
