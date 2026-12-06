"""Install a remote candidate and a separate portable skill with native Codex."""

import argparse
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import threading
import time
from urllib.parse import urlsplit

from desktop_mcp_fixture import DesktopMCP
from remote_codex import commit_fixture, environment, git, host, run, skills

TOOLS = {
    "nearic_use": ("deviceId", "session", "transfer"), "nearic_status": ("requestId",),
    "nearic_continue": ("requestId", "deviceId"), "nearic_cancel": ("requestId",),
    "nearic_session_status": (), "nearic_sessions": (), "nearic_disconnect": (), "nearic_logout": (),
}


def check_portable_skill(codex, env, root, catalog, model):
    relative = Path(".agents/skills/nearic/SKILL.md")
    source = root / "skill-source"
    (source / relative).parent.mkdir(parents=True)
    shutil.copyfile(catalog / "nearic/SKILL.md", source / relative)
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


def check_transport(args, root):
    with DesktopMCP(root, scope="nearic:sessions", tools=TOOLS, refresh=True) as service:
        worker = threading.Thread(target=service.serve_forever, daemon=True)
        worker.start()
        channels = {}

        def check(stage, call):
            if stage == "connected":
                channels["A"] = call("A", "nearic_use", via_model=True)["channelId"]
                channels["B"] = call("B", "nearic_use")["channelId"]
                assert channels["A"] != channels["B"]
                pending = {chat: call(chat, "nearic_status")["requestId"] for chat in channels}
                for chat in ("B", "A"):
                    result = call(chat, "nearic_status", requestId=pending[chat])
                    assert result["outcome"] == "ok" and result["channelId"] == channels[chat]
                assert call("B", "nearic_status", requestId=pending["A"])["outcome"] == "request_not_found"
                time.sleep(1.1)  # The initial access token must expire before resume.
            else:
                assert call("A", "nearic_use")["channelId"] == channels["A"]
                assert call("B", "nearic_use")["channelId"] == channels["B"]
                assert call("fork", "nearic_use")["channelId"] not in channels.values()
                service.revoked = True
                count = len(service.actions)
                unauthorized = service.unauthorized
                try:
                    assert call("A", "nearic_status").get("outcome") == "authentication_required"
                except RuntimeError:
                    pass
                assert len(service.actions) == count and service.unauthorized > unauthorized

        try:
            threads = run(args.codex, args.plugins, service.url, service.cert,
                          lambda url: host.follow_consent(service, url), check, use_git=args.git)
            assert service.consents == service.exchanges == 1 and service.refreshes >= 1
            assert len(service.registrations) == 1
            callback, = service.registrations[0]["redirect_uris"]
            assert urlsplit(callback).path == "/callback"
            assert set(service.channels) == set(threads.values())
        finally:
            service.shutdown()
            worker.join(timeout=3)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("plugins", type=Path)
    parser.add_argument("--skill-assets", type=Path)
    parser.add_argument("--codex", required=True, type=Path)
    parser.add_argument("--git", action="store_true", help="clone the isolated Git marketplace")
    args = parser.parse_args()
    args.codex = args.codex.resolve(strict=True)
    version = subprocess.check_output([args.codex, "--version"], text=True).strip()
    with tempfile.TemporaryDirectory(prefix="nearic-codex-tests-") as tmp:
        root = Path(tmp).resolve()
        check_transport(args, root)
        if args.skill_assets:
            with tarfile.open(args.skill_assets / "nearic-skill.tar.gz") as archive:
                archive.extractall(root, filter="data")
            with host.FixtureModel() as model:
                worker = threading.Thread(target=model.serve_forever, daemon=True)
                worker.start()
                try:
                    check_portable_skill(args.codex, environment(root), root, root, model)
                finally:
                    model.shutdown()
                    worker.join(timeout=3)
    print(f"{version} native OAuth, refresh, A/B, resume, fork, revocation verified with simulated Service and model")


if __name__ == "__main__":
    main()
