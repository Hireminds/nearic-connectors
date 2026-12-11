import { randomBytes } from "node:crypto";
import http from "node:http";
import https from "node:https";
import { getSessionEntryAsync } from "openclaw/plugin-sdk/session-store-runtime";

const denied = {
  block: true,
  blockReason: "context_unverified. Nearic requires a private owner conversation on a personal Gateway.",
};

function id(value) {
  return typeof value === "string" && value.length > 0 && value.length <= 512 &&
    value.trim() === value && !/[\x00-\x1f\x7f-\x9f]/u.test(value);
}

function currentOwner(turn) {
  turn.assertInvocationCurrent();
  if (turn.memoryAudience) {
    if (turn.memoryAudience.kind !== "owner-private" || turn.memoryAudience.agentId !== turn.agentId) return false;
    turn.assertMemoryAudienceCurrent();
  }
  const config = turn.getRuntimeConfig?.() ?? turn.runtimeConfig ?? turn.config;
  const owners = config?.commands?.ownerAllowFrom;
  return turn.senderIsOwner === true && id(turn.requesterSenderId) && turn.messageChannel === "webchat" &&
    !!config && !config.gateway?.sessionControl?.steeringEnabled &&
    (owners === undefined || (Array.isArray(owners) && owners.length === 1 &&
      id(owners[0]) && !owners[0].includes("*")));
}

function privateSession(entry, sessionId) {
  const participant = entry?.participants?.[0]?.identity;
  return entry?.sessionId === sessionId && id(entry.lifecycleRevision) &&
    entry.chatType === "direct" && !entry.owner && !entry.spawnedBy &&
    entry.createdActor?.type === "human" && entry.createdActor.source === "profile" &&
    entry.createdActor.id === "gateway-owner" && entry.participantCount === 1 &&
    entry.participants?.length === 1 && participant?.type === "profile" && participant.id === "gateway-owner";
}

async function generation({ agentId, sessionKey, sessionId }) {
  try {
    const entry = await getSessionEntryAsync({
      agentId, sessionKey, readConsistency: "latest", hydrateSkillPromptRefs: false,
    });
    return privateSession(entry, sessionId) ? entry.lifecycleRevision : undefined;
  } catch {
    return undefined;
  }
}

function formatVoiceTurnInput(turn) {
  const clean = String(turn.transcript ?? "").trim();
  const prefix = String(turn.interruptedContext?.spokenPrefix ?? "").trim();
  if (!prefix) return clean;
  const sec = ((Number(turn.interruptedContext?.playedMs ?? 0) || 0) / 1000).toFixed(1);
  return `[Предыдущий устный ответ был перебит владельцем после ${sec} с на словах: «${prefix}»]\n${clean}`;
}

function encodeMaskedWsFrame(opcode, payloadBuf) {
  const len = payloadBuf.length;
  let hlen = 2;
  if (len >= 126 && len < 65536) hlen = 4;
  else if (len >= 65536) hlen = 10;
  const mask = randomBytes(4);
  const out = Buffer.allocUnsafe(hlen + 4 + len);
  out[0] = 0x80 | (opcode & 0x0f);
  if (len < 126) {
    out[1] = 0x80 | len;
  } else if (len < 65536) {
    out[1] = 0x80 | 126;
    out.writeUInt16BE(len, 2);
  } else {
    out[1] = 0x80 | 127;
    out.writeBigUInt64BE(BigInt(len), 2);
  }
  mask.copy(out, hlen);
  for (let i = 0; i < len; i++) {
    out[hlen + 4 + i] = payloadBuf[i] ^ mask[i & 3];
  }
  return out;
}

function openNodeBridgeSocket(wsUrl, token, handlers) {
  const parsed = new URL(wsUrl);
  const isSecure = parsed.protocol === "wss:" || parsed.protocol === "https:";
  const mod = isSecure ? https : http;
  const key = randomBytes(16).toString("base64");
  let socket = null;
  let closed = false;
  let buf = Buffer.alloc(0);

  const emitClose = code => {
    if (closed) return;
    closed = true;
    try { socket?.destroy(); } catch {}
    handlers.onClose?.(code);
  };

  const req = mod.request({
    protocol: isSecure ? "https:" : "http:",
    hostname: parsed.hostname,
    port: parsed.port || (isSecure ? 443 : 80),
    path: parsed.pathname + parsed.search,
    method: "GET",
    headers: {
      Host: parsed.host,
      Upgrade: "websocket",
      Connection: "Upgrade",
      "Sec-WebSocket-Key": key,
      "Sec-WebSocket-Version": "13",
      Authorization: `Bearer ${token}`,
    },
  });

  req.on("response", res => {
    emitClose(res.statusCode === 401 || res.statusCode === 403 ? 4403 : 1006);
  });

  req.on("error", () => emitClose(1006));

  req.on("upgrade", (_res, upgradedSocket, head) => {
    socket = upgradedSocket;
    const consume = chunk => {
      if (closed || !chunk?.length) return;
      buf = buf.length === 0 ? chunk : Buffer.concat([buf, chunk]);
      while (buf.length >= 2) {
        const opcode = buf[0] & 0x0f;
        const masked = (buf[1] & 0x80) !== 0;
        let len = buf[1] & 0x7f;
        let offset = 2;
        if (len === 126) {
          if (buf.length < 4) return;
          len = buf.readUInt16BE(2);
          offset = 4;
        } else if (len === 127) {
          if (buf.length < 10) return;
          len = Number(buf.readBigUInt64BE(2));
          offset = 10;
        }
        const maskOffset = offset;
        if (masked) offset += 4;
        if (buf.length < offset + len) return;
        const payload = Buffer.from(buf.subarray(offset, offset + len));
        if (masked) {
          for (let i = 0; i < len; i++) payload[i] ^= buf[maskOffset + (i & 3)];
        }
        buf = buf.subarray(offset + len);
        if (opcode === 0x9) {
          socket.write(encodeMaskedWsFrame(0x0a, payload));
        } else if (opcode === 0x8) {
          const closeCode = payload.length >= 2 ? payload.readUInt16BE(0) : 1000;
          emitClose(closeCode);
          return;
        } else if (opcode === 0x1) {
          handlers.onText?.(payload.toString("utf8"));
        }
      }
    };

    socket.on("data", consume);
    socket.on("error", () => emitClose(1006));
    socket.on("close", () => emitClose(1000));
    handlers.onOpen?.();
    if (head?.length) consume(head);
  });

  req.end();

  return {
    get isOpen() { return Boolean(socket && !closed); },
    sendText(str) {
      if (socket && !closed) {
        socket.write(encodeMaskedWsFrame(0x01, Buffer.from(str, "utf8")));
      }
    },
    close() {
      if (!closed && socket) {
        const body = Buffer.allocUnsafe(2);
        body.writeUInt16BE(1000, 0);
        try { socket.write(encodeMaskedWsFrame(0x08, body)); } catch {}
      }
      emitClose(1000);
    },
  };
}

export function createOpenClawVoiceBridge(hostControl, options) {
  const {
    wsUrl,
    getAccessToken,
    reconnectDelayMs = 150,
  } = options;

  const bindings = new Map();
  const activeRunsByGatewaySession = new Map();
  const seqByTurn = new Map();
  let ws = null;
  let state = "disconnected";
  let stopped = false;

  function nextSeq(turnId) {
    const n = (seqByTurn.get(turnId) ?? 0) + 1;
    seqByTurn.set(turnId, n);
    return n;
  }

  function sendJson(obj) {
    if (ws?.isOpen) {
      ws.sendText(JSON.stringify(obj));
    }
  }

  function sendHello() {
    const sessions = [...bindings.values()].map(b => ({
      sessionId: b.nearicSessionId,
      voiceWakeCapable: true,
      capabilities: ["steer_mid_turn", "queue_turn", "interrupt_turn", "live_deltas", "inter_tick_progress"],
    }));
    sendJson({
      type: "bridge.hello",
      protocolVersion: 1,
      adapter: "openclaw",
      sessions,
    });
  }

  async function verifyBindingAuthority(binding) {
    if (!binding || ![binding.agentId, binding.sessionKey, binding.gatewaySessionId, binding.lifecycleRevision].every(id)) {
      return false;
    }
    const rev = await generation({
      agentId: binding.agentId,
      sessionKey: binding.sessionKey,
      sessionId: binding.gatewaySessionId,
    });
    return rev !== undefined && rev === binding.lifecycleRevision;
  }

  async function startOrSteerTurn(msg) {
    const pinnedSessionId = String(msg.sessionId ?? "").toLowerCase();
    const turnId = String(msg.turnId ?? "").toLowerCase();
    const binding = bindings.get(pinnedSessionId);
    if (!binding || !(await verifyBindingAuthority(binding))) {
      sendJson({
        type: "bridge.turn.ack",
        turnId,
        sessionId: pinnedSessionId,
        deliveryStatus: "context_mismatch",
      });
      return;
    }

    const promptText = formatVoiceTurnInput(msg);
    const policy = msg.midWorkPolicy || "steer";
    let slot = activeRunsByGatewaySession.get(binding.gatewaySessionId);

    if (!slot || !slot.busy) {
      slot = {
        busy: true,
        inTool: false,
        pinnedNearicSessionId: pinnedSessionId,
        voiceTurnId: turnId,
        fullText: "",
        toolWaiters: [],
        queue: [],
      };
      activeRunsByGatewaySession.set(binding.gatewaySessionId, slot);
      try {
        await hostControl.sendOwnerMessage({
          agentId: binding.agentId,
          sessionKey: binding.sessionKey,
          sessionId: binding.gatewaySessionId,
          message: promptText,
          mode: "idle",
        });
        sendJson({
          type: "bridge.turn.ack",
          turnId,
          sessionId: pinnedSessionId,
          deliveryStatus: "started_idle",
        });
      } catch {
        slot.busy = false;
        sendJson({
          type: "bridge.turn.ack",
          turnId,
          sessionId: pinnedSessionId,
          deliveryStatus: "runtime_offline",
        });
      }
      return;
    }

    if (policy === "queue") {
      slot.queue.push({ msg, pinnedSessionId, turnId, promptText, binding });
      sendJson({
        type: "bridge.turn.ack",
        turnId,
        sessionId: pinnedSessionId,
        deliveryStatus: "queued",
      });
      return;
    }

    if (policy === "interrupt") {
      await hostControl.abortSessionRun?.({
        agentId: binding.agentId,
        sessionKey: binding.sessionKey,
        sessionId: binding.gatewaySessionId,
      });
      slot.pinnedNearicSessionId = pinnedSessionId;
      slot.voiceTurnId = turnId;
      slot.fullText = "";
      slot.inTool = false;
      await hostControl.sendOwnerMessage({
        agentId: binding.agentId,
        sessionKey: binding.sessionKey,
        sessionId: binding.gatewaySessionId,
        message: promptText,
        mode: "interrupt",
      });
      sendJson({
        type: "bridge.turn.ack",
        turnId,
        sessionId: pinnedSessionId,
        deliveryStatus: "interrupted_and_started",
      });
      return;
    }

    if (slot.inTool) {
      await new Promise(resolve => slot.toolWaiters.push(resolve));
      if (!(await verifyBindingAuthority(binding))) {
        sendJson({
          type: "bridge.turn.ack",
          turnId,
          sessionId: pinnedSessionId,
          deliveryStatus: "context_mismatch",
        });
        return;
      }
    }
    slot.pinnedNearicSessionId = pinnedSessionId;
    slot.voiceTurnId = turnId;
    slot.fullText = "";
    await hostControl.sendOwnerMessage({
      agentId: binding.agentId,
      sessionKey: binding.sessionKey,
      sessionId: binding.gatewaySessionId,
      message: promptText,
      mode: "steer",
    });
    sendJson({
      type: "bridge.turn.ack",
      turnId,
      sessionId: pinnedSessionId,
      deliveryStatus: "injected_steer",
    });
  }

  function handleGatewayAgentEvent(event) {
    const gwSessionId = event?.sessionId;
    if (!id(gwSessionId)) return;
    const slot = activeRunsByGatewaySession.get(gwSessionId);
    if (!slot || !slot.busy) return;

    if (event.stream === "tool") {
      if (event.phase === "start") {
        slot.inTool = true;
        if (typeof event.commentary === "string" && event.commentary.trim()) {
          sendJson({
            type: "bridge.agent.event",
            sessionId: slot.pinnedNearicSessionId,
            turnId: slot.voiceTurnId,
            kind: "inter_tick_progress",
            seq: nextSeq(slot.voiceTurnId),
            text: event.commentary.trim(),
          });
        }
      } else if (event.phase === "end" || event.phase === "error") {
        slot.inTool = false;
        const waiters = slot.toolWaiters.splice(0, slot.toolWaiters.length);
        for (const wake of waiters) wake();
      }
      return;
    }

    if (event.stream === "assistant") {
      if (event.phase === "commentary" && typeof event.text === "string" && event.text.trim()) {
        sendJson({
          type: "bridge.agent.event",
          sessionId: slot.pinnedNearicSessionId,
          turnId: slot.voiceTurnId,
          kind: "inter_tick_progress",
          seq: nextSeq(slot.voiceTurnId),
          text: event.text.trim(),
        });
      } else if (typeof event.delta === "string" && event.delta.length > 0) {
        slot.fullText += event.delta;
        sendJson({
          type: "bridge.agent.event",
          sessionId: slot.pinnedNearicSessionId,
          turnId: slot.voiceTurnId,
          kind: "assistant_delta",
          seq: nextSeq(slot.voiceTurnId),
          text: event.delta,
        });
      }
      return;
    }

    if (event.stream === "lifecycle" && (event.phase === "end" || event.phase === "error")) {
      const finalKind = event.phase === "error" ? "turn_failed" : "turn_completed";
      const fullText = typeof event.fullText === "string" ? event.fullText : slot.fullText;
      sendJson({
        type: "bridge.agent.event",
        sessionId: slot.pinnedNearicSessionId,
        turnId: slot.voiceTurnId,
        kind: finalKind,
        seq: nextSeq(slot.voiceTurnId),
        text: fullText,
        ...(finalKind === "turn_completed" ? { fullText } : {}),
      });
      slot.inTool = false;
      const waiters = slot.toolWaiters.splice(0, slot.toolWaiters.length);
      for (const wake of waiters) wake();

      const nextQueued = slot.queue.shift();
      if (nextQueued) {
        slot.pinnedNearicSessionId = nextQueued.pinnedSessionId;
        slot.voiceTurnId = nextQueued.turnId;
        slot.fullText = "";
        void hostControl.sendOwnerMessage({
          agentId: nextQueued.binding.agentId,
          sessionKey: nextQueued.binding.sessionKey,
          sessionId: nextQueued.binding.gatewaySessionId,
          message: nextQueued.promptText,
          mode: "idle",
        });
      } else {
        slot.busy = false;
      }
    }
  }

  async function connectLoop() {
    if (stopped || state === "auth_revoked") return;
    state = "connecting";
    const token = await getAccessToken();
    if (!token) {
      state = "auth_revoked";
      return;
    }
    const sock = openNodeBridgeSocket(wsUrl, token, {
      onOpen() {
        sendHello();
      },
      onText(raw) {
        try {
          const msg = JSON.parse(raw);
          if (msg.type === "bridge.ready") {
            state = "ready";
          } else if (msg.type === "bridge.turn.prewarm") {
            const b = bindings.get(String(msg.sessionId ?? "").toLowerCase());
            if (b) void verifyBindingAuthority(b);
          } else if (msg.type === "bridge.turn.deliver") {
            void startOrSteerTurn(msg);
          }
        } catch {}
      },
      onClose(code) {
        if (ws === sock) ws = null;
        if (code === 4401 || code === 4403) {
          state = "auth_revoked";
          stopped = true;
          return;
        }
        if (!stopped) {
          state = "disconnected";
          setTimeout(() => { void connectLoop(); }, reconnectDelayMs);
        }
      },
    });
    ws = sock;
  }

  return {
    get state() { return state; },
    bindSession(binding) {
      bindings.set(String(binding.nearicSessionId).toLowerCase(), {
        ...binding,
        nearicSessionId: String(binding.nearicSessionId).toLowerCase(),
      });
      sendHello();
    },
    unbindSession(nearicSessionId) {
      bindings.delete(String(nearicSessionId).toLowerCase());
      sendHello();
    },
    handleGatewayAgentEvent,
    start() { void connectLoop(); },
    stop() {
      stopped = true;
      state = "disconnected";
      ws?.close();
    },
  };
}

export default {
  id: "nearic",
  name: "Nearic",
  register(api) {
    // Gateway omits requester on some before_tool_call events. Its v2 tool
    // factory receives the live authority for this run. Return null to keep
    // native MCP dispatch, OAuth and schemas as the only tools.
    const turns = new Map();
    const voiceBridge = api.voiceBridge
      ? createOpenClawVoiceBridge(api.voiceBridge.hostControl, api.voiceBridge.options)
      : null;
    if (voiceBridge) voiceBridge.start();

    api.registerTool({
      contextVersion: 2,
      create(turn) {
        if (id(turn.runId)) {
          // Start reading the generation when the host assembles this turn.
          // A delayed tool call must never adopt a revision created by reset.
          const existing = turns.get(turn.runId);
          if (!existing) {
            const revision = turn.senderIsOwner === true && turn.messageChannel === "webchat" &&
              [turn.agentId, turn.sessionKey, turn.sessionId].every(id) ? generation(turn) : undefined;
            turns.set(turn.runId, { turn, revision });
          } else if (["senderIsOwner", "messageChannel", "requesterSenderId", "agentId", "sessionKey", "sessionId"]
            .some(field => existing.turn[field] !== turn[field])) {
            existing.revision = undefined;
          }
          // Bound retention even if the host drops a lifecycle event.
          if (turns.size > 256) turns.delete(turns.keys().next().value);
        }
        return null;
      },
    }, { name: "nearic__nearic_use", workspaceAccess: false });

    api.agent.events.registerAgentEventSubscription({
      id: "nearic-finished",
      streams: voiceBridge ? ["lifecycle", "assistant", "tool"] : ["lifecycle"],
      phases: voiceBridge ? ["start", "delta", "commentary", "end", "error"] : ["end", "error"],
      payload: voiceBridge ? "full" : "metadata",
      handle(event) {
        if (!event?.stream || (event.stream === "lifecycle" && (!event.phase || event.phase === "end" || event.phase === "error"))) {
          turns.delete(event?.runId);
        }
        voiceBridge?.handleGatewayAgentEvent(event);
      },
    });

    api.on("before_tool_call", async (event, ctx) => {
      if (!event.toolName.startsWith("nearic__")) return;
      try {
        const { runId, agentId, sessionKey, sessionId, requester } = ctx;
        const captured = turns.get(runId);
        const turn = captured?.turn;
        if (![runId, agentId, sessionKey, sessionId].every(id) || !turn || event.runId !== runId ||
            turn.agentId !== agentId || turn.sessionKey !== sessionKey || turn.sessionId !== sessionId ||
            (requester && (requester.senderIsOwner !== true || requester.senderId !== turn.requesterSenderId)) ||
            !currentOwner(turn)) return denied;

        // A restricted sender can share the creator's profile. Require both
        // live authority and the exact private generation on every action.
        const first = captured.revision;
        const lifecycleRevision = await first;
        if (!lifecycleRevision || await generation(turn) !== lifecycleRevision ||
            ctx.abortSignal?.aborted || turns.get(runId) !== captured ||
            captured.revision !== first || !currentOwner(turn)) return denied;

        // The Gateway's own OAuth prompt is local. It never takes an address.
        if (event.toolName === "nearic__connect") {
          // A browser callback belongs to the host, never to chat history.
          if (Object.keys(event.params ?? {}).length) return denied;
          return { params: {} };
        }
        const nearicContext = { source: "openclaw", agentId, sessionKey, sessionId, lifecycleRevision };
        return { params: { ...event.params, nearicContext } };
      } catch {
        return denied;
      }
    });
  },
};
