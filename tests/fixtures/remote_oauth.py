"""Exercise shipped hooks with real OAuth clients, a local model and disposable profiles."""

from contextlib import ExitStack, contextmanager
import importlib
import json
import os
from pathlib import Path
import pty
import re
import select
import subprocess
import tarfile
import tempfile
import time
from urllib.parse import urlsplit
from urllib.request import ProxyHandler, build_opener
from uuid import uuid4

from remote_probe import serve


def finish(url, consent):
    callback = consent(url)
    parsed = urlsplit(callback)
    assert parsed.scheme == "http" and parsed.hostname in ("localhost", "127.0.0.1", "::1")
    with build_opener(ProxyHandler({})).open(callback, timeout=15) as response:
        assert response.status == 200


def login(command, root, env, consent):
    # Claude opens the system browser for an interactive login. Capture the
    # invitation only in the temporary profile, never in the test transcript.
    address = root / "browser-url"
    handler = root / "browser"
    handler.write_text('#!/bin/sh\nprintf "%s" "$1" > "$HOME/browser-url"\n')
    handler.chmod(0o700)
    env = dict(env, BROWSER=str(handler), TERM="xterm")
    with ExitStack() as stack:
        master, slave = pty.openpty()
        stack.callback(os.close, master)
        stack.callback(os.close, slave)
        proc = stack.enter_context(subprocess.Popen(
            command, cwd=root, env=env, stdout=slave, stderr=slave, stdin=slave))
        try:
            deadline = time.monotonic() + 80
            while time.monotonic() < deadline:
                if select.select([master], [], [], 0)[0]:
                    os.read(master, 65536)
                if address.exists() and address.stat().st_size:
                    url = address.read_text()
                    break
                if proc.poll() is not None:
                    raise AssertionError("Native client exited before sign-in")
                time.sleep(0.1)
            else:
                raise AssertionError("Native client did not initiate sign-in")
            finish(url, consent)
            assert proc.wait(timeout=25) == 0, "Native client rejected the callback"
        finally:
            if proc.poll() is None:
                proc.kill()


@contextmanager
def claude(client, assets, url, cert, consent):
    messages = importlib.import_module("claude-runtime").Messages
    with tempfile.TemporaryDirectory() as tmp, serve(messages) as model:
        root = Path(tmp).resolve()
        with tarfile.open(Path(assets) / "nearic-catalog.tar.gz") as archive:
            archive.extractall(root, filter="data")
        catalog = root / "nearic-catalog"
        manifest = catalog / "plugins/claude/.mcp.json"
        config = json.loads(manifest.read_text())
        server = config["mcpServers"]["nearic"]
        assert server["url"] == "https://nearic.ru/connector/mcp"
        server["url"] = url
        manifest.write_text(json.dumps(config))
        env = {
            "HOME": str(root), "PATH": os.environ["PATH"], "SHELL": "/bin/bash",
            "ANTHROPIC_API_KEY": "synthetic", "ANTHROPIC_BASE_URL": f"http://127.0.0.1:{model.server_port}",
            "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "DISABLE_AUTOUPDATER": "1", "ENABLE_TOOL_SEARCH": "false",
            "NO_PROXY": "127.0.0.1,localhost", "HTTP_PROXY": "http://127.0.0.1:1", "HTTPS_PROXY": "http://127.0.0.1:1",
            "NODE_EXTRA_CA_CERTS": str(cert), "SSL_CERT_FILE": str(cert),
        }
        def run(*args):
            return subprocess.run([client, *args], cwd=root, env=env, capture_output=True, check=True, timeout=90).stdout

        run("plugin", "install", "nearic", "--marketplace", str(catalog))
        login([client, "mcp", "login", "plugin:nearic:nearic"], root, env, consent)
        chats = {}

        def call(key, tool, *, reset=False):
            if reset:
                cleared = run("--resume", chats[key], "--output-format", "json", "-p", "/clear")
                chats[key] = json.loads(cleared)["session_id"]
            model.tool = tool
            flag = "--resume" if key in chats else "--session-id"
            run(flag, chats.setdefault(key, str(uuid4())), "--allowedTools", "mcp__plugin_nearic_nearic__" + tool,
                "--max-turns", "3", "-p", "probe")
            return json.loads(model.replies.get(timeout=5))

        yield call


@contextmanager
def openclaw(client, assets, url, cert, consent):
    host = importlib.import_module("openclaw-gateway")
    with tempfile.TemporaryDirectory() as tmp, serve(host.Model) as model:
        root = Path(tmp).resolve()
        with host.gateway(root, Path(assets), Path(client), url, model, cert) as (_, turn):
            # Exercise the same native sign-in action as the installed skill.
            model.tool = "connect"
            invitation = turn("owner-a")
            match = re.search(r"https://127[.]0[.]0[.]1:\d+/oauth/mcp/authorize[?][^\s<>\"\\)]+", invitation)
            assert match, "Gateway did not offer sign-in in the private owner chat"
            finish(match[0], consent)

            def call(key, tool, *, reset=False):
                model.tool = tool
                reply = turn("owner-" + key.lower(), reset=reset)
                # Gateway labels the structured tool result in the model transcript.
                return json.loads(reply.removeprefix("structuredContent:\n"))

            yield call
