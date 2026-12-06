"""Measure Remote MCP metadata in a native isolated OpenClaw Gateway."""

import argparse
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler
import json
import os
from pathlib import Path
import queue
import secrets
import shutil
import socket
import subprocess
import tempfile
import tarfile
import time
import uuid
from urllib.parse import urlsplit
from urllib.request import ProxyHandler, build_opener

from remote_probe import MCP, serve, write


class Model(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        tools = [tool["function"]["name"] for tool in request.get("tools", [])]
        last = request.get("messages", [{}])[-1]
        action = None
        if last.get("role") == "tool":
            self.server.replies.put(last["content"])
        elif not self.server.actions.empty():
            requested = self.server.actions.get_nowait()
            action, = [tool for tool in tools if tool.endswith("__" + requested)]

        delta = {"role": "assistant", "content": "done"}
        if action:
            call = {"name": action, "arguments": "{}"}
            delta = {"role": "assistant", "tool_calls": [
                {"index": 0, "id": "call" + uuid.uuid4().hex, "type": "function", "function": call},
            ]}
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        for part, reason in ((delta, None), ({}, "tool_calls" if action else "stop")):
            data = {"id": "chatcmpl-fixture", "created": int(time.time()), "object": "chat.completion.chunk",
                    "model": "fixture", "choices": [{"index": 0, "delta": part, "finish_reason": reason}]}
            self.wfile.write(("data: " + json.dumps(data) + "\n\n").encode())
        self.wfile.write(b"data: [DONE]\n\n")


@contextmanager
def gateway(root, assets, client, url, model, cert=None):
    assert urlsplit(url).hostname in {"127.0.0.1", "localhost"}
    client = Path(client)
    model.actions = queue.Queue()
    # Resolve the public SDK from the same installation as the Gateway.
    (root / "node_modules").mkdir()
    (root / "node_modules/openclaw").symlink_to(client.resolve().parent)
    owner = shutil.copy2(Path(__file__).with_name("openclaw-owner.mjs"), root)
    package = root / "package"
    with tarfile.open(Path(assets) / "nearic-openclaw.tgz") as bundle:
        bundle.extractall(root, filter="data")
    manifest = package / "openclaw.plugin.json"
    spec = json.loads(manifest.read_text())
    config = spec["mcpServers"]["nearic"]
    assert config["auth"] == "oauth" and config["oauth"]["scope"] == "nearic:sessions"
    config["url"] = url
    if cert is None:  # Local addressing probe only. The OAuth fixture keeps all native auth settings.
        del config["auth"], config["oauth"]
    write(manifest, spec)
    archive = root / "nearic-probe.tgz"
    with tarfile.open(archive, "w:gz") as bundle:
        bundle.add(package, arcname="package")
    env = {
        "HOME": str(root), "PATH": os.environ["PATH"], "OPENCLAW_NO_RESPAWN": "1",
        "NO_PROXY": "127.0.0.1,localhost", "HTTP_PROXY": "http://127.0.0.1:1",
        "HTTPS_PROXY": "http://127.0.0.1:1",
    }

    if cert is not None:
        env["NODE_EXTRA_CA_CERTS"] = str(cert)

    def run(*command):
        subprocess.run(command, cwd=root, env=env, capture_output=True, timeout=180, check=True)

    run(client, "plugins", "install", "--force", "--accept-capabilities", archive)
    config = root / ".openclaw/openclaw.json"
    settings = json.loads(config.read_text())
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    settings["gateway"] = {"mode": "local", "port": port,
                           "auth": {"mode": "token", "token": secrets.token_urlsafe(32)}}
    settings["models"] = {"providers": {"fixture": {
        "baseUrl": f"http://127.0.0.1:{model.server_port}/v1", "apiKey": "fixture",
        "api": "openai-completions",
        "models": [{"id": "fixture", "name": "Fixture", "contextWindow": 128000, "maxTokens": 1024}],
    }}}
    settings["agents"] = {"defaults": {"model": {"primary": "fixture/fixture"}}}
    settings["plugins"]["allow"] = ["nearic", "openai", "memory-core"]
    settings["tools"] = {"toolSearch": False}
    config.write_text(json.dumps(settings))

    def turn(key, *, owner_call=True):
        model.actions.put(model.tool)
        params = json.dumps({"sessionKey": "agent:main:" + key, "message": "probe",
                             "idempotencyKey": uuid.uuid4().hex})
        if owner_call:
            run("node", owner, params)
        else:
            run(client, "gateway", "call", "chat.send", "--params", params)
        return model.replies.get(timeout=120)

    log = root / "gateway.log"
    with log.open("w") as output:
        process = subprocess.Popen([client, "gateway", "run", "--bind", "loopback"], cwd=root, env=env,
                                   stdout=output, stderr=output)
        try:
            local = build_opener(ProxyHandler({}))
            for _ in range(180):
                if process.poll() is not None:
                    raise AssertionError("Gateway exited during startup")
                try:
                    with local.open(f"http://127.0.0.1:{port}/readyz", timeout=2) as response:
                        if response.status == 200:
                            break
                except OSError:
                    pass
                time.sleep(1)
            else:
                raise AssertionError("Gateway startup timeout")
            yield env, turn
        finally:
            process.terminate()
            try:
                process.wait(timeout=45)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("assets", type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="nearic-gateway-host-") as tmp:
        root = Path(tmp)
        with serve(MCP) as service, serve(Model) as model:
            with gateway(root, args.assets, shutil.which("openclaw"), service.url, model) as (_, turn):
                for key in ("owner-a", "owner-b", "owner-a"):
                    assert "context_unverified" in turn(key)
                addresses = [address for address, _, _ in service.calls]
                first, second, resumed = addresses
                assert first == resumed and first["sessionId"] != second["sessionId"]
                for key, address in zip(("owner-a", "owner-b"), addresses):
                    assert address == {"source": "openclaw", "agentId": "main", "sessionKey": "agent:main:" + key,
                                       "sessionId": address["sessionId"]}
                assert "context_unverified" in turn("restricted", owner_call=False)
                assert len(service.calls) == 3, "restricted caller reached the MCP server"
                print("Gateway A/B/A and rejection before dispatch verified")


if __name__ == "__main__":
    main()
