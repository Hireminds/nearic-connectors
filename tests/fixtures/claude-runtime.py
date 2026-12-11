"""Measure Remote MCP metadata in isolated Claude Code conversations."""

import argparse
from http.server import BaseHTTPRequestHandler
import json
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import uuid

from remote_probe import MCP, serve, write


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
        if messages and isinstance(messages[-1].get("content"), list):
            for item in messages[-1]["content"]:
                if item.get("type") == "tool_result":
                    content = item["content"]
                    if isinstance(content, list):
                        content = "\n".join(block.get("text", "") for block in content)
                    self.server.replies.put(content)
        use_tool = any(t["name"] == tool for t in request.get("tools", [])) and (
            messages and "tool_result" not in json.dumps(messages[-1]))
        part = {"type": "text", "text": "done"}
        stream_chunks = getattr(self.server, "voice_stream_chunks", None)
        if not use_tool and stream_chunks:
            part = {"type": "text", "text": "".join(stream_chunks)}
        if use_tool:
            part = {"type": "tool_use", "id": "toolu_" + uuid.uuid4().hex, "name": tool,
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
        if use_tool:
            event("content_block_delta", index=0, delta={"type": "input_json_delta", "partial_json": json.dumps(part["input"])})
        elif stream_chunks:
            for chunk in stream_chunks:
                event("content_block_delta", index=0, delta={"type": "text_delta", "text": chunk})
        else:
            event("content_block_delta", index=0, delta={"type": "text_delta", "text": part["text"]})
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
    name = json.loads((catalog / ".claude-plugin/marketplace.json").read_text())["name"]
    flags = []
    if mode == "folder":
        flags = ["--plugin-dir", str(catalog / "plugins/claude")]
    elif mode == "user":
        # Install an older catalog revision and exercise the host's updater.
        plugin = catalog / "plugins/claude/.claude-plugin/plugin.json"
        index = catalog / ".claude-plugin/marketplace.json"
        original = {path: path.read_text() for path in (plugin, index)}
        version = json.loads(original[plugin])["version"]
        metadata, marketplace = json.loads(original[plugin]), json.loads(original[index])
        metadata["version"] = marketplace["plugins"][0]["version"] = "0.0.1"
        write(plugin, metadata)
        write(index, marketplace)
        run("plugin", "install", "nearic", "--marketplace", str(catalog))
        assert json.loads(run("plugin", "list", "--json"))[0]["version"] == "0.0.1"
        for path, content in original.items():
            path.write_text(content)
        run("plugin", "marketplace", "update", name)
        run("plugin", "update", f"nearic@{name}")
        assert json.loads(run("plugin", "list", "--json"))[0]["version"] == version
    else:
        run("plugin", "marketplace", "add", str(catalog))
        run("plugin", "install", f"nearic@{name}", "--scope", "project")

    service.calls.clear()
    first, second = str(uuid.uuid4()), str(uuid.uuid4())
    for option, chat in (("--session-id", first), ("--session-id", second), ("--resume", first)):
        run(*flags, option, chat, "--allowedTools", "mcp__plugin_nearic_nearic__nearic_use",
            "--max-turns", "3", "-p", "probe")
    assert len(service.calls) == 3, "expected three native plugin calls"
    expected = [{"source": "claude-code", "sessionId": chat} for chat in (first, second, first)]
    assert [address for address, _, _ in service.calls] == expected
    cleared = json.loads(run(*flags, "--resume", first, "--output-format", "json", "-p", "/clear"))
    renewed = cleared["session_id"]
    assert renewed and renewed not in {first, second}
    run(*flags, "--resume", renewed, "--allowedTools", "mcp__plugin_nearic_nearic__nearic_use",
        "--max-turns", "3", "-p", "probe")
    assert len(service.calls) == 4 and service.calls[-1][0] == {"source": "claude-code", "sessionId": renewed}
    print(f"Claude Code {mode} hook attached the correct address for A/B/A and /clear.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("assets", type=Path)
    parser.add_argument("--claude", required=True, type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="nearic-claude-") as tmp, serve(Messages) as model, serve(MCP) as service:
        root = Path(tmp).resolve()
        with tarfile.open(args.assets / "nearic-catalog.tar.gz") as archive:
            archive.extractall(root, filter="data")
        catalog = root / "nearic-catalog"
        path = catalog / "plugins/claude/.mcp.json"
        config = json.loads(path.read_text())
        config["mcpServers"]["nearic"]["url"] = service.url
        write(path, config)
        for mode in ("user", "project", "folder"):
            exercise(args.claude.resolve(), catalog, root / mode, model, mode, service)


if __name__ == "__main__":
    main()
