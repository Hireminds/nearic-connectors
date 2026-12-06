"""Build loopback-only test plugins and inspect what the native client actually sends."""

from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import threading
import zipfile


def write(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value))


def plugin(assets, directory):
    with zipfile.ZipFile(assets / "nearic-openai.zip") as source:
        path = "skills/nearic/SKILL.md"
        (directory / path).parent.mkdir(parents=True)
        (directory / path).write_bytes(source.read(path))
        version = json.loads(source.read("plugin.json"))["version"]
    return {"name": "nearic", "description": "Loopback addressing test", "version": version}


class MCP(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_GET(self):
        self.send_error(405)

    def do_POST(self):
        assert self.path == "/mcp" and "Authorization" not in self.headers
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if "id" not in request:
            self.send_response(202)
            self.end_headers()
            return
        params = request.get("params", {})
        response = {"jsonrpc": "2.0", "id": request["id"]}
        if request["method"] == "initialize":
            response["result"] = {"protocolVersion": params["protocolVersion"], "capabilities": {"tools": {}},
                                  "serverInfo": {"name": "nearic-fixture", "version": "1"}}
        elif request["method"] == "tools/list":
            schema = {"type": "object", "properties": {}, "additionalProperties": False}
            response["result"] = {"tools": [{"name": "nearic_use", "description": "Test", "inputSchema": schema}]}
        elif request["method"] == "tools/call":
            assert params["name"] == "nearic_use" and not params.get("arguments")
            assert not set(params) - {"name", "_meta", "arguments", "task"}
            headers = {key.lower(): value for key, value in self.headers.items()
                       if any(s in key.lower() for s in ("thread", "conversation", "session", "chat", "nearic"))}
            self.server.calls.append((params.get("_meta", {}), headers))
            output = {"outcome": "context_unverified"}
            response["result"] = {"isError": True, "structuredContent": output,
                                  "content": [{"type": "text", "text": json.dumps(output)}]}
        else:
            response["error"] = {"code": -32601, "message": "Unknown method"}
        data = json.dumps(response).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


@contextmanager
def serve(handler):
    with ThreadingHTTPServer(("127.0.0.1", 0), handler) as server:
        server.calls = []
        server.url = f"http://127.0.0.1:{server.server_port}/mcp"
        worker = threading.Thread(target=server.serve_forever, daemon=True)
        worker.start()
        try:
            yield server
        finally:
            server.shutdown()
            worker.join(timeout=3)
