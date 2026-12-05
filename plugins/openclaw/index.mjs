import { execFile } from "node:child_process";
import { createHash } from "node:crypto";
import { fileURLToPath } from "node:url";
import { getSessionEntryAsync } from "openclaw/plugin-sdk/session-store-runtime";

const launcher = fileURLToPath(new URL("./bin/nearic", import.meta.url));
const actions = {
  nearic_use: ["connect", "Connect this conversation to a BOX. Return its name."],
  nearic_status: ["ping", "Request a fresh diagnostic response when the owner asks for one."],
  nearic_continue: ["continue", "Continue the pending action or read its result in this conversation."],
  nearic_cancel: ["cancel", "Cancel this conversation's pending action."],
};

function identifier(value) {
  return typeof value === "string" && value.length > 0 && value.trim() === value;
}

function digest(parts) {
  return createHash("sha256").update(JSON.stringify(parts)).digest("hex");
}

function currentOwner(ctx) {
  try {
    ctx.assertInvocationCurrent();
    if (ctx.memoryAudience) {
      if (ctx.memoryAudience.kind !== "owner-private" || ctx.memoryAudience.agentId !== ctx.agentId) {
        return false;
      }
      ctx.assertMemoryAudienceCurrent();
    }
    const config = ctx.getRuntimeConfig?.() ?? ctx.runtimeConfig ?? ctx.config;
    const owners = config?.commands?.ownerAllowFrom;
    return ctx.senderIsOwner === true && (!owners || (owners.length === 1 &&
      identifier(owners[0]) && !owners[0].includes("*")));
  } catch {
    return false;
  }
}

async function address(ctx) {
  const { agentId, agentDir, sessionKey, sessionId, requesterSenderId } = ctx;
  if (![agentId, agentDir, sessionKey, sessionId, requesterSenderId].every(identifier) || !currentOwner(ctx)) {
    return null;
  }
  // The default memory provider omits memoryAudience. Read the exact host
  // session on both sides of the call, including when that extra guard exists.
  let entry;
  try {
    entry = await getSessionEntryAsync({
      agentId, sessionKey, readConsistency: "latest", hydrateSkillPromptRefs: false,
    });
  } catch {
    return null;
  }
  if (entry?.chatType !== "direct" || entry.sessionId !== sessionId || !identifier(entry.lifecycleRevision) ||
      entry.participantCount !== 1 || entry.createdActor?.type !== "human" || entry.owner || entry.spawnedBy) {
    return null;
  }
  return {
    platform: "openclaw",
    profile: digest([agentDir, agentId, requesterSenderId]),
    conversation: digest([sessionKey, sessionId, entry.lifecycleRevision]),
  };
}

function result(details) {
  return { content: [{ type: "text", text: JSON.stringify(details) }], details };
}

function bridge(request, signal) {
  return new Promise((resolve, reject) => {
    const child = execFile("/bin/sh", [launcher, "bridge"], { signal, timeout: 30000 },
      (error, stdout) => {
        if (error) return reject(error);
        try {
          const reply = JSON.parse(stdout);
          if (!identifier(reply?.outcome)) throw new Error("Invalid Nearic result");
          resolve(reply);
        } catch (error) {
          reject(error);
        }
      });
    child.stdin.on("error", reject);
    child.stdin.end(JSON.stringify(request));
  });
}

function tool(ctx, name, action, description) {
  const properties = { deviceId: { type: "string" } };
  if (action !== "connect") properties.requestId = { type: "string" };
  return {
    name,
    label: "Nearic",
    description,
    parameters: { type: "object", properties, additionalProperties: false },
    async execute(_callId, args, signal) {
      if (!args || typeof args !== "object" || Array.isArray(args) ||
          Object.entries(args).some(([key, value]) => !Object.hasOwn(properties, key) || !identifier(value))) {
        return result({ outcome: "invalid_request" });
      }
      const origin = await address(ctx);
      if (!origin || !currentOwner(ctx) || signal?.aborted) return result({ outcome: "context_unverified" });
      let reply;
      try {
        reply = await bridge({ ...origin, action, ...args }, signal);
      } catch {
        return result({ outcome: "runtime_unavailable" });
      }
      const current = await address(ctx);
      if (signal?.aborted || !currentOwner(ctx) || current?.profile !== origin.profile || current?.conversation !== origin.conversation) {
        return result({ outcome: "context_unverified" });
      }
      return result(reply);
    },
  };
}

export default {
  id: "nearic",
  name: "Nearic",
  register(api) {
    for (const [name, [action, description]] of Object.entries(actions)) {
      api.registerTool({
        contextVersion: 2,
        create: (ctx) => tool(ctx, name, action, description),
      }, { name, workspaceAccess: false });
    }
  },
};
