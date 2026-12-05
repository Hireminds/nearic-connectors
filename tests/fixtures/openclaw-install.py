"""Install the GitHub release with native OpenClaw and an offline asset mirror."""

import argparse
import json
import os
from pathlib import Path
import subprocess
import tempfile


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("assets", type=Path)
    args = parser.parse_args()
    assets = args.assets.resolve()
    release = json.loads((assets / "release.json").read_text())
    url = f'https://github.com/Hireminds/nearic-connectors/releases/download/{release["tag"]}/nearic-openclaw.tgz'
    installer = (assets / "install-openclaw.sh").read_text()
    with tempfile.TemporaryDirectory(prefix="nearic-openclaw-") as tmp:
        root = Path(tmp)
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
            "EXPECTED_URL": url, "PAYLOAD": str(assets / "nearic-openclaw.tgz"),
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
        assert "SHA-256" in install(fail=True, PAYLOAD=str(assets / "SKILL.md"))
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
        assert (plugin / "skills/nearic/SKILL.md").read_bytes() == (assets / "SKILL.md").read_bytes()
        assert json.loads((plugin / "package.json").read_text())["version"] == release["version"]
        result = subprocess.check_output(["openclaw", "plugins", "inspect", "nearic", "--json"],
                                         cwd=home, env=env, text=True, timeout=90)
        details = json.loads(result)["plugin"]
        assert details["id"] == "nearic" and details["enabled"]
        marker = plugin / "existing"
        marker.write_text("keep")
        assert "already exists" in install(fail=True)
        assert marker.read_text() == "keep"

        other = root / "other state"
        orphan = other / "extensions/nearic"
        orphan.mkdir(parents=True)
        assert "already exists" in install(fail=True, OPENCLAW_STATE_DIR=str(other))
        assert not list(orphan.iterdir())
        print("OpenClaw verified GitHub install, activation, cleanup, tamper and conflict rejection")


if __name__ == "__main__":
    main()
