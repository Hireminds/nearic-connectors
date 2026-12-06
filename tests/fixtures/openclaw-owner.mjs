// Run only inside the fixture's disposable Gateway profile.
import { readFileSync } from "node:fs";
import { GatewayClient } from "openclaw/plugin-sdk/gateway-runtime";

const { gateway } = JSON.parse(readFileSync(process.env.HOME + "/.openclaw/openclaw.json"));
const client = new GatewayClient({
  url: "ws://127.0.0.1:" + gateway.port,
  token: gateway.auth.token,
  clientName: "cli",
  mode: "cli",
  role: "operator",
  scopes: ["operator.admin", "operator.read", "operator.write"],
  async onHelloOk() {
    try {
      await client.request(process.argv[3] === "reset" ? "sessions.reset" : "chat.send", JSON.parse(process.argv[2]));
    } catch {
      process.exitCode = 1;
    } finally {
      client.stop();
    }
  },
  onConnectError() {
    process.exitCode = 1;
    client.stop();
  },
});
client.start();
