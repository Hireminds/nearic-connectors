"""Install the GitHub release with native OpenClaw and an offline asset mirror."""

import shutil
import sys
import json
import os
from pathlib import Path
import subprocess
import tempfile
import tarfile


REPO = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(REPO / "scripts"))
from package_common import write_archive


def main():
    with tempfile.TemporaryDirectory(prefix="nearic-openclaw-") as tmp:
        root = Path(tmp)
        repo = "nearic-connectors"
        if len(sys.argv) == 2:
            assets = Path(sys.argv[1])
            if json.loads((assets / "release.json").read_text()).get("marketplace") == "nearic-pilot":
                repo = "nearic-pilot"
            installer = (assets / "install-openclaw.sh").read_text()
            archive = shutil.copy2(assets / "nearic-openclaw.tgz", root)
            with tarfile.open(archive) as bundle:
                bundle.extractall(root, filter="data")
        else:
            installer = (REPO / "install-openclaw.sh").read_text()
            shutil.copytree(REPO / "plugins/openclaw", root / "package")
            write_archive(root / "nearic-openclaw.tgz", root / "package")
        skill = root / "package/skills/nearic/SKILL.md"
        version = json.loads((root / "package/package.json").read_text())["version"]
        url = f"https://github.com/Hireminds/{repo}/releases/download/runtime-v{version}/nearic-openclaw.tgz"
        home = root / "clean home"
        downloads = root / "downloads"
        home.mkdir()
        downloads.mkdir()
        curl = root / "curl"
        curl.write_text("""#!/bin/sh
set -eu
while [ "$1" != --output ]; do shift; done
test "$3" = "$EXPECTED_URL"
cp "$PAYLOAD" "$2"
""")
        curl.chmod(0o755)
        env = {
            "HOME": str(home), "TMPDIR": str(downloads),
            "PATH": str(root) + os.pathsep + os.environ["PATH"],
            "EXPECTED_URL": url, "PAYLOAD": str(root / "nearic-openclaw.tgz"),
            "OPENCLAW_NO_RESPAWN": "1", "NO_PROXY": "127.0.0.1,localhost",
            "HTTPS_PROXY": "http://127.0.0.1:1", "HTTP_PROXY": "http://127.0.0.1:1",
        }

        def install(*, fail=False, **extra):
            result = subprocess.run(["sh"], cwd=home, env={**env, **extra}, input=installer,
                                    text=True, capture_output=True, timeout=180)
            assert bool(result.returncode) == fail, (result.stdout, result.stderr)
            assert not list(downloads.glob("nearic-openclaw.*"))
            return result.stdout + result.stderr

        state = home / ".openclaw"
        assert "SHA-256" in install(fail=True, PAYLOAD=str(skill))
        assert not state.exists(), "tampered archive reached OpenClaw"
        # Invalid profiles fall back to default in the SDK. Preserve even
        # unregistered files there before invoking OpenClaw with --force.
        orphan_home = root / "orphan home"
        marker = orphan_home / ".openclaw/extensions/nearic/existing"
        marker.parent.mkdir(parents=True)
        marker.write_text("keep")
        for profile in ("bad/profile", "-bad", "x" * 65, " space "):
            assert "Invalid OPENCLAW_PROFILE" in install(
                fail=True, HOME=str(orphan_home), OPENCLAW_PROFILE=profile)
            assert marker.read_text() == "keep"
        assert "openclaw gateway restart" in install()
        plugin = state / "extensions/nearic"
        assert (plugin / "skills/nearic/SKILL.md").read_bytes() == (skill).read_bytes()
        assert json.loads((plugin / "package.json").read_text())["version"] == version
        result = subprocess.check_output(["openclaw", "plugins", "inspect", "nearic", "--json"],
                                         cwd=home, env=env, text=True, timeout=90)
        details = json.loads(result)["plugin"]
        assert details["id"] == "nearic" and details["enabled"]
        marker = plugin / "existing"
        marker.write_text("keep")
        assert "already exists" in install(fail=True)
        assert marker.read_text() == "keep"

        if len(sys.argv) == 2:
            # Explicit replacement is the native upgrade route for GitHub archives.
            metadata = root / "package/package.json"
            old = json.loads(metadata.read_text())
            old["version"] = "0.0.1"
            metadata.write_text(json.dumps(old))
            previous = root / "previous.tgz"
            write_archive(previous, root / "package")
            for source, expected in ((previous, "0.0.1"), (archive, version)):
                subprocess.run(["openclaw", "plugins", "install", "--force", "--accept-capabilities", source],
                               cwd=home, env=env, stdin=subprocess.DEVNULL, capture_output=True, check=True, timeout=180)
                assert json.loads((plugin / "package.json").read_text())["version"] == expected

        other = root / "other state"
        orphan = other / "extensions/nearic"
        orphan.mkdir(parents=True)
        assert "already exists" in install(fail=True, OPENCLAW_STATE_DIR=str(other))
        assert not list(orphan.iterdir())
        print("OpenClaw verified GitHub install, activation, cleanup, tamper and conflict rejection")


if __name__ == "__main__":
    main()
