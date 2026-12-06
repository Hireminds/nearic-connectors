"""Check the exact plugin that Desktop syncs from the Git repository."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[2]


class ClaudeMarketplace(unittest.TestCase):
    def test_desktop_package_and_session_launcher(self):
        catalog = json.loads((ROOT / ".claude-plugin/marketplace.json").read_text())
        entry = next(p for p in catalog["plugins"] if p["name"] == "nearic")
        plugin = ROOT / entry["source"]
        manifest = json.loads((plugin / ".claude-plugin/plugin.json").read_text())
        self.assertEqual(entry["version"], manifest["version"])
        self.assertFalse((plugin / "bin").exists(), "Desktop rejects top-level bin/")
        with tempfile.TemporaryDirectory() as tmp:
            env_file = Path(tmp) / "session"
            subprocess.run(
                ["bash", str(plugin / "hooks/session-start.sh")], check=True,
                env={**os.environ, "CLAUDE_PLUGIN_ROOT": str(plugin), "CLAUDE_ENV_FILE": str(env_file)},
            )
            subprocess.run(
                ["bash", "-ec", 'source "$1" && test "$NEARIC_CLAUDE_BIN" -ef "$2"',
                 "check", str(env_file), str(plugin / "scripts/nearic")], check=True,
            )
