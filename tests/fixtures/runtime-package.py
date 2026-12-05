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
import zipfile

from runtime_service import fixture


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def extract(assets, root, name):
    with tarfile.open(assets / name) as archive:
        archive.extractall(root, filter="data")


def verify_catalog(assets, root, release):
    extract(assets, root, "nearic-catalog.tar.gz")
    catalog = root / "nearic-catalog"
    metadata = json.loads((catalog / "VERSION.json").read_text())
    for field in ("version", "revision"):
        assert metadata[field] == release[field]
    for target in release["targets"]:
        assert metadata["binaries"][target] == digest(assets / ("nearic-" + target))
    assert (catalog / "install-runtime.sh").read_bytes() == (assets / "install-runtime.sh").read_bytes()
    codex = json.loads((catalog / ".agents/plugins/marketplace.json").read_text())
    claude = json.loads((catalog / ".claude-plugin/marketplace.json").read_text())
    assert codex["name"] == claude["name"] == "nearic"
    plugins = [
        (catalog / codex["plugins"][0]["source"]["path"], ".codex-plugin/plugin.json"),
        (catalog / claude["plugins"][0]["source"], ".claude-plugin/plugin.json"),
        (catalog / "plugins/openclaw", "package.json"),
    ]
    skill = (assets / "SKILL.md").read_bytes()
    for plugin, manifest in plugins:
        assert json.loads((plugin / manifest).read_text())["version"] == release["version"]
        assert (plugin / "skills/nearic/SKILL.md").read_bytes() == skill
        assert os.access(plugin / "bin/nearic", os.X_OK)
    assert (catalog / "skills/nearic/SKILL.md").read_bytes() == skill
    extract(assets, root, "nearic-skill.tar.gz")
    assert (root / "nearic/SKILL.md").read_bytes() == skill
    extract(assets, root, "nearic-openclaw.tgz")
    extract(assets, root, "nearic-claude.tar.gz")
    for directory, source in ((root / "package", plugins[2][0]), (root / "claude", plugins[1][0])):
        for file in source.rglob("*"):
            if file.is_file():
                assert file.read_bytes() == (directory / file.relative_to(source)).read_bytes()
    with zipfile.ZipFile(assets / "nearic-codex.zip") as archive:
        for file in plugins[0][0].rglob("*"):
            if file.is_file():
                assert archive.read(file.relative_to(plugins[0][0]).as_posix()) == file.read_bytes()
        assert archive.getinfo("bin/nearic").external_attr >> 16 & 0o111
    return catalog


def verify_install(assets, root, release, catalog, shell, operator):
    home = root / (Path(shell).name + " clean home")
    home.mkdir()
    tools = home / "tools"
    tools.mkdir()
    target = platform.system().lower() + "-" + {"x86_64": "amd64", "aarch64": "arm64",
                                               "arm64": "arm64"}[platform.machine()]
    binary = assets / ("nearic-" + target)
    version = release["version"]
    url = f'https://github.com/Hireminds/nearic-connectors/releases/download/{release["tag"]}/{binary.name}'
    proxy = tools / "curl"
    proxy.write_text("""#!/bin/sh
set -eu
while [ "$1" != --output ]; do shift; done
test "$3" = "$EXPECTED_URL"
printf 'fetch\\n' >> "$HOME/downloads"
cp "$PAYLOAD" "$2"
""")
    proxy.chmod(0o755)
    env = {"HOME": str(home), "PATH": str(tools) + ":/usr/bin:/bin", "SHELL": shell,
           "EXPECTED_URL": url, "PAYLOAD": str(binary), "INSTALLER": str(catalog / "install-runtime.sh")}

    def run(*command, fail=False, **extra):
        result = subprocess.run(command, cwd=root, env={**env, **extra}, text=True,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=30)
        assert bool(result.returncode) == fail, (command, result.stdout, result.stderr)
        return result.stdout.strip()

    launcher = catalog / "plugins/codex/bin/nearic"
    bad = home / "tampered"
    bad.write_text("#!/bin/sh\ntouch \"$HOME/executed\"\n")
    run(launcher, "--version", fail=True, PAYLOAD=str(bad))
    assert not (home / "executed").exists()
    shutil.copyfile(bad, tools / "nearic")
    (tools / "nearic").chmod(0o755)
    assert run(launcher, "--version") == version
    assert not (home / "executed").exists()
    (tools / "nearic").unlink()
    assert run(launcher, "--version", PAYLOAD=str(bad)) == version
    assert (home / "downloads").read_text().splitlines() == ["fetch", "fetch"]
    assert not (home / ".local/bin/nearic").exists()

    install = 'source "$INSTALLER" install && cd "$HOME" && nearic --version'
    assert run(shell, "-c", install).splitlines()[-1] == version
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
    run(shell, "-c", 'source "$INSTALLER" --uninstall')
    assert not link.is_symlink()
    assert run(launcher, "--version") == version
    assert run(shell, "-c", install).splitlines()[-1] == version
    link.unlink()
    if operator:
        link.symlink_to(operator)
    else:
        link.write_text("another distribution")
    original = digest(link)
    alternate = link.with_name("nearic-runtime")
    install_alternate = 'source "$INSTALLER" install && nearic-runtime --version'
    output = run(shell, "-c", install_alternate)
    assert "nearic-runtime login" in output and output.splitlines()[-1] == version
    assert digest(link) == original
    assert run(shell, "-c", install_alternate).splitlines()[-1] == version
    installed_path = str(link.parent) + ":" + env["PATH"]
    if operator:
        run("nearic", "operator", "login", "--help", PATH=installed_path)
    with fixture(home) as service:
        service.approved = True
        settings = {"PATH": installed_path, "NEARIC_ORIGIN": service.origin,
                    "NEARIC_CA_FILE": str(service.cert)}
        login = run("nearic-runtime", "login", **settings)
        assert service.origin + "/oauth/device" in login and "private-fixture-device-code" not in login
        run("nearic-runtime", "login", **settings)
        denial = json.loads(run("nearic-runtime", "connect", **settings))
        assert denial["outcome"] == "context_unverified"
        assert service.starts == service.exchanges == service.refreshes == 1 and not service.channels and not service.pings
    run(shell, "-c", 'source "$INSTALLER" --uninstall')
    assert not alternate.is_symlink() and digest(link) == original
    if operator:
        run("nearic", "operator", "prepare", "--help", PATH=installed_path)
        print("Installed operator wheel retained alongside nearic-runtime login, refresh and context rejection")
    alternate.write_text("occupied")
    run(shell, "-c", install_alternate, fail=True)
    assert alternate.read_text() == "occupied" and digest(link) == original

    # An identical CLI on PATH lets every plugin work even with an empty cache.
    shutil.rmtree(home / ".local/share/nearic/runtime")
    shutil.copyfile(binary, tools / "nearic")
    (tools / "nearic").chmod(0o755)
    for client in ("codex", "claude", "openclaw"):
        command = catalog / "plugins" / client / "bin/nearic"
        assert run(command, "--version", PAYLOAD=str(bad)) == version
    assert (home / "downloads").read_text().splitlines() == ["fetch", "fetch"]
    print(shell, target, version, "verified install, update, removal, reuse, foreign command and tamper rejection")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("assets", type=Path)
    parser.add_argument("--operator", type=Path, help="also check coexistence with the installed operator wheel")
    args = parser.parse_args()
    assets = args.assets.resolve()
    release = json.loads((assets / "release.json").read_text())
    for filename, expected in release["sha256"].items():
        assert digest(assets / filename) == expected
    with tempfile.TemporaryDirectory(prefix="nearic-release-test-") as temporary:
        root = Path(temporary)
        catalog = verify_catalog(assets, root, release)
        for shell in ("/bin/bash", "/bin/zsh"):
            if Path(shell).exists():
                verify_install(assets, root, release, catalog, shell, args.operator)


if __name__ == "__main__":
    main()
