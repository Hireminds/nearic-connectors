"""Run the release in a real npm OpenClaw Gateway with isolated loopback services."""

import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import queue
import secrets
import shutil
import socket
import subprocess
import tempfile
import threading
import time
import uuid
from urllib.request import ProxyHandler, build_opener

from runtime_service import fixture


class Model(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        tools = [tool["function"]["name"] for tool in request.get("tools", [])]
        last = request.get("messages", [{}])[-1]
        action = None
        if last.get("role") == "tool":
            envelope = json.loads(last["content"])
            self.server.replies.put(json.loads(envelope["result"]["content"][0]["text"]))
        elif "dispatch_action" in tools:
            action = self.server.actions.get_nowait()

        delta = {"role": "assistant", "content": "done"}
        if action:
            call = {"name": "dispatch_action", "arguments": json.dumps({"id": action, "args": {}})}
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
    shutil.copy2(assets / "nearic-linux-amd64", root / "nearic")
    (root / "nearic").chmod(0o755)
    env = {
        "HOME": str(root), "PATH": str(root) + os.pathsep + os.environ["PATH"],
        "OPENCLAW_NO_RESPAWN": "1", "NEARIC_ORIGIN": service.origin,
        "NEARIC_CA_FILE": str(service.cert), "SSL_CERT_FILE": str(service.cert),
        "NO_PROXY": "127.0.0.1,localhost", "HTTP_PROXY": "http://127.0.0.1:1",
        "HTTPS_PROXY": "http://127.0.0.1:1",
    }

    def run(*command):
        subprocess.run(command, cwd=root, env=env, capture_output=True, timeout=180, check=True)

    run(client, "plugins", "install", "--force", "--accept-capabilities", assets / "nearic-openclaw.tgz")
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
    settings["tools"] = {"allow": ["nearic_use", "nearic_continue", "nearic_status", "nearic_cancel",
                                     "nearic_session_status", "nearic_sessions", "nearic_disconnect", "nearic_logout", "nearic_login", "nearic_account"]}
    config.write_text(json.dumps(settings))

    def turn(key, action, expected, *, owner_call=True):
        model.actions.put(action)
        params = json.dumps({"sessionKey": "agent:main:" + key, "message": action,
                             "idempotencyKey": uuid.uuid4().hex})
        if owner_call:
            run("node", owner, params)
        else:
            run(client, "gateway", "call", "chat.send", "--params", params)
        reply = model.replies.get(timeout=120)
        assert reply["outcome"] == expected, (key, action, reply["outcome"])
        print(key, action, expected, flush=True)
        return reply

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
            turn("owner-a", "nearic_use", "authorization_pending")
            service.approved = True
            time.sleep(1.1)
            first = turn("owner-a", "nearic_continue", "connected")
            second = turn("owner-b", "nearic_use", "connected")
            assert first["device"]["name"] and first["channelId"] != second["channelId"]
            assert turn("owner-a", "nearic_session_status", "status")["session"]
            assert service.starts == service.exchanges == 1 and service.pings == 0
            assert turn("owner-a", "nearic_status", "ok")["channelId"] == first["channelId"]
            turn("restricted", "nearic_use", "context_unverified", owner_call=False)
            turn("restricted", "nearic_logout", "context_unverified", owner_call=False)
            assert len(service.channels) == 2 and service.pings == 1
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
        with fixture(root) as service, ThreadingHTTPServer(("127.0.0.1", 0), Model) as model:
            model.actions = queue.Queue()
            model.replies = queue.Queue()
            threading.Thread(target=model.serve_forever, daemon=True).start()
            try:
                exercise(root, args.assets.resolve(), Path(shutil.which("openclaw")), service, model)
            finally:
                model.shutdown()


if __name__ == "__main__":
    main()
