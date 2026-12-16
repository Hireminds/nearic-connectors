"""Exercise the packaged local Codex plugin with isolated model, Service and profiles."""

import argparse
import hashlib
import importlib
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
import zipfile

from runtime_service import fixture

host = importlib.import_module("desktop-app-server")
SERVER = "nearic_runtime"
TOOLS = {
    "nearic_use",
    "nearic_continue",
    "nearic_cancel",
    "nearic_status",
    "nearic_session_status",
    "nearic_sessions",
    "nearic_disconnect",
    "nearic_logout",
    "nearic_ask",
    "nearic_voice_settings",
}


def call(server, thread, tool, expected, **arguments):
    result = server.rpc("mcpServer/tool/call", {
        "threadId": thread, "server": SERVER, "tool": tool, "arguments": arguments,
    })
    return host.reply_outcome(result, expected)


def skills(server, workspace):
    result = server.rpc("skills/list", {"cwds": [str(workspace)], "forceReload": True})
    return [item for item in result["data"][0]["skills"] if item["enabled"] and "nearic" in item["name"]]


def resume(server, thread):
    server.rpc("thread/resume", {"threadId": thread, "excludeTurns": True})
    result = server.rpc("mcpServerStatus/list", {"threadId": thread, "detail": "toolsAndAuthOnly"})
    nearic, = [entry for entry in result["data"] if entry["name"] == SERVER]
    assert set(nearic["tools"]) == TOOLS, nearic.get("toolsError")
    assert set(nearic["tools"]["nearic_use"]["inputSchema"]["properties"]) == {"deviceId", "session", "transfer", "title"}
    for tool in nearic["tools"].values():
        assert "threadId" not in tool["inputSchema"]["properties"]
        assert "nearicContext" not in tool["inputSchema"]["properties"]


def git(env, directory, *args):
    subprocess.run(["git", *args], cwd=directory, env=env, check=True, timeout=20)


def commit_fixture(env, directory):
    git(env, directory, "init", "-q")
    git(env, directory, "add", ".")
    git(env, directory, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
        "commit", "-qm", "Synthetic catalog or skill")


def check_portable_skill(codex, env, root, catalog, model):
    relative = Path(".agents/skills/nearic/SKILL.md")
    source = root / "skill-source"
    (source / relative).parent.mkdir(parents=True)
    shutil.copyfile(catalog / "skills/nearic/SKILL.md", source / relative)
    commit_fixture(env, source)
    workspace = root / "project"
    git(env, root, "clone", "-q", str(source), str(workspace))
    other = root / "second-owner"
    other.mkdir()
    other_profile = other / ".codex"
    other_profile.mkdir()
    second = other / "project"
    isolated = dict(env, HOME=str(other), CODEX_HOME=str(other_profile), PATH="/usr/bin:/bin")
    git(isolated, other, "clone", "-q", str(source), str(second))
    with host.app_server(codex, isolated, second, model, root / "diagnostics") as server:
        assert any(Path(item["path"]) == second / relative for item in skills(server, second))
        (other / relative).parent.mkdir(parents=True)
        shutil.copyfile(source / relative, other / relative)
        outside = other / "outside"
        outside.mkdir()
        assert any(Path(item["path"]) == other / relative for item in skills(server, outside))
    return workspace


def exercise(codex, root, catalog, model, service, use_git):
    profile = root / "custom Codex profile"
    profile.mkdir()
    env = {
        "HOME": str(root), "CODEX_HOME": str(profile),
        "PATH": str(root / "bin") + os.pathsep + os.environ["PATH"],
        "CI": "1", "RUST_LOG": "warn", "NO_PROXY": "127.0.0.1,localhost",
        "HTTP_PROXY": "http://127.0.0.1:1", "HTTPS_PROXY": "http://127.0.0.1:1",
        "ALL_PROXY": "http://127.0.0.1:1", "NEARIC_DISABLE_AUTO_BRIDGE": "1",
    }
    workspace = check_portable_skill(codex, env, root, catalog, model)
    launch = codex, env, workspace, model, root / "diagnostics"
    with host.app_server(*launch) as server:
        assert skills(server, workspace)
        threads = []
        for _ in range(2):
            thread = server.rpc("thread/start", {"cwd": str(workspace)})["thread"]["id"]
            server.turn(thread)
            threads.append(thread)
    first, second = threads

    plugin = catalog / "plugins/codex"
    for name in ("mcp.json", ".mcp.json"):
        manifest = plugin / name
        document = json.loads(manifest.read_text())
        config = document["mcpServers"][SERVER]
        assert set(document["mcpServers"]) == {SERVER}
        assert config["type"] == "stdio" and "url" not in config
        config["env"] = {
            "NEARIC_ORIGIN": service.origin,
            "NEARIC_CA_FILE": str(service.cert),
            "SSL_CERT_FILE": str(service.cert),
            "NEARIC_DISABLE_AUTO_BRIDGE": "1",
        }
        manifest.write_text(json.dumps(document))
    source = catalog
    if use_git:
        commit_fixture(env, catalog)
        source = "https://github.com/example/nearic-fixture.git"
        git(env, root, "config", "--global", "url." + catalog.as_uri() + ".insteadOf", source)
    for step in (["marketplace", "add", source], ["add", "nearic@nearic"]):
        subprocess.run([codex, "plugin", "--disable", "remote_plugin", "-c",
                        f'chatgpt_base_url="http://127.0.0.1:{model.server_port}/backend-api/"', *step],
                       cwd=workspace, env=env, check=True, timeout=30)

    with host.app_server(*launch) as server:
        assert any(item.get("pluginId") == "nearic@nearic" for item in skills(server, workspace))
        for thread in threads:
            resume(server, thread)
        server.approval_server, server.approval_tools = SERVER, TOOLS
        assert call(server, first, "nearic_session_status", "status")["signedIn"] is False
        assert call(server, first, "nearic_sessions", "sessions")["signedIn"] is False
        missing = call(server, first, "nearic_status", "authentication_required")
        assert all(key in missing["message"] for key in ("nearic_use", "verificationUri", "nearic_continue"))
        assert service.starts == service.pings == 0 and not service.channels
        item, = server.turn(first, [("nearic_use", {})])
        assert item["server"] == SERVER and item["arguments"] == {}
        waiting = host.reply_outcome(item["result"], "authorization_pending")
        assert waiting["verificationUri"].startswith(service.origin + "/oauth/device?")
        assert all(waiting[key] for key in ("userCode", "installationId", "fingerprint", "retryAfterMs"))
        assert "private-fixture-device-code" not in json.dumps(waiting)
        other = call(server, second, "nearic_use", "authorization_pending", session="design")
        assert other["requestId"] != waiting["requestId"]
        assert service.starts == 1 and not service.channels

    service.approved = True
    time.sleep(1.1)
    with host.app_server(*launch) as server:
        for thread in threads:
            resume(server, thread)
        call(server, second, "nearic_continue", "request_not_found", requestId=waiting["requestId"])
        first_result = call(server, first, "nearic_continue", "connected")
        second_result = call(server, second, "nearic_continue", "connected")
        assert first_result["requestId"] == waiting["requestId"]
        assert first_result["device"]["name"] == "Fixture BOX"
        assert first_result["channelId"] != second_result["channelId"]
        assert service.exchanges == 1 and len(service.channels) == 2 and service.pings == 0
        status = call(server, second, "nearic_session_status", "status")
        assert status["session"] == "design" and status["availability"] == "unknown"
        # A shell command with this host-provided thread shares the exact SQLite selection.
        binary = root / ("fixture-binary" if use_git else "bin/nearic")
        shell_env = dict(env, CODEX_THREAD_ID=second, NEARIC_ORIGIN=service.origin,
                         NEARIC_CA_FILE=str(service.cert))
        cli_status = subprocess.check_output([binary, "status", "--json"], cwd=root, env=shell_env, timeout=30)
        assert json.loads(cli_status) == status
        sessions = call(server, second, "nearic_sessions", "sessions")["sessions"]
        assert [s["session"] for s in sessions if s["active"]] == ["design"]
        server.approval_server, server.approval_tools = SERVER, TOOLS
        question = {"title": "When?", "options": [{"id": "today", "label": "Today"}], "allowText": True}
        started, finished = server.turn(first, [("nearic_ask", {"question": question}), ("nearic_ask", None)])
        request_id = host.reply_outcome(started["result"], "pending")["requestId"]
        reply = host.reply_outcome(finished["result"], "answered")
        assert reply["requestId"] == request_id and reply["answer"]["text"] == "  Another time "
        assert len(service.questions) == 1
        call(server, second, "nearic_ask", "request_not_found", requestId=request_id)
        assert service.pings == 0
        ping = call(server, first, "nearic_status", "ok")
        assert ping["firmwareVersion"] == "fixture-firmware"
        call(server, second, "nearic_continue", "request_not_found", requestId=ping["requestId"])
        assert call(server, first, "nearic_continue", "ok") == ping
        assert service.pings == 1
        service.device_name = "Renamed BOX"
        assert call(server, second, "nearic_continue", "connected")["device"]["name"] == "Renamed BOX"
        service.channels.clear()
        call(server, first, "nearic_continue", "access_denied")
        call(server, second, "nearic_continue", "access_denied")
        assert not service.channels, "reading saved results recreated a channel after reset"
        service.revoked = True
        call(server, first, "nearic_status", "access_revoked")
        assert service.pings == 1
    if use_git:
        cache = root / ".local/share/nearic/runtime"
        assert list(cache.glob("*/nearic"))
        cache.rename(root / "offline-cache")
        (root / "bin/curl").write_text("#!/bin/sh\nexit 1\n")
        with host.app_server(*launch) as server:
            thread = server.rpc("thread/start", {"cwd": str(workspace)})["thread"]["id"]
            result = server.rpc("mcpServerStatus/list", {"threadId": thread, "detail": "toolsAndAuthOnly"})
            nearic, = [item for item in result["data"] if item.get("pluginId") == "nearic@nearic"]
            assert nearic["name"] == SERVER and not nearic["tools"] and nearic["toolsError"]
    assert not (profile / "auth.json").exists()
    assert not subprocess.check_output(["git", "status", "--porcelain"], cwd=workspace, env=env)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("assets", type=Path)
    parser.add_argument("--codex", required=True, type=Path)
    parser.add_argument("--git", action="store_true", help="clone the isolated catalog and exercise automatic download")
    args = parser.parse_args()
    codex = args.codex.resolve(strict=True)
    version = subprocess.check_output([codex, "--version"], text=True).strip()
    architecture = {"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[platform.machine()]
    target = platform.system().lower() + "-" + architecture
    with tempfile.TemporaryDirectory(prefix="nearic-codex-runtime-") as tmp:
        root = Path(tmp).resolve()
        with tarfile.open(args.assets / "nearic-catalog.tar.gz") as archive:
            archive.extractall(root, filter="data")
        catalog = root / "nearic-catalog"
        if not args.git:
            plugin = catalog / "plugins/codex"
            plugin.rename(root / "catalog-original")
            with zipfile.ZipFile(args.assets / "nearic-codex.zip") as archive:
                archive.extractall(plugin)
        metadata = json.loads((catalog / "VERSION.json").read_text())
        binary = args.assets / ("nearic-" + target)
        with binary.open("rb") as stream:
            assert hashlib.file_digest(stream, "sha256").hexdigest() == metadata["binaries"][target]
        (root / "bin").mkdir()
        installed = root / ("fixture-binary" if args.git else "bin/nearic")
        shutil.copyfile(binary, installed)
        installed.chmod(0o755)
        if args.git:
            curl = root / "bin/curl"
            curl.write_text("""#!/bin/sh
set -eu
while [ "$1" != --output ]; do shift; done
cp "$HOME/fixture-binary" "$2"
""")
            curl.chmod(0o755)
        with fixture(root) as service, host.FixtureModel() as model:
            worker = threading.Thread(target=model.serve_forever, daemon=True)
            worker.start()
            try:
                state = root / ("Library/Application Support/Nearic" if platform.system() == "Darwin" else ".local/state/nearic")
                state.mkdir(parents=True, exist_ok=True)
                state.chmod(0o755)
                exercise(codex, root, catalog, model, service, args.git)
                assert state.stat().st_mode & 0o777 == 0o700
            finally:
                model.shutdown()
                worker.join(timeout=3)
        source = "Git" if args.git else "unpacked ZIP via local"
        print(f'{version} {target} {metadata["revision"]} {source} marketplace, login, resume, A/B, ping and revoke passed')


if __name__ == "__main__":
    main()
