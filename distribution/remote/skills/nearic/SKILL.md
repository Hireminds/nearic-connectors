---
name: nearic
description: Connect this conversation to the owner's Nearic BOX, see the current account and session, choose or transfer a named session, manage sessions, or check live connectivity.
---

Use this plugin's Nearic MCP tools. Reply in the user's language. Never ask the owner to type or paste a technical chat ID, `chatKey`, credential, callback URL, or transport session ID. Never switch to a local executable, another account, or the last active chat to recover a missing route.

## Conversation sessions and `chatKey`

1. **Default session vs explicit `session` choice:** Omit `session` in normal use so this conversation uses its own isolated session. Pass `session` (a name such as `"kitchen"` or `"design"`, or a `sessionId` from `nearic_sessions`) **only** when the owner explicitly names or selects a session; explicit `session` always takes priority. Once connected, subsequent calls in this conversation use its active session automatically without repeating `session`.
2. **Host/hook addressing vs server-minted `chatKey`:**
   - When the host or plugin hook supplies conversation metadata automatically (`Codex`, `ChatGPT`, `Claude Code`, `Cowork`, `OpenClaw`), Nearic omits `chatKey` from tool responses — **omit `chatKey`** on your tool calls.
   - On surfaces without native conversation metadata or hooks (such as regular `Claude Chat`, mobile chat, or direct MCP-by-URL), Nearic mints a unique opaque `chatKey` (`nck_...`) on the first call of a new conversation and returns it in the tool response.
   - **Whenever a Nearic tool response in this conversation includes `chatKey`, pass that exact `chatKey` on every subsequent Nearic tool call in this conversation** (`nearic_use`, `nearic_session_status`, `nearic_sessions`, `nearic_status`, `nearic_continue`, `nearic_cancel`, `nearic_disconnect`, `nearic_voice_settings`, `nearic_ask`, `nearic_logout`).
   - **Omit `chatKey`** on the first call of a brand-new conversation so Nearic opens an isolated context. **Never** invent or guess a `chatKey`, and **never** save `chatKey` in cross-chat Memory, `CLAUDE.md`, `AGENTS.md`, or workspace files.

## First action and sign-in

Call the requested tool directly. No preliminary status check is required. For a bare Nearic invocation, call `nearic_session_status`, offer sign-in if needed, and offer to connect this chat. For an explicit connection request, call `nearic_use`. For a live check, call `nearic_status`.

If tools are hidden before sign-in, the host needs authorization, or a tool reports `authentication_required`, immediately offer the host's **Connect Nearic** sign-in action using the actual prompt or link supplied by the host:

- In Claude (`claude.ai`, Claude Desktop, Claude Code Cloud, Cowork) open **Customize → Plugins → Nearic → Connectors** (or the chat **Connectors** menu) and click **Connect**. In local Claude Code you can also open `/mcp`, select `plugin:nearic:nearic`, and authenticate (`claude mcp login plugin:nearic:nearic`).
- On a personal OpenClaw Gateway use only the owner's private control chat. Stop on shared Gateways. Invoke `nearic__connect` (including from the deferred tool directory) with empty arguments and show the returned authorization link in that private chat. Never pass a callback URL through chat. Native fallback on the Gateway host: `openclaw mcp login nearic`.
- In Codex use the **Connect Nearic** prompt or `codex mcp login nearic` in Codex CLI.
- In ChatGPT click **Connect** on the Nearic app.

Never construct a login URL or ask for a password, code, or token. Wait for browser consent, then resume the original action once in this conversation if the host has not already resumed it. A declined, expired, cancelled, or revoked grant stops the request.

On `context_unverified`, stop the addressed operation: do not invent a `chatKey` and do not ask the owner to re-authenticate just to fix addressing. If an outdated or invalid `chatKey` caused the error in a new chat, explain clearly and only start a fresh conversation context when the owner asks. Report network failures separately. A missing address or failed request says nothing about BOX availability.

## Actions

- `nearic_session_status` reads account and conversation state without contacting the BOX. Offer sign-in if signed out. Viewing account status never authorizes a new BOX assignment.
- `nearic_sessions` lists available sessions for this connection and marks the active one for this conversation. Use a `session` selector in `nearic_use` only when the owner chooses one.
- `nearic_use` connects this conversation (or switches to an explicitly requested `session`). On `no_devices`, offer the supplied pairing link. On `selection_required`, ask which listed BOX to use, then continue via `nearic_continue` with its `requestId` and chosen `deviceId` (plus `chatKey` if returned). Do not silently replace a missing BOX.
- On `transfer_required` with `effect="move_session"`, name the session and BOX (`deviceName`) and ask whether to move that session here. Explain that moving disconnects the previous conversation and replaces any current assignment in this conversation. Only after explicit consent call `nearic_use` with the returned `deviceId`, `session`, and `transfer` challenge (plus `chatKey` if active here). If it expires or conflicts, ask again.
- `nearic_continue` resumes a pending operation in this conversation by `requestId` (and chosen `deviceId` when answering `selection_required`). Never start a second diagnostic ping just to recover an uncertain response.
- `nearic_cancel` stops a waiting operation here on request. If already dispatched (`mayHaveStarted: true`), tell the owner the BOX may still run it.
- `nearic_disconnect` detaches this conversation only while keeping account sign-in. On `connect_required` after an explicit disconnect or transfer, ask before reconnecting unless the owner already asked to connect.
- `nearic_logout` revokes access for **every** conversation using this connection. Explain the scope and obtain explicit confirmation first. Report whether Nearic confirmed revocation; disconnecting OAuth in the host UI is a separate client step.
- `nearic_status` pings the BOX for a fresh live response **only** when the owner explicitly asks for diagnostics. Report firmware version and uptime only from a fresh `ok` response. Distinguish `no_fresh_response`, network failure, `connect_required`, and access denial. Pinging or connecting never changes voice routing.
- `nearic_voice_settings` reads or updates voice settings for this session and BOX (`voiceProgress`: `off` | `auto` | `all`, `midWorkPolicy`: `steer` | `queue` | `interrupt`, `wakeWordId`: `nearic` | `claw` | `claude` | `codex` | `tamagent`). Use `nearic_voice_settings` when the owner asks to inspect or change voice settings, or to adjust `voiceProgress` for a long multi-step build/refactor (`all` / `auto`) vs quiet Q&A (`off`); change `midWorkPolicy` or `wakeWordId` only when requested by the owner:
  - Normal plain-text responses stream to BOX automatically when a voice bridge (`nearic voice-bridge` for local `Codex` / `Claude Code`, or a personal `OpenClaw Gateway`) is active (`inbound: "ready"`). Never call a tool just to speak a reply, and never put `[voice]` tags in chat.
  - When writing a long structured specification or Markdown table, end with `2–3` crisp sentences stating the key conclusion and next question so the spoken digest captures the real outcome.
  - Pure cloud web chats without a local background receiver or personal Gateway report `voiceWakeCapable: false` (`inbound: "unsupported"`): explain honestly that wake-word delivery into an idle chat requires `nearic voice-bridge` on the execution host or a personal `OpenClaw Gateway`.

## Conversation and questions

When connecting a chat, suggest a short `title` in the owner's language, up to 80 characters, based on the topic. Keep `session` for explicit selection. `active` marks the current chat. `voiceActive` identifies where the BOX sends voice input.

When available, use `nearic_ask` for an ordinary question in this connected chat. Send `question` with `title`, optional `context`, optional `options` (each with `id`, `label` and optional `description`), `multiple` and `allowText`. On `pending`, read the result using the returned `requestId` without repeating the question. Keep the same chat context. Never duplicate native questions or request secrets or system authorization.
