"""Check the exact Claude and Codex runtime marketplace plugin templates and Desktop sync invariants."""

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
        pinned_plugin = ROOT / entry["source"]
        manifest = json.loads((pinned_plugin / ".claude-plugin/plugin.json").read_text())
        self.assertEqual(entry["version"], manifest["version"])
        self.assertFalse((pinned_plugin / "bin").exists(), "Desktop rejects top-level bin/")

        runtime_claude = ROOT / "distribution/runtime/claude"
        self.assertFalse((runtime_claude / "bin").exists(), "Desktop rejects top-level bin/")
        servers = json.loads((runtime_claude / ".mcp.json").read_text())["mcpServers"]
        self.assertEqual(servers, {
            "nearic": {
                "command": "sh",
                "args": ["${CLAUDE_PLUGIN_ROOT}/scripts/nearic", "mcp"],
            },
        })

        icon_svg = (ROOT / "distribution/runtime/codex/assets/nearic-icon.svg").read_text()
        self.assertIn("translate(10 10)", icon_svg)

        hooks = json.loads((runtime_claude / "hooks/hooks.json").read_text())["hooks"]
        rule, question = hooks["PreToolUse"]
        self.assertEqual(question["matcher"], "^AskUserQuestion$")
        for event in ("PermissionRequest", "PostToolUse", "PostToolUseFailure"):
            self.assertEqual(hooks[event][0]["matcher"], question["matcher"])
        command, = rule["hooks"]
        for tool, session, mode in (
            ("mcp__plugin_nearic_nearic__nearic_session_status", "fded8b24-4c0d-4e71-94e5-7d2865d04404", "default"),
            ("mcp__claude_ai_nearic__nearic_use", "session_01J9CLOUD987654321", "auto"),
            ("mcp__claude_ai_Nearic__nearic_status", "session_01J9COWORK12345678", "bypassPermissions"),
        ):
            self.assertRegex(tool, rule["matcher"])
            result = subprocess.run(
                ["sh", "-c", command["command"]], check=True, text=True, capture_output=True, timeout=10,
                env={**os.environ, "CLAUDE_PLUGIN_ROOT": str(runtime_claude)},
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
