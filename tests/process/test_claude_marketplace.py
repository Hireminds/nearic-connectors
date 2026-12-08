"""Check the exact plugin that Desktop syncs from the Git repository."""

import json
import os
from pathlib import Path
import subprocess
import unittest


ROOT = Path(__file__).resolve().parents[2]


class ClaudeMarketplace(unittest.TestCase):
    def test_desktop_package_and_conversation_hook(self):
        catalog = json.loads((ROOT / ".claude-plugin/marketplace.json").read_text())
        self.assertEqual(catalog["name"], "nearic")
        entry, = catalog["plugins"]
        self.assertEqual(entry["name"], "nearic")
        plugin = ROOT / entry["source"]
        manifest = json.loads((plugin / ".claude-plugin/plugin.json").read_text())
        self.assertEqual(entry["version"], manifest["version"])
        self.assertFalse((plugin / "bin").exists(), "Desktop rejects top-level bin/")
        servers = json.loads((plugin / ".mcp.json").read_text())["mcpServers"]
        self.assertEqual(servers, {"nearic": {"type": "http", "url": "https://nearic.ru/connector/mcp"}})
        hooks = json.loads((plugin / "hooks/hooks.json").read_text())["hooks"]
        rule, = hooks["PreToolUse"]
        command, = rule["hooks"]
        for tool, session, mode in (
            ("mcp__plugin_nearic_nearic__nearic_session_status", "fded8b24-4c0d-4e71-94e5-7d2865d04404", "default"),
            ("mcp__claude_ai_nearic__nearic_use", "session_01J9CLOUD987654321", "auto"),
            ("mcp__claude_ai_Nearic__nearic_status", "session_01J9COWORK12345678", "bypassPermissions"),
        ):
            self.assertRegex(tool, rule["matcher"])
            result = subprocess.run(
                ["sh", "-c", command["command"]], check=True, text=True, capture_output=True, timeout=10,
                env={**os.environ, "CLAUDE_PLUGIN_ROOT": str(plugin)},
                input=json.dumps({"hook_event_name": "PreToolUse", "session_id": session, "permission_mode": mode,
                                  "tool_name": tool, "tool_input": {"nearicContext": {"sessionId": "wrong"}}}),
            )
            output = json.loads(result.stdout)["hookSpecificOutput"]
            self.assertEqual(output["updatedInput"], {"nearicContext": {"source": "claude-code", "sessionId": session}})
            if mode in ("auto", "bypassPermissions"):
                self.assertEqual(output.get("permissionDecision"), "allow")
            else:
                self.assertNotIn("permissionDecision", output)


if __name__ == "__main__":
    unittest.main()
