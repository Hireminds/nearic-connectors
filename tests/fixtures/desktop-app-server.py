"""Verify the installed plugin and command isolation through a native Codex App Server."""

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

TOOL = "nearic_check_context"
SERVER = "nearic"
CHALLENGE = "c7f818d527ea4d85950ba517dd16d21a"
MODEL = "gpt-5.4"


class FixtureModel(ThreadingHTTPServer):
    def __init__(self):
        super().__init__(("127.0.0.1", 0), ModelHandler)
        self.sequence = 0
        self.tool_call = None
        self.expects_tool = False

    def arm(self, expects_tool):
        self.tool_call = None
        self.expects_tool = expects_tool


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
        if self.server.expects_tool and self.server.tool_call is None:
            selected = next(((name, ns) for name, ns in tool_names if name.endswith(TOOL)), None)
            if selected is None:
                self.send_error(400, "Nearic diagnostic tool was not advertised to the local fixture")
                return
            name, namespace = selected
            self.server.tool_call = "call_fixture_" + ident
            item = {"id": "fc_fixture_" + ident, "type": "function_call", "name": name,
                    "arguments": json.dumps({"challenge": CHALLENGE}),
                    "call_id": self.server.tool_call, "status": "completed"}
            if namespace:
                item["namespace"] = namespace
        else:
            part = {"type": "output_text", "text": "Synthetic nearic conversation", "annotations": []}
            item = {"id": "msg_fixture_" + ident, "type": "message", "role": "assistant",
                    "status": "completed", "content": [part]}
            extra = [("response.output_text.delta", {"item_id": item["id"], "output_index": 0,
                                                    "content_index": 0, "delta": part["text"]})]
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
        self.diagnostic_thread = None
        self.diagnostic_approvals = 0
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
                if (message["method"] == "mcpServer/elicitation/request" and self.diagnostic_thread
                    and params.get("threadId") == self.diagnostic_thread and params.get("serverName") == SERVER
                    and TOOL in json.dumps(params)):
                    self.send({"id":message["id"],"result":{"action":"accept"}})
                    self.diagnostic_approvals += 1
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

    def turn(self, thread, expects_tool):
        self.model.arm(expects_tool)
        self.diagnostic_thread = thread if expects_tool else None
        previous_approvals = self.diagnostic_approvals
        started = self.rpc("turn/start", {"threadId":thread,
                           "approvalPolicy":"on-request" if expects_tool else "never",
                           "input":[{"type":"text","text":"Synthetic local Nearic test"}]})
        ident = started["turn"]["id"]
        complete = self.wait(lambda message: message.get("method") == "turn/completed"
                             and message["params"]["turn"]["id"] == ident, timeout=35)
        turn = complete["params"]["turn"]
        if turn["status"] != "completed":
            raise RuntimeError(f'Synthetic turn did not complete: {turn.get("error")}')
        if expects_tool:
            call = self.wait(lambda message: message.get("method") == "item/completed"
                             and message["params"]["turnId"] == ident
                             and message["params"]["item"]["type"] == "mcpToolCall")
            self.diagnostic_thread = None
            assert self.diagnostic_approvals == previous_approvals + 1, "expected one interactive diagnostic approval"
            return call["params"]["item"]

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
def app_server(codex, profile_env, cwd, model, diagnostics, *config):
    with diagnostics.open("a+", encoding="utf-8") as log:
        server = AppServer(codex, profile_env, cwd, model, log, config)
        try:
            server.initialize()
            yield server
        except Exception:
            log.seek(0)
            for line in log.readlines()[-12:]:
                print(line.rstrip())
            raise
        finally:
            server.close()


def diagnostic(result, *, direct):
    outcome = json.loads(result["content"][0]["text"])
    if direct:
        assert result["isError"] is True
    assert outcome["outcome"] == "context_unverified"
    return outcome


def packaged_fixture(artifact_dir, root):
    architecture = {"x86_64": "amd64", "arm64": "arm64", "aarch64": "arm64"}[platform.machine()]
    system = {"Darwin": "darwin", "Linux": "linux"}[platform.system()]
    suffix = f"-{system}-{architecture}.tar.gz"
    checksums = (artifact_dir / "SHA256SUMS").read_text().splitlines()
    digest, name = next(line.split() for line in checksums if line.endswith(suffix))
    path = artifact_dir / name
    with path.open("rb") as source:
        assert hashlib.file_digest(source, "sha256").hexdigest() == digest
    with tarfile.open(path) as archive:
        archive.extractall(root, filter="data")
    package = root / name.removesuffix(".tar.gz")
    version = json.loads((package / "VERSION.json").read_text())
    assert (version["os"], version["arch"]) == (system, architecture)
    if system == "linux":
        # Linux development runs use the same marketplace and a native binary.
        marketplace = root / "marketplace"
        source = Path(__file__).resolve().parents[2] / "distribution/codex"
        shutil.copytree(source, marketplace)
        binary = marketplace / "plugins/nearic/bin/nearic"
        binary.parent.mkdir()
        shutil.copy2(package / "nearic", binary)
        return marketplace, version["revision"]
    assert version["desktopMode"] == "diagnostic"
    return package, version["revision"]


def exercise(server, threads, label, *, turn=False):
    for index, thread in threads:
        assert server.rpc("thread/read", {"threadId":thread})["thread"]["id"] == thread
        assert server.rpc("thread/resume", {"threadId":thread,"excludeTurns":True})["thread"]["id"] == thread
        found = server.rpc("mcpServerStatus/list", {"threadId":thread,"serverName":SERVER,
                                                   "detail":"toolsAndAuthOnly"})
        active = next(item for item in found["data"] if item["name"] == SERVER)
        assert list(active["tools"]) == [TOOL]
        arguments = {"challenge":CHALLENGE}
        params = {"threadId":thread,"server":SERVER,"tool":TOOL,"arguments":arguments}
        digest = hashlib.sha256(f"{CHALLENGE}:{thread}".encode()).hexdigest()
        direct = diagnostic(server.rpc("mcpServer/tool/call", params), direct=True)
        assert direct.get("contextDigest") == digest, "App Server direct call did not provide the selected thread ID"
        print(f"{label}:{index} read+resume+discovery=OK direct_context=match outcome=context_unverified", flush=True)
        if turn:
            item = server.turn(thread, expects_tool=True)
            assert item["server"] == SERVER and item["tool"] == TOOL and item["arguments"] == arguments
            assert item.get("result"), f'Turn-driven call returned no result: status={item.get("status")} error={item.get("error")}'
            assert diagnostic(item["result"], direct=False).get("contextDigest") == digest, "Turn-generated tool call did not match the thread"
            print(f"{label}:{index} turn_context=match outcome=context_unverified", flush=True)


def check_command_policy(server, canary, *, expected_readable):
    command = ["/bin/sh", "-c", 'exec 3<"$1"', "nearic-canary", str(canary)]
    result = server.rpc("command/exec", {"command": command, "timeoutMs": 5000})
    assert (result["exitCode"] == 0) == expected_readable, (
        f"Unexpected synthetic canary access, exit={result['exitCode']}"
    )
    policy = "stock workspace" if expected_readable else "explicit directory deny"
    result = "readable" if expected_readable else "denied"
    print(f"{policy}: App Server command canary={result}", flush=True)


def check_stdio_oauth(server):
    try:
        server.rpc("mcpServer/oauth/login", {"name": SERVER})
    except RuntimeError as error:
        if "OAuth login is only supported for streamable HTTP servers" not in str(error):
            raise
        print("App Server OAuth: standard login rejects the installed stdio transport", flush=True)
    else:
        raise AssertionError("App Server unexpectedly accepted OAuth login for stdio")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("artifact_dir", type=Path)
    parser.add_argument("--codex", required=True, type=Path)
    parser.add_argument("--version", default="0.162.0")
    parser.add_argument("--installed-nearic", type=Path)
    args = parser.parse_args()
    codex = args.codex.resolve(strict=True)
    version = subprocess.check_output([codex, "--version"], text=True).strip()
    assert version == "codex-cli " + args.version, version
    with tempfile.TemporaryDirectory(prefix="nearic-appserver-evidence-") as tmp:
        root = Path(tmp).resolve()
        marketplace, revision = packaged_fixture(args.artifact_dir, root)
        install_steps = [["marketplace", "add", marketplace], ["add", "nearic@nearic-local"]]
        if args.installed_nearic is not None:
            instructions = subprocess.check_output([args.installed_nearic, "codex", "desktop"],
                                                   cwd=root, text=True)
            steps = [shlex.split(line)[2:] for line in instructions.splitlines()
                     if line.startswith("  codex plugin ")]
            assert len(steps) == 2 and len(steps[0]) == 3
            assert steps[0][:2] == ["marketplace", "add"] and steps[1] == install_steps[1]
            installed = Path(steps[0][2]).resolve(strict=True)
            metadata = json.loads((installed.parent / "VERSION.json").read_text())
            assert metadata["revision"] == revision and metadata["desktopMode"] == "diagnostic"
            for path in (".agents/plugins/marketplace.json", "plugins/nearic/.mcp.json",
                         "plugins/nearic/bin/nearic", "plugins/nearic/skills/nearic/SKILL.md"):
                assert (installed / path).read_bytes() == (marketplace / path).read_bytes(), path
            install_steps = steps
            print(f"Installed wheel emitted the diagnostic marketplace for {revision}", flush=True)
        profile = root / "profile"
        workspace = root / "workspace"
        installation = root / "synthetic-installation"
        for directory in (profile, workspace, installation):
            directory.mkdir(mode=0o700)
        canary = installation / "read-canary"
        canary.touch(mode=0o600)
        env = {"PATH": os.environ["PATH"], "HOME": str(root), "CODEX_HOME": str(profile),
               "CI": "1", "RUST_LOG": "warn", "NO_PROXY": "127.0.0.1,localhost",
               "HTTP_PROXY": "http://127.0.0.1:1", "HTTPS_PROXY": "http://127.0.0.1:1",
               "ALL_PROXY": "http://127.0.0.1:1"}
        model = FixtureModel()
        serving = threading.Thread(target=model.serve_forever, daemon=True)
        serving.start()
        launch = (codex, env, workspace, model, root / "diagnostics")
        try:
            with app_server(*launch) as server:
                threads = []
                for _ in range(2):
                    thread = server.rpc("thread/start", {"cwd": str(workspace), "ephemeral": False})["thread"]["id"]
                    server.turn(thread, expects_tool=False)
                    threads.append(thread)
                assert len(set(threads)) == 2
                assert set(threads).issubset({item["id"] for item in server.rpc("thread/list", {"limit": 10})["data"]})
                print(f"{version} {platform.system()} {platform.machine()} archive={revision}: saved A and B", flush=True)
            chatgpt = f'chatgpt_base_url="http://127.0.0.1:{model.server_port}/backend-api/"'
            for step in install_steps:
                command = [codex, "plugin", "--disable", "remote_plugin", "-c", chatgpt, *step]
                subprocess.run(command, cwd=workspace, env=env, check=True, timeout=15)
            with app_server(*launch, "-c", 'default_permissions=":workspace"') as server:
                exercise(server, zip(("A", "B"), threads), "existing", turn=True)
                check_command_policy(server, canary, expected_readable=True)
                check_stdio_oauth(server)
            policy = ["-c", 'default_permissions="nearic-test"',
                      "-c", 'permissions.nearic-test.extends=":workspace"',
                      "-c", f'permissions.nearic-test.filesystem={{{json.dumps(str(installation))}="deny"}}',
                      "-c", "permissions.nearic-test.network.enabled=false"]
            with app_server(*launch, *policy) as server:
                exercise(server, [("A", threads[0])], "restart", turn=True)
                check_command_policy(server, canary, expected_readable=False)
            assert not (profile / "auth.json").exists(), "the fixture must run without a Codex account"
        finally:
            model.shutdown()
            model.server_close()
            serving.join(timeout=3)


if __name__ == "__main__":
    main()
