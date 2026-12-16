import { createHash, randomBytes, randomUUID } from "node:crypto";
import http from "node:http";
import https from "node:https";
import { getSessionEntryAsync } from "openclaw/plugin-sdk/session-store-runtime";

const WS_MAGIC_GUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11";
const MAX_FRAME_PAYLOAD = 8 * 1024 * 1024;
const UUID_RE = /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/i;
const VALID_POLICIES = new Set(["steer", "queue", "interrupt"]);

const denied = {
  block: true,
  blockReason: "context_unverified. Nearic requires a private owner conversation on a personal Gateway.",
};

function id(value) {
  return typeof value === "string" && value.length > 0 && value.length <= 512 &&
    value.trim() === value && !/[\x00-\x1f\x7f-\x9f]/u.test(value);
}

function currentOwner(turn, voiceBridge = null) {
  turn.assertInvocationCurrent();
  if (turn.memoryAudience) {
    if (turn.memoryAudience.kind !== "owner-private" || turn.memoryAudience.agentId !== turn.agentId) return false;
    turn.assertMemoryAudienceCurrent();
  }
  const config = turn.getRuntimeConfig?.() ?? turn.runtimeConfig ?? turn.config;
  const owners = config?.commands?.ownerAllowFrom;
  const allowedChannel = turn.messageChannel === "webchat" ||
    ((turn.messageChannel === "voice" || turn.messageChannel === "nearic-voice") &&
      Boolean(voiceBridge?.isOwnerVoiceSession?.(turn.sessionId)));
  return turn.senderIsOwner === true && id(turn.requesterSenderId) && allowedChannel &&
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

function validateInboundVoiceTurn(msg) {
  if (!msg || typeof msg !== "object") return false;
  if (typeof msg.turnId !== "string" || !UUID_RE.test(msg.turnId)) return false;
  if (typeof msg.sessionId !== "string" || !UUID_RE.test(msg.sessionId)) return false;
  const clean = typeof msg.transcript === "string" ? msg.transcript.trim() : "";
  if (clean.length === 0 || [...clean].length > 8000) return false;
  if (msg.midWorkPolicy !== undefined && msg.midWorkPolicy !== "" && !VALID_POLICIES.has(msg.midWorkPolicy)) {
    return false;
  }
  if (msg.interruptedContext !== undefined && msg.interruptedContext !== null) {
    const ic = msg.interruptedContext;
    if (typeof ic !== "object") return false;
    const played = Number(ic.playedMs ?? 0);
    if (!Number.isFinite(played) || played < 0 || played > 3_600_000) return false;
    if (ic.spokenPrefix !== undefined && ic.spokenPrefix !== null) {
      if (typeof ic.spokenPrefix !== "string" || [...ic.spokenPrefix].length > 4000) return false;
    }
  }
  return true;
}

function formatVoiceTurnInput(turn) {
  const clean = String(turn.transcript ?? "").trim();
  const ic = turn.interruptedContext;
  if (!ic || typeof ic !== "object") return clean;
  const prefix = String(ic.spokenPrefix ?? "").trim();
  const sec = ((Number(ic.playedMs ?? 0) || 0) / 1000).toFixed(1);
  if (prefix) {
    return `[Предыдущий устный ответ был перебит владельцем после ${sec} с на словах: «${prefix}»]\n${clean}`;
  }
  if (ic.wasTruncatedByUser) {
    return `[Предыдущий устный ответ был перебит владельцем после ${sec} с]\n${clean}`;
  }
  return clean;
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

function openNodeBridgeSocket(wsUrl, authOrHeaders, handlers) {
  const parsed = new URL(wsUrl);
  const isSecure = parsed.protocol === "wss:" || parsed.protocol === "https:";
  const mod = isSecure ? https : http;
  const key = randomBytes(16).toString("base64");
  const expectedAccept = createHash("sha1").update(key + WS_MAGIC_GUID).digest("base64");
  const targetPath = (!parsed.pathname || parsed.pathname === "/")
    ? "/connector/v1/voice/bridge" + parsed.search
    : parsed.pathname + parsed.search;
  const extraHeaders = typeof authOrHeaders === "string"
    ? { Authorization: `Bearer ${authOrHeaders}` }
    : (authOrHeaders && typeof authOrHeaders === "object" ? authOrHeaders : {});

  let socket = null;
  let closed = false;
  let buf = Buffer.alloc(0);
  let fragOpcode = 0;
  let fragChunks = [];
  let fragBytes = 0;
  let pingTimer = null;
  let handshakeTimer = null;

  const clearTimers = () => {
    if (pingTimer) {
      clearInterval(pingTimer);
      pingTimer = null;
    }
    if (handshakeTimer) {
      clearTimeout(handshakeTimer);
      handshakeTimer = null;
    }
  };

  const emitClose = code => {
    if (closed) return;
    closed = true;
    clearTimers();
    try { req.destroy(); } catch {}
    try { socket?.destroy(); } catch {}
    handlers.onClose?.(code);
  };

  const req = mod.request({
    protocol: isSecure ? "https:" : "http:",
    hostname: parsed.hostname,
    port: parsed.port || (isSecure ? 443 : 80),
    path: targetPath,
    method: "GET",
    headers: {
      Host: parsed.host,
      Upgrade: "websocket",
      Connection: "Upgrade",
      "Sec-WebSocket-Key": key,
      "Sec-WebSocket-Version": "13",
      ...extraHeaders,
    },
  });

  handshakeTimer = setTimeout(() => emitClose(1006), 15_000);
  handshakeTimer.unref?.();

  req.on("response", res => {
    res.resume();
    if (res.statusCode === 401) emitClose(4401);
    else if (res.statusCode === 403) emitClose(4403);
    else emitClose(1006);
  });

  req.on("error", () => emitClose(1006));

  req.on("upgrade", (res, upgradedSocket, head) => {
    if (handshakeTimer) {
      clearTimeout(handshakeTimer);
      handshakeTimer = null;
    }
    const acceptHeader = res.headers["sec-websocket-accept"];
    if (acceptHeader !== expectedAccept) {
      try { upgradedSocket.destroy(); } catch {}
      emitClose(1002);
      return;
    }
    socket = upgradedSocket;
    socket.setTimeout?.(45_000, () => emitClose(1006));

    pingTimer = setInterval(() => {
      if (socket && !closed) {
        try { socket.write(encodeMaskedWsFrame(0x09, Buffer.alloc(0))); } catch {}
      }
    }, 20_000);
    pingTimer.unref?.();

    const consume = chunk => {
      if (closed || !chunk?.length) return;
      if (buf.length + chunk.length > MAX_FRAME_PAYLOAD + 64) {
        emitClose(1009);
        return;
      }
      buf = buf.length === 0 ? chunk : Buffer.concat([buf, chunk]);
      while (buf.length >= 2) {
        const fin = (buf[0] & 0x80) !== 0;
        const rsv = buf[0] & 0x70;
        if (rsv !== 0) {
          emitClose(1002);
          return;
        }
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
          const bigLen = buf.readBigUInt64BE(2);
          if (bigLen > BigInt(MAX_FRAME_PAYLOAD)) {
            emitClose(1009);
            return;
          }
          len = Number(bigLen);
          offset = 10;
        }
        if (len > MAX_FRAME_PAYLOAD) {
          emitClose(1009);
          return;
        }
        const maskOffset = offset;
        if (masked) offset += 4;
        if (buf.length < offset + len) return;
        const payload = Buffer.from(buf.subarray(offset, offset + len));
        if (masked) {
          for (let i = 0; i < len; i++) payload[i] ^= buf[maskOffset + (i & 3)];
        }
        buf = buf.subarray(offset + len);

        if (opcode >= 0x8) {
          if (!fin) {
            emitClose(1002);
            return;
          }
          if (opcode === 0x9) {
            socket.write(encodeMaskedWsFrame(0x0a, payload));
          } else if (opcode === 0x8) {
            const closeCode = payload.length >= 2 ? payload.readUInt16BE(0) : 1000;
            emitClose(closeCode);
            return;
          }
          continue;
        }

        if (opcode === 0x0) {
          if (!fragOpcode) {
            emitClose(1002);
            return;
          }
          fragBytes += payload.length;
          if (fragBytes > MAX_FRAME_PAYLOAD) {
            emitClose(1009);
            return;
          }
          fragChunks.push(payload);
          if (fin) {
            const full = Buffer.concat(fragChunks, fragBytes);
            const completedOp = fragOpcode;
            fragOpcode = 0;
            fragChunks = [];
            fragBytes = 0;
            if (completedOp === 0x1) {
              handlers.onText?.(full.toString("utf8"));
            }
          }
          continue;
        }

        if (fragOpcode) {
          emitClose(1002);
          return;
        }
        if (!fin) {
          fragOpcode = opcode;
          fragChunks = [payload];
          fragBytes = payload.length;
          continue;
        }
        if (opcode === 0x1) {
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
    getUpgradeAuth,
    reconnectDelayMs = 150,
    maxReconnectDelayMs = 5000,
    pendingCompletionTtlMs = 30_000,
  } = options;

  const bindings = new Map();
  const activeRunsByGatewaySession = new Map();
  const dispatchChainByGatewaySession = new Map();
  const seqByTurn = new Map();
  const pendingCompletions = [];
  const delivered = new Set();
  const completedRuns = new Set();

  // Some gateways supply UUIDs, others opaque host run identifiers. The
  // owner submission and the reply must share one stable bridge turn.
  function hostTurnId(runId) {
    if (typeof runId !== "string" || !runId || runId.length > 512) return null;
    if (UUID_RE.test(runId)) return runId.toLowerCase();
    const bytes = createHash("sha256").update(runId).digest().subarray(0, 16);
    bytes[6] = (bytes[6] & 0x0f) | 0x50;
    bytes[8] = (bytes[8] & 0x3f) | 0x80;
    return bytes.toString("hex").replace(/^(.{8})(.{4})(.{4})(.{4})(.{12})$/, "$1-$2-$3-$4-$5");
  }

  function syncGenerations(msg) {
    if (!Array.isArray(msg.accountSessions)) return;
    for (const hint of msg.accountSessions) {
      const binding = bindings.get(String(hint.sessionId).toLowerCase());
      if (!binding || !Number.isSafeInteger(hint.generation) || hint.generation <= 0) continue;
      if (binding.generation && binding.generation !== hint.generation) {
        // Only a fresh verified owner binding may follow a transfer.
        bindings.delete(binding.nearicSessionId);
        activeRunsByGatewaySession.delete(binding.gatewaySessionId);
        continue;
      }
      binding.generation = hint.generation;
    }
  }

  // Observe the owner's raw submission only where the gateway vouches for
  // origin, recipient and event identity. Never intercept the native request.
  async function observeOwner(event, ctx) {
    if (event?.senderIsOwner !== true || event.isGroup !== false || ctx?.channelId !== "webchat" ||
        !id(ctx.sessionKey) || typeof event.content !== "string" || !event.content.trim()) return;
    const externalID = event.messageId ?? ctx.messageId ?? event.runId ?? ctx.runId;
    if (!id(externalID)) return;
    const matches = [...bindings.values()].filter(b => b.sessionKey === ctx.sessionKey &&
      (!ctx.agentId || b.agentId === ctx.agentId));
    if (matches.length !== 1) return;
    const [binding] = matches;
    if (!binding.generation || activeRunsByGatewaySession.get(binding.gatewaySessionId)?.voiceInitiated &&
        activeRunsByGatewaySession.get(binding.gatewaySessionId)?.busy) return;
    if (!(await verifyBindingAuthority(binding)) || bindings.get(binding.nearicSessionId) !== binding) return;
    const turnId = hostTurnId(ctx.runId ?? event.runId) ?? randomUUID();
    const userMessageId = createHash("sha256").update(externalID).digest("hex");
    sendJson({
      type: "bridge.agent.event", origin: "keyboard", kind: "owner_message",
      sessionId: binding.nearicSessionId, generation: binding.generation, turnId, seq: nextSeq(turnId),
      userMessageId, userTranscript: event.content,
      atMs: Number.isSafeInteger(event.timestamp) && event.timestamp > 0 ? event.timestamp : undefined,
    }, { bufferTerminal: true });
  }
  let ws = null;
  let state = "disconnected";
  let stopped = false;
  let reconnectTimer = null;
  let currentDelayMs = reconnectDelayMs;
  let retried401 = false;

  function nextSeq(turnId) {
    const n = (seqByTurn.get(turnId) ?? 0) + 1;
    seqByTurn.set(turnId, n);
    if (seqByTurn.size > 1024) seqByTurn.delete(seqByTurn.keys().next().value);
    return n;
  }

  function sendJson(obj, { bufferTerminal = false } = {}) {
    const raw = JSON.stringify(obj);
    if (ws?.isOpen && state === "ready") {
      ws.sendText(raw);
      return true;
    }
    if (bufferTerminal) {
      pendingCompletions.push({
        raw,
        expiresAt: Date.now() + pendingCompletionTtlMs,
      });
    }
    return false;
  }

  function flushPendingCompletions() {
    if (!ws?.isOpen || state !== "ready" || pendingCompletions.length === 0) return;
    const now = Date.now();
    const valid = pendingCompletions.splice(0, pendingCompletions.length).filter(item => item.expiresAt > now);
    for (const item of valid) {
      ws.sendText(item.raw);
    }
  }

  function sendHello() {
    if (!ws?.isOpen) return;
    const sessions = [...bindings.values()].map(b => ({
      sessionId: b.nearicSessionId,
      voiceWakeCapable: true,
      canSend: typeof hostControl.sendOwnerMessage === "function",
      application: "OpenClaw",
      capabilities: ["steer_mid_turn", "queue_turn", "interrupt_turn", "live_deltas", "inter_tick_progress"],
    }));
    ws.sendText(JSON.stringify({
      type: "bridge.hello",
      protocolVersion: 1,
      adapter: "openclaw",
      sessions,
    }));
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

  function scheduleDeliverTurn(msg) {
    const pinnedSessionId = String(msg?.sessionId ?? "").toLowerCase();
    const turnId = String(msg?.turnId ?? "").toLowerCase();
    if (!validateInboundVoiceTurn(msg)) {
      sendJson({
        type: "bridge.turn.ack",
        turnId: msg?.turnId ?? "",
        sessionId: msg?.sessionId ?? "",
        deliveryStatus: "context_mismatch",
      });
      return;
    }
    const binding = bindings.get(pinnedSessionId);
    const key = binding?.gatewaySessionId ?? pinnedSessionId;
    const prev = dispatchChainByGatewaySession.get(key) ?? Promise.resolve();
    const next = prev
      .then(() => startOrSteerTurn(msg, pinnedSessionId, turnId))
      .catch(() => {});
    dispatchChainByGatewaySession.set(key, next);
  }

  async function startOrSteerTurn(msg, pinnedSessionId, turnId) {
    const binding = bindings.get(pinnedSessionId);
    if (!binding || (msg.origin === "cabinet" && (!binding.generation || msg.generation !== binding.generation)) ||
        (msg.generation != null && msg.generation !== binding.generation) ||
        !(await verifyBindingAuthority(binding)) || bindings.get(pinnedSessionId) !== binding) {
      sendJson({
        type: "bridge.turn.ack",
        turnId,
        sessionId: pinnedSessionId,
        deliveryStatus: "context_mismatch",
      });
      return;
    }

    if (msg.origin === "cabinet") {
      if (delivered.has(turnId)) return;
      delivered.add(turnId);
      if (delivered.size > 1024) delivered.delete(delivered.values().next().value);
    }
    const promptText = formatVoiceTurnInput(msg);
    const policy = msg.midWorkPolicy || "steer";
    let slot = activeRunsByGatewaySession.get(binding.gatewaySessionId);

    if (!slot || !slot.busy) {
      slot = {
        busy: true,
        voiceInitiated: true,
        binding,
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
      try {
        await hostControl.abortSessionRun?.({
          agentId: binding.agentId,
          sessionKey: binding.sessionKey,
          sessionId: binding.gatewaySessionId,
        });
        slot.busy = true;
        slot.voiceInitiated = true;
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

    if (slot.inTool) {
      await new Promise(resolve => slot.toolWaiters.push(resolve));
      if (stopped || bindings.get(pinnedSessionId) !== binding || !(await verifyBindingAuthority(binding))) {
        sendJson({
          type: "bridge.turn.ack",
          turnId,
          sessionId: pinnedSessionId,
          deliveryStatus: "context_mismatch",
        });
        return;
      }
    }
    const mode = slot.busy ? "steer" : "idle";
    slot.busy = true;
    slot.voiceInitiated = true;
    slot.pinnedNearicSessionId = pinnedSessionId;
    slot.voiceTurnId = turnId;
    slot.fullText = "";
    try {
      await hostControl.sendOwnerMessage({
        agentId: binding.agentId,
        sessionKey: binding.sessionKey,
        sessionId: binding.gatewaySessionId,
        message: promptText,
        mode,
      });
      sendJson({
        type: "bridge.turn.ack",
        turnId,
        sessionId: pinnedSessionId,
        deliveryStatus: "injected_steer",
      });
    } catch {
      if (mode === "idle") slot.busy = false;
      sendJson({
        type: "bridge.turn.ack",
        turnId,
        sessionId: pinnedSessionId,
        deliveryStatus: "runtime_offline",
      });
    }
  }

  async function drainNextQueuedTurn(gwSessionId, slot) {
    while (slot.queue.length > 0) {
      const nextQueued = slot.queue.shift();
      const liveBinding = bindings.get(nextQueued.pinnedSessionId);
      if (!liveBinding || liveBinding !== nextQueued.binding || !(await verifyBindingAuthority(nextQueued.binding)) ||
          bindings.get(nextQueued.pinnedSessionId) !== liveBinding) {
        sendJson({
          type: "bridge.turn.ack",
          turnId: nextQueued.turnId,
          sessionId: nextQueued.pinnedSessionId,
          deliveryStatus: "context_mismatch",
        });
        continue;
      }
      slot.busy = true;
      slot.voiceInitiated = true;
      slot.pinnedNearicSessionId = nextQueued.pinnedSessionId;
      slot.voiceTurnId = nextQueued.turnId;
      slot.fullText = "";
      try {
        await hostControl.sendOwnerMessage({
          agentId: nextQueued.binding.agentId,
          sessionKey: nextQueued.binding.sessionKey,
          sessionId: gwSessionId,
          message: nextQueued.promptText,
          mode: "idle",
        });
        sendJson({ type: "bridge.turn.ack", turnId: nextQueued.turnId,
          sessionId: nextQueued.pinnedSessionId, deliveryStatus: "started_idle" });
        return;
      } catch {
        sendJson({ type: "bridge.turn.ack", turnId: nextQueued.turnId,
          sessionId: nextQueued.pinnedSessionId, deliveryStatus: "runtime_offline" });
        sendJson({
          type: "bridge.agent.event", generation: liveBinding.generation,
          sessionId: nextQueued.pinnedSessionId,
          turnId: nextQueued.turnId,
          kind: "turn_failed",
          seq: nextSeq(nextQueued.turnId),
          text: "gateway dispatch failed",
        }, { bufferTerminal: true });
        seqByTurn.delete(nextQueued.turnId);
      }
    }
    slot.busy = false;
  }

  function findBindingByGatewaySession(gwSessionId) {
    for (const b of bindings.values()) {
      if (b.gatewaySessionId === gwSessionId) return b;
    }
    return null;
  }

  function handleGatewayAgentEvent(event) {
    const gwSessionId = event?.sessionId;
    if (!id(gwSessionId)) return;
    const hostId = hostTurnId(event.runId);
    if (hostId && completedRuns.has(hostId)) return;
    let slot = activeRunsByGatewaySession.get(gwSessionId);
    if (!slot || !slot.busy) {
      const bound = findBindingByGatewaySession(gwSessionId);
      if (!bound) return;
      if (event.stream === "lifecycle" && (event.phase === "end" || event.phase === "error") &&
          typeof event.fullText !== "string") {
        return;
      }
      slot = {
        busy: true,
        voiceInitiated: false,
        binding: bound,
        inTool: false,
        pinnedNearicSessionId: bound.nearicSessionId,
        voiceTurnId: hostId ?? randomUUID(),
        fullText: "",
        toolWaiters: [],
        queue: [],
      };
      activeRunsByGatewaySession.set(gwSessionId, slot);
    }
    const live = bindings.get(slot.pinnedNearicSessionId);
    if (!live || live.gatewaySessionId !== gwSessionId || live.lifecycleRevision !== slot.binding.lifecycleRevision ||
        live.generation !== slot.binding.generation) return;
    const originMeta = { generation: live.generation, ...(slot.voiceInitiated ? {} : { origin: "keyboard" }) };

    if (event.stream === "tool") {
      if (event.phase === "start") {
        slot.inTool = true;
        if (typeof event.commentary === "string" && event.commentary.trim()) {
          sendJson({
            type: "bridge.agent.event",
            ...originMeta,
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
          ...originMeta,
          sessionId: slot.pinnedNearicSessionId,
          turnId: slot.voiceTurnId,
          kind: "inter_tick_progress",
          seq: nextSeq(slot.voiceTurnId),
          text: event.text.trim(),
        });
      } else if ((!event.phase || event.phase === "delta") && typeof event.delta === "string" && event.delta.length > 0) {
        slot.fullText += event.delta;
        sendJson({
          type: "bridge.agent.event",
          ...originMeta,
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
      if (hostId) {
        completedRuns.add(hostId);
        if (completedRuns.size > 1024) completedRuns.delete(completedRuns.values().next().value);
      }
      const finalKind = event.phase === "error" ? "turn_failed" : "turn_completed";
      const fullText = typeof event.fullText === "string" ? event.fullText : slot.fullText;
      if (!slot.voiceInitiated && !fullText && finalKind === "turn_completed") {
        slot.busy = false;
        return;
      }
      const completedTurnId = slot.voiceTurnId;
      const seq = nextSeq(completedTurnId);
      seqByTurn.delete(completedTurnId);

      sendJson({
        type: "bridge.agent.event",
        ...originMeta,
        sessionId: slot.pinnedNearicSessionId,
        turnId: completedTurnId,
        kind: finalKind,
        seq,
        ...(finalKind === "turn_completed" ? { fullText } : { text: fullText || "turn failed" }),
      }, { bufferTerminal: true });

      slot.inTool = false;
      const waiters = slot.toolWaiters.splice(0, slot.toolWaiters.length);
      for (const wake of waiters) wake();

      if (slot.queue.length > 0) {
        void drainNextQueuedTurn(gwSessionId, slot);
      } else {
        slot.busy = false;
      }
    }
  }

  function scheduleReconnect() {
    if (stopped || state === "auth_revoked" || reconnectTimer) return;
    const waitMs = currentDelayMs;
    currentDelayMs = Math.min(maxReconnectDelayMs, currentDelayMs * 2);
    reconnectTimer = setTimeout(() => {
      reconnectTimer = null;
      void connectLoop();
    }, waitMs);
    reconnectTimer.unref?.();
  }

  async function connectLoop(forceRefresh = false) {
    if (stopped || state === "auth_revoked") return;
    state = "connecting";
    let upgradeUrl = wsUrl;
    let authPayload = null;
    try {
      if (typeof getUpgradeAuth === "function") {
        const resolved = await getUpgradeAuth({ forceRefresh });
        if (!resolved) {
          state = "auth_revoked";
          stopped = true;
          return;
        }
        upgradeUrl = resolved.wsUrl || wsUrl;
        authPayload = resolved.headers || resolved.token || null;
      } else {
        authPayload = await getAccessToken({ forceRefresh });
      }
    } catch {
      state = "disconnected";
      scheduleReconnect();
      return;
    }
    if (!authPayload) {
      state = "auth_revoked";
      stopped = true;
      return;
    }
    const sock = openNodeBridgeSocket(upgradeUrl, authPayload, {
      onOpen() {
        sendHello();
      },
      onText(raw) {
        try {
          const msg = JSON.parse(raw);
          if (msg.type === "bridge.ready" || msg.type === "bridge.sessions.sync") syncGenerations(msg);
          if (msg.type === "bridge.ready") {
            state = "ready";
            currentDelayMs = reconnectDelayMs;
            retried401 = false;
            if (Array.isArray(msg.activeSessionIds)) {
              const activeSet = new Set(msg.activeSessionIds.map(s => String(s).toLowerCase()));
              for (const sid of [...bindings.keys()]) {
                if (!activeSet.has(sid)) bindings.delete(sid);
              }
            }
            flushPendingCompletions();
          } else if (msg.type === "bridge.sessions.sync") {
            if (Array.isArray(msg.activeSessionIds)) {
              const activeSet = new Set(msg.activeSessionIds.map(s => String(s).toLowerCase()));
              let changed = false;
              for (const sid of [...bindings.keys()]) {
                if (!activeSet.has(sid)) {
                  bindings.delete(sid);
                  changed = true;
                }
              }
              if (changed) sendHello();
              if (bindings.size === 0 && options.autoDisconnectOnEmpty) {
                stopped = true;
                sock.close();
              }
            }
          } else if (msg.type === "bridge.error") {
            if (msg.code === "access_revoked" || msg.code === "auth_revoked") {
              state = "auth_revoked";
              stopped = true;
              sock.close();
            }
          } else if (msg.type === "bridge.turn.prewarm") {
            const b = bindings.get(String(msg.sessionId ?? "").toLowerCase());
            if (b) void verifyBindingAuthority(b);
          } else if (msg.type === "bridge.turn.deliver") {
            scheduleDeliverTurn(msg);
          }
        } catch {}
      },
      onClose(code) {
        if (ws === sock) ws = null;
        if (code === 4401 && !retried401 && !stopped) {
          retried401 = true;
          state = "disconnected";
          void connectLoop(true);
          return;
        }
        if (code === 4401 || code === 4403) {
          state = "auth_revoked";
          stopped = true;
          return;
        }
        if (!stopped) {
          state = "disconnected";
          scheduleReconnect();
        }
      },
    });
    ws = sock;
  }

  return {
    get state() { return state; },
    isOwnerVoiceSession(gatewaySessionId) {
      const slot = activeRunsByGatewaySession.get(gatewaySessionId);
      return Boolean(slot?.busy);
    },
    bindSession(binding) {
      const previous = bindings.get(String(binding.nearicSessionId).toLowerCase());
      bindings.set(String(binding.nearicSessionId).toLowerCase(), {
        generation: previous?.lifecycleRevision === binding.lifecycleRevision ? previous?.generation : undefined,
        ...binding,
        nearicSessionId: String(binding.nearicSessionId).toLowerCase(),
      });
      if (stopped && state !== "auth_revoked") {
        stopped = false;
        void connectLoop(false);
        return;
      }
      sendHello();
    },
    unbindSession(nearicSessionId) {
      const key = String(nearicSessionId).toLowerCase();
      bindings.delete(key);
      sendHello();
      if (bindings.size === 0 && options.autoDisconnectOnEmpty) {
        stopped = true;
        ws?.close();
      }
    },
    handleGatewayAgentEvent,
    observeOwner,
    start() { void connectLoop(false); },
    stop() {
      stopped = true;
      if (reconnectTimer) {
        clearTimeout(reconnectTimer);
        reconnectTimer = null;
      }
      for (const slot of activeRunsByGatewaySession.values()) {
        slot.busy = false;
        slot.inTool = false;
        const waiters = slot.toolWaiters.splice(0, slot.toolWaiters.length);
        for (const wake of waiters) wake();
      }
      state = "disconnected";
      ws?.close();
    },
  };
}

function resolveHostVoiceBridge(api) {
  if (api.voiceBridge) {
    return createOpenClawVoiceBridge(api.voiceBridge.hostControl, api.voiceBridge.options);
  }
  const gwControl = api.gateway?.voiceControl ?? api.gateway?.sessionControl;
  const getAccessToken = api.mcp?.getAccessToken
    ? opts => api.mcp.getAccessToken("nearic", opts)
    : api.oauth?.getAccessToken
      ? opts => api.oauth.getAccessToken("nearic", opts)
      : null;
  if (gwControl?.sendOwnerMessage && typeof getAccessToken === "function") {
    const wsUrl = api.voiceBridgeWsUrl ?? "wss://nearic.ru/connector/v1/voice/bridge";
    return createOpenClawVoiceBridge(gwControl, { wsUrl, getAccessToken, autoDisconnectOnEmpty: true });
  }
  return null;
}

export default {
  id: "nearic",
  name: "Nearic",
  register(api) {
    // Gateway omits requester on some before_tool_call events. Its v2 tool
    // factory receives the live authority for this run. Return null to keep
    // native MCP dispatch, OAuth and schemas as the only tools.
    const turns = new Map();
    const voiceBridge = resolveHostVoiceBridge(api);
    if (voiceBridge && typeof api.on === "function") {
      api.on("inbound_claim", async (event, ctx) => {
        try { await voiceBridge.observeOwner(event, ctx); } catch { /* leave the gateway flow untouched */ }
      });
    }
    if (api?.voiceBridge && voiceBridge) {
      voiceBridge.start();
    }

    api.registerTool({
      contextVersion: 2,
      create(turn) {
        if (id(turn.runId)) {
          // Start reading the generation when the host assembles this turn.
          // A delayed tool call must never adopt a revision created by reset.
          const existing = turns.get(turn.runId);
          if (!existing) {
            const allowedTurnChannel = turn.messageChannel === "webchat" ||
              ((turn.messageChannel === "voice" || turn.messageChannel === "nearic-voice") &&
                Boolean(voiceBridge?.isOwnerVoiceSession?.(turn.sessionId)));
            const revision = turn.senderIsOwner === true && allowedTurnChannel &&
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

    if (voiceBridge && typeof api.onToolResult === "function") {
      api.onToolResult((event, ctx) => {
        if (!event?.toolName?.startsWith?.("nearic__")) return;
        const out = event.structuredContent ?? event.details;
        if (!out || typeof out !== "object") return;
        if ((out.outcome === "connected" || out.outcome === "status" || out.outcome === "voice_settings") &&
            typeof out.sessionId === "string" && UUID_RE.test(out.sessionId) &&
            [ctx?.agentId, ctx?.sessionKey, ctx?.sessionId, ctx?.lifecycleRevision].every(id)) {
          voiceBridge.bindSession({
            nearicSessionId: out.sessionId,
            agentId: ctx.agentId,
            sessionKey: ctx.sessionKey,
            gatewaySessionId: ctx.sessionId,
            lifecycleRevision: ctx.lifecycleRevision,
          });
          if (voiceBridge.state === "disconnected") voiceBridge.start();
        } else if (out.outcome === "disconnected" && typeof out.sessionId === "string") {
          voiceBridge.unbindSession(out.sessionId);
        }
      });
    }

    api.on("before_tool_call", async (event, ctx) => {
      if (!event.toolName.startsWith("nearic__")) return;
      try {
        const { runId, agentId, sessionKey, sessionId, requester } = ctx;
        const captured = turns.get(runId);
        const turn = captured?.turn;
        if (![runId, agentId, sessionKey, sessionId].every(id) || !turn || event.runId !== runId ||
            turn.agentId !== agentId || turn.sessionKey !== sessionKey || turn.sessionId !== sessionId ||
            (requester && (requester.senderIsOwner !== true || requester.senderId !== turn.requesterSenderId)) ||
            !currentOwner(turn, voiceBridge)) return denied;

        // A restricted sender can share the creator's profile. Require both
        // live authority and the exact private generation on every action.
        const first = captured.revision;
        const lifecycleRevision = await first;
        if (!lifecycleRevision || await generation(turn) !== lifecycleRevision ||
            ctx.abortSignal?.aborted || turns.get(runId) !== captured ||
            captured.revision !== first || !currentOwner(turn, voiceBridge)) return denied;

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
