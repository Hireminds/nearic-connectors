// Exercise the packaged hook with only the public Gateway session reader stubbed.
import assert from "node:assert/strict";
import { mkdtemp, mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { execFileSync } from "node:child_process";
import { pathToFileURL } from "node:url";

const root = await mkdtemp(join(tmpdir(), "gateway-guard-"));
try {
  execFileSync("tar", ["-xzf", join(process.argv[2], "nearic-openclaw.tgz"), "-C", root]);
  const sdk = join(root, "node_modules/openclaw");
  await mkdir(sdk, { recursive: true });
  await writeFile(join(sdk, "package.json"), JSON.stringify({
    exports: { "./plugin-sdk/session-store-runtime": "./read.mjs" },
  }));
  await writeFile(join(sdk, "read.mjs"), "export const getSessionEntryAsync = query => globalThis.lookup(query);");
  const manifest = JSON.parse(await readFile(join(root, "package/openclaw.plugin.json")));
  const plugin = (await import(pathToFileURL(join(root, "package/index.mjs")))).default;
  let create, finish, before;
  plugin.register({
    registerTool(factory, metadata) {
      assert.ok(manifest.contracts.tools.includes(metadata.name));
      assert.equal(factory.contextVersion, 2);
      create = factory.create;
    },
    agent: { events: { registerAgentEventSubscription(subscription) { finish = subscription.handle; } } },
    on(name, handler) { assert.equal(name, "before_tool_call"); before = handler; },
  });
  const ctx = { runId: "turn", agentId: "main", sessionKey: "chat", sessionId: "host" };
  const turn = {
    ...ctx, senderIsOwner: true, requesterSenderId: "cli", messageChannel: "webchat",
    assertInvocationCurrent() {}, config: {},
  };
  const entry = {
    sessionId: ctx.sessionId, lifecycleRevision: "initial", chatType: "direct",
    createdActor: { type: "human", source: "profile", id: "gateway-owner" },
    participantCount: 1, participants: [{ identity: { type: "profile", id: "gateway-owner" } }],
  };
  const event = {
    toolName: "nearic__nearic_use", runId: ctx.runId,
    params: { session: "chosen", nearicContext: { sessionId: "forged", source: "other" } },
  };
  const deny = async (action = event, host = ctx) => {
    const result = await before(action, host);
    assert.equal(result.block, true);
    assert.match(result.blockReason, /context_unverified/);
    assert.equal(result.params, undefined);
  };
  globalThis.lookup = () => entry;
  assert.equal(await before({ toolName: "other__nearic_use" }, ctx), undefined);
  await deny(); // No factory authority.
  for (const change of [
    { senderIsOwner: false }, { requesterSenderId: undefined }, { messageChannel: "telegram" },
    { sessionId: "other" }, { sessionKey: "other" }, { agentId: "other" },
    { memoryAudience: { kind: "conversation" } }, { assertInvocationCurrent: undefined },
    { config: { commands: { ownerAllowFrom: ["*"] } } },
    { config: { commands: { ownerAllowFrom: ["one", "two"] } } },
    { config: { gateway: { sessionControl: { steeringEnabled: true } } } },
  ]) {
    finish(ctx);
    assert.equal(create({ ...turn, ...change }), null);
    for (const action of ["nearic_use", "nearic_sessions", "nearic_logout"]) {
      await deny({ ...event, toolName: "nearic__" + action });
    }
  }
  finish(ctx);
  create(turn);
  for (const change of [
    { chatType: "group" }, { participantCount: 2 }, { participants: [] }, { createdActor: {} },
    { participants: [{ identity: { type: "profile", id: "other" } }] },
    { spawnedBy: "other" }, { owner: "other" }, { lifecycleRevision: "" }, { sessionId: "stale" },
  ]) {
    globalThis.lookup = () => ({ ...entry, ...change });
    await deny();
  }
  globalThis.lookup = () => { throw Error("read failure"); };
  await deny();
  globalThis.lookup = () => entry;
  await deny(event, { ...ctx, requester: { senderIsOwner: true, senderId: "other" } });
  await deny(event, { ...ctx, abortSignal: { aborted: true } });
  const expected = { source: "openclaw", agentId: "main", sessionKey: "chat", sessionId: "host", lifecycleRevision: "initial" };
  assert.deepEqual(await before(event, ctx), { params: { session: "chosen", nearicContext: expected } });
  assert.equal(event.params.nearicContext.sessionId, "forged");
  const connect = { ...event, toolName: "nearic__connect" };
  await deny({ ...connect, params: { callbackUrl: "synthetic" } });
  assert.deepEqual(await before({ ...connect, params: {} }, ctx), { params: {} });
  globalThis.lookup = () => ({ ...entry, lifecycleRevision: "reset-before-first-call" });
  await deny();
  globalThis.lookup = () => { finish(ctx); return entry; };
  await deny(); // Authority expired during the session read.
  globalThis.lookup = () => entry;
  await deny();
  console.log("Packaged OpenClaw hook rejected missing, shared, stale and conflicting authority.");
} finally {
  await rm(root, { recursive: true, force: true });
}
