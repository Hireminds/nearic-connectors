"""Run an isolated native Codex client against a loopback OAuth and MCP fixture."""

import importlib
import json
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import threading
import tomllib
from urllib.parse import urlsplit
from urllib.request import ProxyHandler, build_opener

host = importlib.import_module("desktop-app-server")
TOOLS = {"nearic_use", "nearic_status", "nearic_sessions", "nearic_session_status",
         "nearic_continue", "nearic_cancel", "nearic_logout", "nearic_disconnect"}


def skills(server, workspace):
    result = server.rpc("skills/list", {"cwds": [str(workspace)], "forceReload": True})
    return [item for item in result["data"][0]["skills"] if item["enabled"] and "nearic" in item["name"]]


def git(env, directory, *args):
    subprocess.run(["git", *args], cwd=directory, env=env, check=True, timeout=20)


def commit_fixture(env, directory):
    git(env, directory, "init", "-q")
    git(env, directory, "add", ".")
    git(env, directory, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
        "commit", "-qm", "Synthetic catalog or skill")


def environment(root):
    return {
        "HOME": str(root), "CODEX_HOME": str(root / "Codex profile"),
        "PATH": os.environ["PATH"], "CI": "1", "RUST_LOG": "warn",
        "NO_PROXY": "127.0.0.1,localhost", "HTTP_PROXY": "http://127.0.0.1:1",
        "HTTPS_PROXY": "http://127.0.0.1:1", "ALL_PROXY": "http://127.0.0.1:1",
    }


def login(server, consent):
    login = server.rpc("mcpServer/oauth/login", {"name": host.SERVER})
    url = login["authorizationUrl"]
    assert urlsplit(url).hostname in {"localhost", "127.0.0.1"}
    callback = consent(url)
    assert urlsplit(callback).hostname in {"localhost", "127.0.0.1", "::1"}
    with build_opener(ProxyHandler({})).open(callback, timeout=8) as response:
        assert response.status == 200
    done = server.wait(lambda msg: msg.get("method") == "mcpServer/oauthLogin/completed")
    assert done["params"]["success"], "App Server MCP login failed"


def discover(server, thread):
    result = server.rpc("mcpServerStatus/list", {"threadId": thread, "detail": "toolsAndAuthOnly"})
    nearic, = [entry for entry in result["data"] if entry["name"] == host.SERVER]
    assert set(nearic["tools"]) == TOOLS, "unexpected tool list after consent"
    for tool in nearic["tools"].values():
        assert set(tool["inputSchema"].get("properties", {})) <= {
            "session", "transfer", "deviceId", "requestId", "chatKey",
        }


def run(codex, assets, url, cert, consent, exercise, *, use_git=False):
    """consent(url) returns callback URL. exercise(stage, call) uses call('A'|'B'|'fork', tool, **args)."""
    assert urlsplit(url).scheme == "https" and urlsplit(url).hostname in {"localhost", "127.0.0.1"}
    with tempfile.TemporaryDirectory(prefix="nearic-codex-") as tmp, host.FixtureModel() as model:
        root = Path(tmp).resolve()
        with tarfile.open(Path(assets) / "nearic-catalog.tar.gz") as archive:
            archive.extractall(root, filter="data")
        catalog = root / "nearic-catalog"
        manifest = catalog / "plugins/codex/.mcp.json"
        document = json.loads(manifest.read_text())
        config = document["mcpServers"][host.SERVER]
        assert config["url"] == "https://nearic.ru/connector/mcp"
        config["url"] = url
        manifest.write_text(json.dumps(document))
        env = dict(environment(root), CODEX_CA_CERTIFICATE=str(Path(cert).resolve()))
        source = catalog
        plugin = catalog / "plugins/codex/.codex-plugin/plugin.json"
        candidate = plugin.read_text()
        if use_git:
            # Seed an older revision of this OAuth package, then upgrade in place.
            plugin.write_text(json.dumps({**json.loads(candidate), "version": "0.0.1"}))
            commit_fixture(env, catalog)
            source = "https://github.com/example/nearic-fixture.git"
            git(env, root, "config", "--global", "url." + catalog.as_uri() + ".insteadOf", source)
        workspace = root / "workspace"
        profile = Path(env["CODEX_HOME"])
        workspace.mkdir()
        profile.mkdir(mode=0o700)
        config_path = profile / "config.toml"
        config_path.write_text('mcp_oauth_credentials_store = "file"\n')
        launch = codex, env, workspace, model, root / "diagnostics"
        worker = threading.Thread(target=model.serve_forever, daemon=True)
        worker.start()
        try:
            marketplace = json.loads((catalog / ".agents/plugins/marketplace.json").read_text())["name"]
            plugin_id = "nearic@" + marketplace
            host.install_marketplace(codex, env, workspace, model, source, marketplace)
            assert "mcp_servers" not in tomllib.loads(config_path.read_text())
            threads = {}
            with host.app_server(*launch, show_log=False) as server:
                assert any(item.get("pluginId") == plugin_id for item in skills(server, workspace))
                for chat in ("A", "B"):
                    thread = server.rpc("thread/start", {"cwd": str(workspace)})["thread"]["id"]
                    server.turn(thread)
                    threads[chat] = thread
                host.assert_transport_rejected(server, threads["A"], "nearic_use")
                login(server, consent)
            for stage in ("connected", "resumed"):
                if stage == "resumed" and use_git:
                    plugin.write_text(candidate)
                    commit_fixture(env, catalog)
                    base = f'chatgpt_base_url="http://127.0.0.1:{model.server_port}/backend-api/"'
                    for step in (["marketplace", "upgrade", marketplace], ["add", plugin_id]):
                        subprocess.run([codex, "plugin", "--disable", "remote_plugin", "-c", base, *step],
                                       cwd=workspace, env=env, check=True, timeout=30)
                with host.app_server(*launch, show_log=False) as server:
                    if stage == "resumed" and use_git:
                        version = json.loads(candidate)["version"]
                        assert any(version in Path(item["path"]).parts for item in skills(server, workspace))
                    server.approval_tools = TOOLS
                    for thread in threads.values():
                        server.rpc("thread/resume", {"threadId": thread, "excludeTurns": True})
                        discover(server, thread)
                    if stage == "resumed":
                        fork = server.rpc("thread/fork", {"threadId": threads["A"]})["thread"]["id"]
                        assert fork not in threads.values()
                        threads["fork"] = fork
                        discover(server, fork)

                    def call(chat, tool, *, via_model=False, **arguments):
                        thread = threads[chat]
                        if via_model:
                            item, = server.turn(thread, [(tool, arguments)])
                            assert item["server"] == host.SERVER and item["arguments"] == arguments
                            result = item["result"]
                        else:
                            params = host.tool_call_options(thread, tool, arguments)
                            result = server.rpc("mcpServer/tool/call", params)
                        try:
                            return result.get("structuredContent") or json.loads(result["content"][0]["text"])
                        except json.JSONDecodeError:
                            if result.get("isError"):
                                raise RuntimeError("MCP transport rejected the call") from None
                            raise

                    exercise(stage, call)
            assert not (profile / "auth.json").exists()
            return threads
        finally:
            model.shutdown()
            worker.join(timeout=3)
