// Exercise the installed Gateway entry with synthetic host contexts. Each
// process is a fresh registry, including when an earlier session resumes.
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
import assert from "node:assert/strict";

const plugin = (await import(pathToFileURL(process.argv[2]))).default;
const factories = new Map();
plugin.register({
  registerTool(factory, { name }) {
    assert.equal(factory.contextVersion, 2);
    factories.set(name, factory);
  },
});
assert.deepEqual([...factories.keys()].sort(), [
  "nearic_ask", "nearic_cancel", "nearic_continue", "nearic_disconnect", "nearic_logout",
  "nearic_session_status", "nearic_sessions", "nearic_status", "nearic_use", "nearic_voice_settings",
]);

const { tool, args, context, resetDuringCall } = JSON.parse(readFileSync(0, "utf8"));
let reads = 0;
const ctx = {
  agentId: "main",
  agentDir: "/fixture/agent",
  sessionKey: "agent:main:a",
  sessionId: "generation-one",
  senderIsOwner: true,
  requesterSenderId: "owner",
  memoryAudience: { kind: "owner-private", agentId: context.agentId ?? "main" },
  assertInvocationCurrent() {},
  assertMemoryAudienceCurrent() {},
  ...context,
};
globalThis.readFixtureSession = ({ agentId, sessionKey, readConsistency }) => {
  assert.equal(agentId, ctx.agentId);
  assert.equal(sessionKey, ctx.sessionKey);
  assert.equal(readConsistency, "latest");
  return {
    chatType: "direct", sessionId: ctx.sessionId, participantCount: 1, createdActor: { type: "human" },
    lifecycleRevision: ++reads > 1 && resetDuringCall ? "reset" : "original",
    ...context.entry,
  };
};
const instance = factories.get(tool).create(ctx);
const result = await instance.execute("fixture-call", args);
assert.deepEqual(JSON.parse(result.content[0].text), result.details);
process.stdout.write(JSON.stringify(result.details));
