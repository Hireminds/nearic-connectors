"""Verify the packaged OAuth MCP plugin through a native Codex App Server."""

from contextlib import contextmanager
import argparse
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import platform
import queue
import shlex
import shutil
import subprocess
import tarfile
import tempfile
import threading
import time
import ssl
import tomllib
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, HTTPSHandler, ProxyHandler, build_opener, urlopen

from desktop_mcp_fixture import DesktopMCP, OFFLINE, OTHER, TOOLS

TOOL = "nearic_use"
SERVER = "nearic"
MODEL = "gpt-5.4"


class FixtureModel(ThreadingHTTPServer):
    def __init__(self):
        super().__init__(("127.0.0.1", 0), ModelHandler)
        self.sequence = 0
        self.tool_call = None
        self.tool_steps = []
        self.voice_commentary = None
        self.voice_deltas = []

    def arm(self, tool_steps, *, commentary=None, deltas=()):
        self.tool_call = None
        self.tool_steps = list(tool_steps)
        self.voice_commentary = commentary
        self.voice_deltas = list(deltas)


class ModelHandler(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def do_GET(self):
        document = [] if self.path.startswith("/backend-api/plugins/featured") else {"data": []}
        result = json.dumps(document).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(result)))
        self.end_headers()
        self.wfile.write(result)

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        self.server.sequence += 1
        ident = str(self.server.sequence)
        response_id = "resp_fixture_" + ident
        tools = request.get("tools", [])
        tool_names = [(tool.get("name"), None) for tool in tools if tool.get("type") == "function"]
        tool_names += [(member["name"], parent["name"]) for parent in tools if parent.get("type") == "namespace"
                       for member in parent.get("tools", []) if member.get("type") == "function"]
        extra = []
        if self.server.tool_steps:
            tool, arguments = self.server.tool_steps.pop(0)
            if arguments is None:
                previous = next(
                    item["output"] for item in reversed(request["input"])
                    if item.get("type") == "function_call_output" and item.get("call_id") == self.server.tool_call
                )
                if isinstance(previous, list):
                    # Codex may put timing information in a separate block before the tool result.
                    previous = "\n".join(part.get("text", "") for part in previous)
                pending = json.JSONDecoder().raw_decode(previous[previous.index("{"):])[0]
                assert pending["outcome"] == "pending"
                arguments = {"requestId": pending["requestId"]}
            selected = next(((name, ns) for name, ns in tool_names if name.endswith(tool)), None)
            if selected is None:
                self.send_error(400, "Nearic tool was not advertised to the local fixture")
                return
            name, namespace = selected
            self.server.tool_call = "call_fixture_" + ident
            item = {"id": "fc_fixture_" + ident, "type": "function_call", "name": name,
                    "arguments": json.dumps(arguments),
                    "call_id": self.server.tool_call, "status": "completed"}
            if namespace:
                item["namespace"] = namespace
        else:
            part = {"type": "output_text", "text": "Synthetic nearic conversation", "annotations": []}
            if self.server.voice_deltas:
                part["text"] = "".join(self.server.voice_deltas)
            item = {"id": "msg_fixture_" + ident, "type": "message", "role": "assistant",
                    "status": "completed", "content": [part]}
            chunks = self.server.voice_deltas or [part["text"]]
            extra = [("response.output_text.delta", {"item_id": item["id"], "output_index": 0,
                                                    "content_index": 0, "delta": chunk}) for chunk in chunks]
            self.server.voice_deltas = []
        response = {"id": response_id, "model": MODEL, "output": [], "status": "in_progress"}
        done = {**response, "status": "completed", "output": [item],
                "usage": {"input_tokens": 1, "output_tokens": 1, "total_tokens": 2,
                          "input_tokens_details": {"cached_tokens": 0},
                          "output_tokens_details": {"reasoning_tokens": 0}}}
        events = [
            ("response.created", {"response": response}),
            ("response.output_item.added", {"output_index": 0, "item": item}),
            *extra,
            ("response.output_item.done", {"output_index": 0, "item": item}),
            ("response.completed", {"response": done}),
        ]
        body = "".join(f"event: {event}\ndata: " + json.dumps({"type": event, **fields}) + "\n\n"
                       for event, fields in events).encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


class AppServer:
    def __init__(self, codex, profile_env, cwd, model, diagnostic, config):
        self.model = model
        model_port = model.server_port
        self.offset = 0
        self.inbox = queue.Queue()
        self.pending = []
        self.approval_thread = None
        self.approval_server = SERVER
        self.approval_tools = TOOLS
        self.tool_approvals = 0
        self.process = subprocess.Popen(
            [codex, "app-server", "--stdio", "--disable", "apps", "--disable", "hooks",
             "--disable", "browser_use", "--disable", "in_app_browser", "--disable", "multi_agent",
             "--disable", "computer_use", "--disable", "skill_mcp_dependency_install", "--disable", "remote_plugin",
             "-c", f'model="{MODEL}"', "-c", 'model_provider="nearic_fixture"',
             "-c", 'model_providers.nearic_fixture.name="Nearic local test"',
             "-c", f'model_providers.nearic_fixture.base_url="http://127.0.0.1:{model_port}/v1"',
             "-c", f'chatgpt_base_url="http://127.0.0.1:{model_port}/backend-api/"',
             "-c", 'model_providers.nearic_fixture.wire_api="responses"',
             "-c", 'model_providers.nearic_fixture.supports_websockets=false',
             "-c", 'model_providers.nearic_fixture.requires_openai_auth=false',
             "-c", 'approval_policy="never"', "-c", 'web_search="disabled"',
             "-c", 'analytics.enabled=false', *config],
            env=profile_env, cwd=cwd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=diagnostic,
            text=True, bufsize=1,
        )
        self.reader = threading.Thread(target=self.read, daemon=True)
        self.reader.start()

    def read(self):
        try:
            for line in self.process.stdout:
                self.inbox.put(json.loads(line))
        finally:
            self.inbox.put(None)

    def send(self, payload):
        self.process.stdin.write(json.dumps(payload) + "\n")
        self.process.stdin.flush()

    def wait(self, desired, timeout=18):
        for index, message in enumerate(self.pending):
            if desired(message):
                return self.pending.pop(index)
        until = time.monotonic() + timeout
        while until > time.monotonic():
            try:
                message = self.inbox.get(timeout=until - time.monotonic())
            except queue.Empty:
                break
            if message is None:
                raise RuntimeError("App Server exited before its JSON-RPC reply")
            if desired(message):
                return message
            if "method" in message and "id" in message:
                params = message.get("params", {})
                if (message["method"] == "mcpServer/elicitation/request" and self.approval_thread
                    and params.get("threadId") == self.approval_thread and params.get("serverName") == self.approval_server
                    and any(tool in json.dumps(params) for tool in self.approval_tools)):
                    self.send({"id":message["id"],"result":{"action":"accept"}})
                    self.tool_approvals += 1
                    continue
                raise RuntimeError(f'Unexpected App Server request {message["method"]}')
            self.pending.append(message)
        raise TimeoutError("Expected JSON-RPC reply or notification timed out")

    def rpc(self, method, params=None):
        self.offset += 1
        ident = self.offset
        request = {"id": ident, "method": method}
        if params is not None:
            request["params"] = params
        self.send(request)
        reply = self.wait(lambda msg: msg.get("id") == ident and "method" not in msg)
        if "error" in reply:
            raise RuntimeError(f'{method}: {reply["error"].get("code")} {reply["error"].get("message", "")}')
        return reply["result"]

    def initialize(self):
        initialized = self.rpc("initialize", {"clientInfo":{"name":"nearic_fixture","version":"1"}})
        self.send({"method":"initialized"})
        return initialized

    def turn(self, thread, tool_steps=()):
        self.model.arm(tool_steps)
        self.approval_thread = thread if tool_steps else None
        previous_approvals = self.tool_approvals
        started = self.rpc("turn/start", {"threadId":thread,
                           "approvalPolicy":"on-request" if tool_steps else "never",
                           "input":[{"type":"text","text":"Synthetic local Nearic test"}]})
        ident = started["turn"]["id"]
        complete = self.wait(lambda message: message.get("method") == "turn/completed"
                             and message["params"]["turn"]["id"] == ident, timeout=35)
        turn = complete["params"]["turn"]
        if turn["status"] != "completed":
            raise RuntimeError(f'Synthetic turn did not complete: {turn.get("error")}')
        calls = [
            self.wait(lambda message: message.get("method") == "item/completed"
                      and message["params"]["turnId"] == ident
                      and message["params"]["item"]["type"] == "mcpToolCall")["params"]["item"]
            for _ in tool_steps
        ]
        self.approval_thread = None
        assert self.tool_approvals == previous_approvals + len(tool_steps)
        return calls

    def steer_turn(self, thread, expected_turn_id, text):
        return self.rpc("turn/steer", {
            "threadId": thread,
            "expectedTurnId": expected_turn_id,
            "input": [{"type": "text", "text": text}],
        })

    def interrupt_turn(self, thread, turn_id):
        return self.rpc("turn/interrupt", {"threadId": thread, "turnId": turn_id})

    def close(self):
        self.process.stdin.close()
        try:
            self.process.wait(timeout=8)
        except subprocess.TimeoutExpired:
            self.process.terminate()
            self.process.wait(timeout=5)
        self.reader.join(timeout=2)
        self.process.stdout.close()


@contextmanager
def app_server(codex, profile_env, cwd, model, diagnostics, *config, show_log=True):
    with diagnostics.open("a+", encoding="utf-8") as log:
        server = AppServer(codex, profile_env, cwd, model, log, config)
        try:
            server.initialize()
            yield server
        except Exception:
            if not show_log:
                raise
            log.seek(0)
            for line in log.readlines()[-12:]:
                print(line.rstrip())
            raise
        finally:
            server.close()


class DoNotFollow(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def follow_consent(service, url):
    assert urlsplit(url).netloc == urlsplit(service.url).netloc
    assert urlsplit(url).path == "/authorize"
    opener = build_opener(ProxyHandler({}), DoNotFollow(),
                          HTTPSHandler(context=ssl.create_default_context(cafile=service.cert)))
    try:
        opener.open(url, timeout=5)
    except HTTPError as response:
        assert response.code == 302, "fixture consent did not succeed"
        with response:
            return response.headers["Location"]
    raise AssertionError("fixture consent expected a callback")


def cli_login(command, env, workspace, service, log):
    # The command discovers Nearic through the installed Marketplace only.
    with subprocess.Popen(command, env=env, cwd=workspace, text=True,
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=log) as child:
        output = queue.Queue()
        reader = threading.Thread(target=lambda: [output.put(line) for line in child.stdout], daemon=True)
        reader.start()
        try:
            deadline = time.monotonic() + 20
            while time.monotonic() < deadline:
                try:
                    line = output.get(timeout=max(0, deadline - time.monotonic())).strip()
                except queue.Empty:
                    break
                if line.startswith(service.origin + "/authorize?"):
                    callback = follow_consent(service, line)
                    child.stdin.write(callback + "\n")
                    child.stdin.flush()
                    child.stdin.close()
                    assert child.wait(timeout=15) == 0, "terminal MCP login failed"
                    print("Terminal login used the installed plugin registration", flush=True)
                    return
            raise AssertionError("terminal login did not emit an authorization URL")
        finally:
            if child.poll() is None:
                child.kill()
                child.wait(timeout=5)
            reader.join(timeout=2)


def app_login(server, service):
    login = server.rpc("mcpServer/oauth/login", {"name": SERVER})
    callback = follow_consent(service, login["authorizationUrl"])
    with urlopen(callback, timeout=8) as response:
        assert response.status == 200
    done = server.wait(lambda msg: msg.get("method") == "mcpServer/oauthLogin/completed")
    assert done["params"]["success"], "App Server MCP login failed"


def packaged_fixture(artifact_dir, root):
    architecture = {"x86_64": "amd64", "arm64": "arm64", "aarch64": "arm64"}[platform.machine()]
    suffix = f"-darwin-{architecture}.tar.gz"
    digest, name = next(line.split() for line in (artifact_dir / "SHA256SUMS").read_text().splitlines()
                        if line.endswith(suffix))
    path = artifact_dir / name
    with path.open("rb") as source:
        assert hashlib.file_digest(source, "sha256").hexdigest() == digest
    with tarfile.open(path) as archive:
        archive.extractall(root, filter="data")
    package = root / name.removesuffix(".tar.gz")
    metadata = json.loads((package / "VERSION.json").read_text())
    assert metadata["desktopMode"] == "mcp-oauth-ping"
    assert metadata["arch"] == architecture
    return package, metadata["revision"]


def install_marketplace(codex, env, workspace, model, marketplace, catalog_name="nearic-local"):
    chatgpt = f'chatgpt_base_url="http://127.0.0.1:{model.server_port}/backend-api/"'
    for step in (["marketplace", "add", marketplace], ["add", "nearic@" + catalog_name]):
        subprocess.run([codex, "plugin", "--disable", "remote_plugin", "-c", chatgpt, *step],
                       cwd=workspace, env=env, check=True, timeout=15)


def tool_call_options(thread, tool, arguments):
    return {"threadId": thread, "server": SERVER, "tool": tool, "arguments": arguments}


def reply_outcome(result, expected):
    reply = json.loads(result["content"][0]["text"])
    assert reply["outcome"] == expected, f'expected {expected}, got {reply.get("outcome")}'
    return reply


def call(server, thread, tool, expected, **arguments):
    result = server.rpc("mcpServer/tool/call", tool_call_options(thread, tool, arguments))
    return reply_outcome(result, expected)


def resume_and_discover(server, thread):
    assert server.rpc("thread/read", {"threadId": thread})["thread"]["id"] == thread
    assert server.rpc("thread/resume", {"threadId": thread, "excludeTurns": True})["thread"]["id"] == thread
    response = server.rpc("mcpServerStatus/list", {"threadId": thread, "serverName": SERVER, "detail": "toolsAndAuthOnly"})
    current = next(server for server in response["data"] if server["name"] == SERVER)
    assert set(current["tools"]) == set(TOOLS)
    assert all("threadId" not in tool["inputSchema"]["properties"] for tool in current["tools"].values())


def assert_transport_rejected(server, thread, tool):
    try:
        outcome = server.rpc("mcpServer/tool/call", tool_call_options(thread, tool, {}))
    except RuntimeError:
        return
    assert outcome.get("isError") is True, "unauthorized tool call succeeded"


def run_plugin(codex, env, root, marketplace, service, model, terminal_login):
    workspace = root / "workspace"
    profile = Path(env["CODEX_HOME"])
    log = root / "diagnostics"
    for directory in (workspace, profile):
        directory.mkdir(mode=0o700)
    (profile / "config.toml").write_text('mcp_oauth_credentials_store = "file"\n', encoding="utf-8")
    launch = (codex, env, workspace, model, log)
    with app_server(*launch) as server:
        threads = []
        for _ in range(2):
            thread = server.rpc("thread/start", {"cwd": str(workspace)})["thread"]["id"]
            server.turn(thread)
            threads.append(thread)
        assert len(set(threads)) == 2
        assert set(threads).issubset({item["id"] for item in server.rpc("thread/list", {"limit": 10})["data"]})

    install_marketplace(codex, env, workspace, model, marketplace)
    assert "mcp_servers" not in tomllib.loads((profile / "config.toml").read_text())
    first, second = threads
    with app_server(*launch) as server:
        server.rpc("thread/resume", {"threadId": first, "excludeTurns": True})
        assert_transport_rejected(server, first, TOOL)
        assert service.unauthorized > 0 and not service.actions
        if terminal_login is None:
            app_login(server, service)
    if terminal_login is not None:
        with log.open("a", encoding="utf-8") as diagnostics:
            cli_login(terminal_login, env, workspace, service, diagnostics)
    assert service.consents == service.exchanges == 1

    with app_server(*launch) as server:
        for thread in threads:
            resume_and_discover(server, thread)
        item, = server.turn(first, [(TOOL, {})])
        assert item["server"] == SERVER and item["tool"] == TOOL and item["arguments"] == {}
        channel_a = reply_outcome(item["result"], "connected")["channelId"]
        channel_b = call(server, second, TOOL, "connected")["channelId"]
        assert channel_a != channel_b
        pending_a = call(server, first, "nearic_status", "pending")
        pending_b = call(server, second, "nearic_status", "pending")
        assert pending_a["requestId"] != pending_b["requestId"]
        result_b = call(server, second, "nearic_status", "ok", requestId=pending_b["requestId"])
        result_a = call(server, first, "nearic_status", "ok", requestId=pending_a["requestId"])
        assert (result_a["channelId"], result_b["channelId"]) == (channel_a, channel_b)
        assert result_a["firmwareVersion"] and result_a["uptimeMs"] > 0
        call(server, second, "nearic_status", "request_not_found", requestId=pending_a["requestId"])
        call(server, first, "nearic_status", "device_unavailable", deviceId=OFFLINE)
        call(server, first, TOOL, "access_denied", deviceId=OTHER)
        started, finished = server.turn(first, [("nearic_status", {}), ("nearic_status", None)])
        pending = reply_outcome(started["result"], "pending")
        finished_result = reply_outcome(finished["result"], "ok")
        assert finished["arguments"] == {"requestId": pending["requestId"]}
        assert finished_result["channelId"] == channel_a

    with app_server(*launch) as server:
        resume_and_discover(server, first)
        assert call(server, first, TOOL, "connected")["channelId"] == channel_a
        assert service.consents == service.exchanges == 1
        assert service.actions[:2] == [(TOOL, first), (TOOL, second)]
        actions = len(service.actions)
        unauthorized = service.unauthorized
        service.revoked = True
        assert_transport_rejected(server, first, "nearic_status")
        assert len(service.actions) == actions and service.unauthorized > unauthorized
    assert not (profile / "auth.json").exists(), "the fixture must run without a Codex account"
    print("One OAuth consent; A/B isolated; reverse-order reads, A after resume, offline and revoked access verified",
          flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("artifact_dir", type=Path)
    parser.add_argument("--codex", required=True, type=Path)
    parser.add_argument("--version", default="0.162.0")
    parser.add_argument("--installed-nearic", type=Path)
    parser.add_argument("--terminal-login", action="store_true", help="authorize using Codex CLI instead of App Server")
    args = parser.parse_args()
    codex = args.codex.resolve(strict=True)
    version = subprocess.check_output([codex, "--version"], text=True).strip()
    assert version == "codex-cli " + args.version, version
    with tempfile.TemporaryDirectory(prefix="nearic-appserver-evidence-") as tmp:
        root = Path(tmp).resolve()
        marketplace, revision = packaged_fixture(args.artifact_dir, root)
        if args.installed_nearic is not None:
            instructions = subprocess.check_output([args.installed_nearic, "codex", "desktop"], cwd=root, text=True)
            steps = [shlex.split(line)[2:] for line in instructions.splitlines() if line.startswith("  codex plugin ")]
            assert len(steps) == 2 and steps[0][:2] == ["marketplace", "add"]
            assert steps[1] == ["add", "nearic@nearic-local"]
            installed = Path(steps[0][2]).resolve(strict=True)
            metadata = json.loads((installed.parent / "VERSION.json").read_text())
            assert metadata["revision"] == revision and metadata["desktopMode"] == "mcp-oauth-ping"
            for path in (".agents/plugins/marketplace.json", "plugins/nearic/.mcp.json",
                         "plugins/nearic/skills/nearic/SKILL.md"):
                assert (installed / path).read_bytes() == (marketplace / path).read_bytes(), path

        model = FixtureModel()
        service = DesktopMCP(root)
        ca_path = str(service.cert)
        env = {
            "PATH": str(codex.parent) + os.pathsep + os.environ["PATH"],
            "HOME": str(root), "CODEX_HOME": str(root / "profile"),
            "CODEX_CA_CERTIFICATE": ca_path,
            "CI": "1", "RUST_LOG": "warn", "NO_PROXY": "127.0.0.1,localhost",
            "HTTP_PROXY": "http://127.0.0.1:1", "HTTPS_PROXY": "http://127.0.0.1:1",
            "ALL_PROXY": "http://127.0.0.1:1",
        }
        manifest = marketplace / "plugins/nearic/.mcp.json"
        document = json.loads(manifest.read_text())
        assert document["mcpServers"][SERVER]["url"] == "https://nearic.ru/connector/mcp"
        document["mcpServers"][SERVER]["url"] = service.url
        manifest.write_text(json.dumps(document), encoding="utf-8")
        workers = [threading.Thread(target=server.serve_forever, daemon=True) for server in (model, service)]
        for worker in workers:
            worker.start()
        try:
            print(f"{version} {platform.system()} {platform.machine()} archive={revision}", flush=True)
            terminal_login = None
            if args.installed_nearic is not None:
                terminal_login = [args.installed_nearic.resolve(strict=True), "login", "--no-browser"]
            elif args.terminal_login:
                terminal_login = [codex, "mcp", "login", "nearic", "--no-browser"]
            run_plugin(codex, env, root, marketplace, service, model, terminal_login)
        finally:
            for server, worker in zip((model, service), workers):
                server.shutdown()
                server.server_close()
                worker.join(timeout=3)


if __name__ == "__main__":
    main()
