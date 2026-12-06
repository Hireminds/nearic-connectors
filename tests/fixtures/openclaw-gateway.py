"""Measure Remote MCP metadata in a native isolated OpenClaw Gateway."""

import argparse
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
from urllib.request import ProxyHandler, build_opener

from remote_probe import MCP, plugin, serve, write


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
            self.server.actions.get_nowait()
            action, = [tool for tool in tools if tool.endswith("nearic_use")]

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


def exercise(root, assets, client, service, model):
    # Resolve the public SDK from the same installation as the Gateway.
    (root / "node_modules").mkdir()
    (root / "node_modules/openclaw").symlink_to(client.resolve().parent)
    owner = shutil.copy2(Path(__file__).with_name("openclaw-owner.mjs"), root)
    package = root / "package"
    manifest = plugin(assets, package)
    write(package / "package.json", {
        **manifest, "type": "module", "openclaw": {"extensions": ["./index.mjs"]},
    })
    write(package / "openclaw.plugin.json", {
        "id": "nearic", "name": "Nearic", "skills": ["./skills"],
        "configSchema": {"type": "object", "properties": {}, "additionalProperties": False},
        "mcpServers": {"nearic": {"url": service.url, "transport": "streamable-http"}},
    })
    (package / "index.mjs").write_text('export default { id: "nearic", name: "Nearic", register() {} };')
    archive = root / "nearic-probe.tgz"
    with tarfile.open(archive, "w:gz") as bundle:
        bundle.add(package, arcname="package")
    env = {
        "HOME": str(root), "PATH": os.environ["PATH"], "OPENCLAW_NO_RESPAWN": "1",
        "NO_PROXY": "127.0.0.1,localhost", "HTTP_PROXY": "http://127.0.0.1:1",
        "HTTPS_PROXY": "http://127.0.0.1:1",
    }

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

    def turn(key):
        model.actions.put("nearic_use")
        params = json.dumps({"sessionKey": "agent:main:" + key, "message": "probe",
                             "idempotencyKey": uuid.uuid4().hex})
        run("node", owner, params)
        assert "context_unverified" in model.replies.get(timeout=65)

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
            for key in ("owner-a", "owner-b", "owner-a"):
                turn(key)
            assert len(service.calls) == 3
            for meta, headers in service.calls:
                assert not set(meta) - {"progressToken"}, "review new Gateway metadata"
                assert not headers, "review new Gateway context headers"
            print("Gateway A/B/A sent no verified conversation address. Keep the remote package disabled.")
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
            model.actions = queue.Queue()
            model.replies = queue.Queue()
            exercise(root, args.assets.resolve(), Path(shutil.which("openclaw")), service, model)


if __name__ == "__main__":
    main()
