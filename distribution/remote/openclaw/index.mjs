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

export default {
  id: "nearic",
  name: "Nearic",
  register(api) {
    // Gateway omits requester on some before_tool_call events. Its v2 tool
    // factory receives the live authority for this run. Return null to keep
    // native MCP dispatch, OAuth and schemas as the only tools.
    const turns = new Map();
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
      id: "nearic-finished", streams: ["lifecycle"], phases: ["end", "error"], payload: "metadata",
      handle(event) { turns.delete(event.runId); },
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
