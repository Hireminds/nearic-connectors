"""Exercise the exact runtime release assets in a clean home with offline downloads."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import tarfile
import tempfile
from uuid import UUID

from runtime_service import fixture


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def extract(assets, root, name):
    with tarfile.open(assets / name) as archive:
        archive.extractall(root, filter="data")


def verify_skill(assets, root):
    extract(assets, root, "nearic-skill.tar.gz")
    assert (root / "nearic/SKILL.md").read_bytes() == (assets / "SKILL.md").read_bytes()
    assert (assets / "install-runtime.sh").read_bytes() == (assets / "install.sh").read_bytes()
    assert not list(assets.glob("*catalog*")), "plugin releases must be independent of CLI releases"


def verify_install(assets, root, release, shell, operator):
    home = root / (Path(shell).name + " clean home")
    home.mkdir()
    tools = home / "tools"
    tools.mkdir()
    target = platform.system().lower() + "-" + {"x86_64": "amd64", "aarch64": "arm64",
                                               "arm64": "arm64"}[platform.machine()]
    binary = assets / ("nearic-" + target)
    version = release["version"]
    url = f'https://github.com/Hireminds/nearic-connectors/releases/download/{release["tag"]}'
    proxy = tools / "curl"
    proxy.write_text("""#!/bin/sh
set -eu
while [ "$1" != --output ]; do shift; done
test "$3" = "$CLI_URL"
cp "$CLI_ARCHIVE" "$2"
""")
    proxy.chmod(0o755)
    (tools / "uv").symlink_to(shutil.which("uv"))
    (tools / "python3.12").symlink_to(shutil.which("python3.12"))
    archive = "nearic-cli-" + target + ".tar.gz"
    env = {"CLI_URL": url + "/" + archive, "CLI_ARCHIVE": str(assets / archive),
           "UV_CACHE_DIR": str(root / "uv-cache"), "HOME": str(home), "PATH": str(tools) + ":/usr/bin:/bin", "SHELL": shell,
           "INSTALLER": str(assets / "install.sh")}

    def run(*command, fail=False, **extra):
        result = subprocess.run(command, cwd=root, env={**env, **extra}, text=True,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=180)
        assert bool(result.returncode) == fail, (command, result.stdout, result.stderr)
        return result.stdout.strip()

    bad = home / "tampered"
    bad.write_text("#!/bin/sh\ntouch \"$HOME/executed\"\n")
    startup = home / (".zshrc" if shell.endswith("zsh") else ".bashrc")
    startup.write_text("# user settings\n")
    install = 'source "$INSTALLER" install && test -n "$NEARIC_SHELL_ID" && cd "$HOME" && nearic --version'
    run(shell, "-c", install, fail=True, CLI_ARCHIVE=str(bad))
    assert not (home / ".local/bin/nearic").exists()
    state = home / ("Library/Application Support/Nearic" if platform.system() == "Darwin" else ".local/state/nearic")
    state.mkdir(parents=True, exist_ok=True)
    state.chmod(0o755)
    assert run(shell, "-c", install).splitlines()[-1] == version
    assert state.stat().st_mode & 0o777 == 0o700
    link = home / ".local/bin/nearic"
    assert digest(link) == digest(binary)
    assert "login" in run(link, "--help")
    assert "mcp" in run(link, "--help")
    profile = home / (".zshrc" if shell.endswith("zsh") else ".profile")
    assert run(shell, "-c", 'source "$1" && nearic --version', shell, profile) == version
    old = home / ".local/share/nearic/runtime/older"
    old.mkdir()
    shutil.copyfile(bad, old / "nearic")
    link.unlink()
    link.symlink_to(old / "nearic")
    assert run(shell, "-c", install).splitlines()[-1] == version
    assert profile.read_text().count("# Nearic CLI") == 1
    # Immediate activation, update in place, and a nested independent shell.
    ids = run(shell, "-ic", """
        source "$INSTALLER" install >/dev/null || exit 1
        echo "$NEARIC_SHELL_ID"
        source "$INSTALLER" install >/dev/null || exit 1
        echo "$NEARIC_SHELL_ID"
        "$SHELL" -ic 'echo "$NEARIC_SHELL_ID"'
    """).splitlines()
    assert len(ids) == 3 and UUID(ids[0]) == UUID(ids[1]) != UUID(ids[2]), ids
    assert not list(home.rglob("routes.sqlite3")), "unused shells should not initialize SQLite"
    run(shell, "-ic", 'source "$INSTALLER" --uninstall && test -z "${NEARIC_SHELL_ID:-}"')
    assert startup.read_text() == "# user settings\n"
    assert "# Nearic CLI" not in profile.read_text()
    assert not link.is_symlink()
    assert run(shell, "-c", install).splitlines()[-1] == version
    link.unlink()
    link.write_text("another distribution")
    run(shell, "-c", install, fail=True)
    assert link.read_text() == "another distribution"
    link.unlink()
    alternate = link.with_name("nearic-runtime")
    alternate.symlink_to(old / "nearic")
    if operator:
        link.symlink_to(operator.resolve())
    else:
        link.symlink_to(old / "nearic")
    previous = link.resolve()
    run(shell, "-c", install, fail=True, CLI_ARCHIVE=str(bad))
    assert link.resolve() == previous and alternate.exists()
    assert run(shell, "-c", install).splitlines()[-1] == version
    assert digest(link) == digest(binary) and not alternate.exists()
    python = link.resolve().parent / "usb/bin/python"
    run(python, "-I", str(Path(__file__).with_name("installed-station-tls.py").resolve()), str(link))
    installed_path = str(link.parent) + ":" + env["PATH"]
    for action in ("login", "prepare", "label", "reset"):
        run("nearic", "operator", action, "--help", PATH=installed_path)
    with fixture(home) as service:
        service.approved = True
        settings = {"PATH": installed_path, "NEARIC_ORIGIN": service.origin,
                    "NEARIC_CA_FILE": str(service.cert)}
        login = run("nearic", "login", **settings)
        assert service.origin + "/oauth/device" in login and "private-fixture-device-code" not in login
        run("nearic", "login", **settings)
        denial = json.loads(run("nearic", "connect", "--json", **settings))
        assert denial["outcome"] == "context_unverified" and "NEARIC_CONTEXT_ID" in denial["message"]
        assert service.starts == service.exchanges == service.refreshes == 1 and not service.channels and not service.pings

        # Each command starts a new process. Nested shells inherit the parent
        # environment, yet must get distinct contexts, even in the same cwd.
        responses = run(shell, "-ic", """
            nearic connect --session design --json
            "$SHELL" -ic 'nearic connect --session docs --json
                nearic connect --session design --json
                nearic status --json'
            cd "$HOME"
            nearic status --json
        """, **settings)
        first, second, conflict, inner, outer = map(json.loads, responses.splitlines())
        assert first["channelId"] != second["channelId"]
        assert conflict["outcome"] == "transfer_required"
        assert inner["session"] == "docs" and outer["session"] == "design"
        resumed = json.loads(run(shell, "-ic", "nearic connect --session design --json", **settings))
        assert resumed["channelId"] == first["channelId"]
        assert "Fixture BOX" in run(shell, "-ic", "nearic connect --session design && nearic status", **settings)
        assert service.starts == 1 and not service.pings
        portable = dict(settings, NEARIC_CONTEXT_PROFILE="example", NEARIC_CONTEXT_ID="thread-a")
        connected = json.loads(run("nearic", "connect", "--session", "design", "--json", **portable))
        assert connected["channelId"] not in (first["channelId"], second["channelId"])
        assert json.loads(run("nearic", "status", "--json", **portable))["session"] == "design"
        assert json.loads(run("nearic", "disconnect", "--json", **portable))["outcome"] == "disconnected"
        run(shell, "-c", install)
        assert json.loads(run("nearic", "status", "--json", **settings,
                              NEARIC_CONTEXT_PROFILE="example", NEARIC_CONTEXT_ID="thread-a"))["signedIn"]
    run(shell, "-c", 'source "$INSTALLER" --uninstall')
    assert not alternate.is_symlink() and not link.exists()

    print(shell, target, version, "verified install, update, removal, foreign command and tamper rejection")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("assets", type=Path)
    parser.add_argument("--operator", type=Path, help="check upgrade from the installed operator wheel")
    args = parser.parse_args()
    assets = args.assets.resolve()
    release = json.loads((assets / "release.json").read_text())
    for filename, expected in release["sha256"].items():
        assert digest(assets / filename) == expected
    with tempfile.TemporaryDirectory(prefix="nearic-release-test-") as temporary:
        root = Path(temporary)
        verify_skill(assets, root)
        for shell in ("/bin/bash", "/bin/zsh"):
            if Path(shell).exists():
                verify_install(assets, root, release, shell, args.operator)


if __name__ == "__main__":
    main()
