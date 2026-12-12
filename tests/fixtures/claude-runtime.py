"""Exercise the packaged Claude plugin (stdio nearic mcp + PreToolUse hook + shared SQLite) with isolated profiles."""

import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import tarfile
import tempfile
import threading
import time
import uuid

from runtime_service import fixture


class Messages(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path.startswith("/v1/messages/count_tokens"):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'{"input_tokens":12}')
            return
        messages = request.get("messages", [])
        tool = "mcp__plugin_nearic_nearic__" + self.server.tool
        use_tool = any(t["name"] == tool for t in request.get("tools", [])) and (
            messages and "tool_result" not in json.dumps(messages[-1]))
        part = {"type": "text", "text": "done"}
        if use_tool:
            part = {"type": "tool_use", "id": "toolu_" + uuid.uuid4().hex, "name": tool,
                    "input": dict(self.server.tool_args)}
        result = {"id": "msg_" + uuid.uuid4().hex, "type": "message", "role": "assistant",
                  "model": request.get("model", "claude-sonnet-4-6"), "content": [part],
                  "stop_reason": "tool_use" if use_tool else "end_turn", "stop_sequence": None,
                  "usage": {"input_tokens": 12, "output_tokens": 10}}
        self.send_response(200)
        if not request.get("stream"):
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(json.dumps(result).encode())
            return
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()

        def event(kind, **data):
            payload = json.dumps({"type": kind, **data})
            self.wfile.write(f"event: {kind}\ndata: {payload}\n\n".encode())

        event("message_start", message={**result, "content": [], "stop_reason": None})
        blank = {**part, "input": {}} if use_tool else {"type": "text", "text": ""}
        event("content_block_start", index=0, content_block=blank)
        delta = ({"type": "input_json_delta", "partial_json": json.dumps(part["input"])} if use_tool
                 else {"type": "text_delta", "text": part["text"]})
        event("content_block_delta", index=0, delta=delta)
        event("content_block_stop", index=0)
        event("message_delta", delta={"stop_reason": result["stop_reason"], "stop_sequence": None},
              usage=result["usage"])
        event("message_stop")


def exercise(claude, catalog, root, server, mode, service, cli_binary):
    project = root / "project"
    project.mkdir(parents=True)
    home = root / "home"
    home.mkdir()
    (home / ".claude").mkdir(exist_ok=True)
    env = {
        "HOME": str(home), "PATH": str(catalog.parent / "bin") + os.pathsep + os.environ["PATH"], "SHELL": "/bin/bash",
        "CI": "1", "ANTHROPIC_API_KEY": "synthetic", "ANTHROPIC_BASE_URL": f"http://127.0.0.1:{server.server_port}",
        "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "DISABLE_AUTOUPDATER": "1",
        "NO_PROXY": "127.0.0.1,localhost", "HTTP_PROXY": "http://127.0.0.1:1",
        "HTTPS_PROXY": "http://127.0.0.1:1", "ENABLE_TOOL_SEARCH": "false",
        "NEARIC_ORIGIN": service.origin, "NEARIC_CA_FILE": str(service.cert),
        "SSL_CERT_FILE": str(service.cert), "NEARIC_DISABLE_AUTO_BRIDGE": "1",
    }

    mcp_path = catalog / "plugins/claude/.mcp.json"
    mcp_doc = json.loads(mcp_path.read_text())
    mcp_doc["mcpServers"]["nearic"]["env"] = {
        "NEARIC_ORIGIN": service.origin,
        "NEARIC_CA_FILE": str(service.cert),
        "SSL_CERT_FILE": str(service.cert),
        "NEARIC_DISABLE_AUTO_BRIDGE": "1",
    }
    mcp_path.write_text(json.dumps(mcp_doc, indent=2) + "\n")

    def run(*args):
        result = subprocess.run([claude, *args], env=env, cwd=project, capture_output=True, text=True, timeout=90)
        if result.returncode:
            raise AssertionError((result.stdout + result.stderr)[-1200:])
        return result.stdout

    run("plugin", "validate", str(catalog))
    run("plugin", "validate", str(catalog / "plugins/claude"))
    flags = []
    if mode == "folder":
        flags = ["--plugin-dir", str(catalog / "plugins/claude")]
    elif mode == "user":
        run("plugin", "install", "nearic", "--marketplace", str(catalog))
    else:
        run("plugin", "marketplace", "add", str(catalog))
        run("plugin", "install", "nearic@nearic", "--scope", "project")

    def turn(option, chat_id, tool_name, **tool_args):
        server.tool = tool_name
        server.tool_args = tool_args
        full_tool = "mcp__plugin_nearic_nearic__" + tool_name
        output = run(*flags, option, chat_id, "--allowedTools", full_tool, "--max-turns", "3",
                     "--verbose", "--output-format", "stream-json", "-p", tool_name)
        for line in output.splitlines():
            event = json.loads(line)
            if event.get("type") != "user":
                continue
            for part in event["message"]["content"]:
                if isinstance(part, dict) and part.get("type") == "tool_result":
                    content = part["content"]
                    if isinstance(content, list):
                        content = "\n".join(b.get("text", "") for b in content)
                    return json.loads(content)
        raise AssertionError("Claude did not return an MCP tool result")

    first, second = str(uuid.uuid4()), str(uuid.uuid4())
    pending = turn("--session-id", first, "nearic_use", session="design")
    assert pending["outcome"] == "authorization_pending", pending
    assert pending["verificationUri"].startswith(service.origin)
    service.approved = True
    time.sleep(1.1)
    connected = turn("--resume", first, "nearic_continue")
    assert connected["outcome"] == "connected" and connected["device"]["name"] == "Fixture BOX"
    other = turn("--session-id", second, "nearic_use")
    assert other["channelId"] != connected["channelId"]
    status = turn("--resume", first, "nearic_session_status")
    assert status["outcome"] == "status" and status["session"] == "design"
    # Verify standalone CLI shares the exact same SQLite route for Claude session `first`!
    cli_status = subprocess.check_output(
        [cli_binary, "status", "--json"],
        cwd=project,
        env={**env, "CLAUDE_CODE_SESSION_ID": first},
        timeout=30,
    )
    assert json.loads(cli_status)["session"] == "design"
    assert service.pings == 0
    diagnostic = turn("--resume", first, "nearic_status")
    assert diagnostic["outcome"] == "ok" and diagnostic["channelId"] == connected["channelId"]
    assert service.starts == service.exchanges == service.pings == 1
    print(f"Claude {mode}: unified stdio MCP + PreToolUse hook + shared SQLite CLI verified", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("assets", type=Path)
    parser.add_argument("--claude", default="claude")
    args = parser.parse_args()
    architecture = {"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[platform.machine()]
    target = platform.system().lower() + "-" + architecture
    with tempfile.TemporaryDirectory(prefix="nearic-claude-") as tmp:
        root = Path(tmp).resolve()
        with tarfile.open(args.assets / "nearic-catalog.tar.gz") as archive:
            archive.extractall(root, filter="data")
        catalog = (root / "nearic-catalog").rename(root / "catalog with spaces")
        (root / "bin").mkdir()
        cli_binary = root / "bin/nearic"
        shutil.copy2(args.assets / ("nearic-" + target), cli_binary)
        cli_binary.chmod(0o755)
        with ThreadingHTTPServer(("127.0.0.1", 0), Messages) as server:
            threading.Thread(target=server.serve_forever, daemon=True).start()
            try:
                for mode in ("user", "project", "folder"):
                    with fixture(root) as service:
                        exercise(args.claude, catalog, root / mode, server, mode, service, cli_binary)
            finally:
                server.shutdown()


if __name__ == "__main__":
    main()
