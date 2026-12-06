"""Measure Remote MCP metadata in isolated Claude Code conversations."""

import argparse
from http.server import BaseHTTPRequestHandler
import json
import os
from pathlib import Path
import subprocess
import tempfile
import uuid

from remote_probe import MCP, plugin, serve, write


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
        use_tool = any(t["name"] == "mcp__plugin_nearic_nearic__nearic_use" for t in request.get("tools", [])) and (
            messages and "tool_result" not in json.dumps(messages[-1]))
        part = {"type": "text", "text": "done"}
        if use_tool:
            part = {"type": "tool_use", "id": "toolu_" + uuid.uuid4().hex, "name": "mcp__plugin_nearic_nearic__nearic_use",
                    "input": {}}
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


def exercise(claude, catalog, root, server, mode, service):
    project = root / "project"
    project.mkdir(parents=True)
    home = root / "home"
    home.mkdir()
    env = {
        "HOME": str(home), "PATH": os.environ["PATH"], "SHELL": "/bin/bash",
        "ANTHROPIC_API_KEY": "synthetic", "ANTHROPIC_BASE_URL": f"http://127.0.0.1:{server.server_port}",
        "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "DISABLE_AUTOUPDATER": "1",
        "NO_PROXY": "127.0.0.1,localhost", "HTTP_PROXY": "http://127.0.0.1:1",
        "HTTPS_PROXY": "http://127.0.0.1:1", "ENABLE_TOOL_SEARCH": "false",
    }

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

    service.calls.clear()
    first, second = str(uuid.uuid4()), str(uuid.uuid4())
    for option, chat in (("--session-id", first), ("--session-id", second), ("--resume", first)):
        run(*flags, option, chat, "--allowedTools", "mcp__plugin_nearic_nearic__nearic_use",
            "--max-turns", "3", "-p", "probe")
    assert len(service.calls) == 3, "expected three native plugin calls"
    ids = set()
    for meta, headers in service.calls:
        assert not set(meta) - {"claudecode/toolUseId", "progressToken"}, "review new Claude metadata"
        assert not headers, "review new Claude context headers"
        ids.add(meta["claudecode/toolUseId"])
    assert len(ids) == 3, "check whether Claude supplied a stable address"
    print(f"Claude Code {mode} A/B/A sent three distinct invocation IDs. Addressing remains unavailable.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("assets", type=Path)
    parser.add_argument("--claude", required=True, type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="nearic-claude-") as tmp, serve(Messages) as model, serve(MCP) as service:
        root = Path(tmp).resolve()
        catalog = root / "catalog"
        directory = catalog / "plugins/claude"
        manifest = plugin(args.assets, directory)
        write(directory / ".claude-plugin/plugin.json", manifest)
        write(directory / ".mcp.json", {"mcpServers": {"nearic": {"type": "http", "url": service.url}}})
        write(catalog / ".claude-plugin/marketplace.json", {
            "name": "nearic", "owner": {"name": "Nearic"},
            "plugins": [{**manifest, "source": "./plugins/claude"}],
        })
        for mode in ("user", "project", "folder"):
            exercise(args.claude.resolve(), catalog, root / mode, model, mode, service)


if __name__ == "__main__":
    main()
