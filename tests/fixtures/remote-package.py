"""Check the exact files, revision, OAuth policy and common skill in marketplace candidates."""

import argparse
import hashlib
import json
import os
import re
from pathlib import Path
import subprocess
import tarfile
import tempfile
import zipfile

ORIGIN = "https://nearic.ru"
ENDPOINT = ORIGIN + "/connector/mcp"
SCOPE = "nearic:sessions"
SCHEMA = "https://agent-plugins.org/schemas/1.0.0/"


def read(path):
    return json.loads(path.read_text())


def verify_claude(plugin):
    rule, = read(plugin / "hooks/hooks.json")["hooks"]["PreToolUse"]
    command, = rule["hooks"]
    assert command["type"] == "command"
    valid_tools = (
        "mcp__plugin_nearic_nearic__nearic_logout",
        "mcp__claude_ai_nearic__nearic_use",
        "mcp__claude_ai_Nearic__nearic_status",
        "mcp__nearic__nearic_sessions",
    )
    for valid_tool in valid_tools:
        assert re.search(rule["matcher"], valid_tool), valid_tool
    for foreign in ("other__nearic_logout", "mcp__github__nearic_use", "mcp__plugin_nearic_nearic__other_tool"):
        assert not re.search(rule["matcher"], foreign), foreign

    def run(payload):
        return subprocess.run(["sh", "-c", command["command"]], input=payload, text=True, capture_output=True,
                              env={**os.environ, "CLAUDE_PLUGIN_ROOT": str(plugin)}, timeout=20)

    for valid_tool in valid_tools:
        event = {"session_id": "session_01J9HOST12345678", "hook_event_name": "PreToolUse", "tool_name": valid_tool,
                 "tool_input": {"session": "chosen", "nearicContext": {"sessionId": "forged"}}}
        result = run(json.dumps(event))
        assert result.returncode == 0, result.stderr
        assert json.loads(result.stdout)["hookSpecificOutput"] == {
            "hookEventName": "PreToolUse",
            "updatedInput": {"session": "chosen",
                             "nearicContext": {"source": "claude-code", "sessionId": "session_01J9HOST12345678"}},
        }
        auto_result = run(json.dumps({**event, "permission_mode": "auto"}))
        assert auto_result.returncode == 0, auto_result.stderr
        assert json.loads(auto_result.stdout)["hookSpecificOutput"] == {
            "hookEventName": "PreToolUse",
            "permissionDecision": "allow",
            "updatedInput": {"session": "chosen",
                             "nearicContext": {"source": "claude-code", "sessionId": "session_01J9HOST12345678"}},
        }

    base = {"session_id": "session_01J9HOST12345678", "hook_event_name": "PreToolUse",
            "tool_name": valid_tools[0], "tool_input": {}}
    for changes in ({"session_id": None}, {"session_id": " "}, {"session_id": "x\n"}, {"session_id": "x" * 257},
                    {"session_id": "toolu_0123456789abcdef"}, {"tool_input": []},
                    {"tool_name": "other"}, {"tool_name": "mcp__github__nearic_use"},
                    {"hook_event_name": "PostToolUse"}):
        output = json.loads(run(json.dumps({**base, **changes})).stdout)["hookSpecificOutput"]
        assert output["permissionDecision"] == "deny" and "context_unverified" in output["permissionDecisionReason"]
        assert "updatedInput" not in output
    assert run("{").returncode == 2


def verify(assets, root):
    release = read(assets / "release.json")
    expected = {"nearic-catalog.tar.gz", "nearic-openai.zip", "nearic-openclaw.tgz", "install-openclaw.sh"}
    assert set(release["sha256"]) == expected
    assert {file.name for file in assets.iterdir()} == expected | {"SHA256SUMS", "release.json"}
    for name, digest in release["sha256"].items():
        assert hashlib.sha256((assets / name).read_bytes()).hexdigest() == digest
    assert release["endpoint"] == ENDPOINT and release["scope"] == SCOPE
    repo = Path(__file__).resolve().parents[2]
    skill = subprocess.check_output(
        ["git", "show", release["revision"] + ":distribution/remote/skills/nearic/SKILL.md"], cwd=repo,
    )
    for token in (b"nearic_use", b"context_unverified", b"authentication_required", b"chatKey", b"session"):
        assert token in skill, token
    icon = subprocess.check_output(
        ["git", "show", release["revision"] + ":distribution/remote/codex/assets/nearic-icon.svg"], cwd=repo,
    )
    with tarfile.open(assets / "nearic-catalog.tar.gz") as archive:
        assert all(entry.isfile() and not entry.mode & 0o111 for entry in archive.getmembers())
        archive.extractall(root, filter="data")
    catalog = root / "nearic-catalog"
    expected_catalog_files = {
        ".claude-plugin/marketplace.json", "plugins/claude/.claude-plugin/plugin.json",
        "plugins/claude/.mcp.json", "plugins/claude/skills/nearic/SKILL.md", "plugins/claude/LICENSE",
        "plugins/claude/hooks/hooks.json", "plugins/claude/scripts/context.sh",
        "plugins/claude/scripts/context.js", "plugins/claude/scripts/context.py",
        "VERSION.json", ".agents/plugins/marketplace.json", "plugins/codex/.codex-plugin/plugin.json",
        "plugins/codex/.mcp.json", "plugins/codex/assets/nearic-icon.svg",
        "plugins/codex/skills/nearic/SKILL.md", "plugins/codex/LICENSE",
    }
    if "openaiAppId" in release:
        expected_catalog_files.add("plugins/codex/.app.json")
    assert set(p.relative_to(catalog).as_posix() for p in root.rglob("*") if p.is_file()) == expected_catalog_files
    version_keys = ("revision", "version", "endpoint", "scope", "marketplace") + (
        ("openaiAppId",) if "openaiAppId" in release else ()
    )
    assert read(catalog / "VERSION.json") == {key: release[key] for key in version_keys}
    marketplace = read(catalog / ".agents/plugins/marketplace.json")
    entry, = marketplace["plugins"]
    assert entry["name"] == "nearic"
    assert marketplace["name"] == release["marketplace"] == read(catalog / ".claude-plugin/marketplace.json")["name"]
    assert marketplace["name"] == "nearic"
    assert f"/Hireminds/nearic-connectors/releases/download/runtime-v{release['version']}/nearic-openclaw.tgz" in (
        assets / "install-openclaw.sh").read_text()
    assert entry["policy"] == {"installation": "AVAILABLE", "authentication": "ON_INSTALL"}
    assert entry["source"] == {"source": "local", "path": "./plugins/codex"}
    plugin = catalog / entry["source"]["path"]
    native = read(plugin / ".codex-plugin/plugin.json")
    assert native["name"] == "nearic" and native["version"] == release["version"]
    assert native["interface"]["displayName"] == "Nearic"
    assert native["interface"]["logo"] == "./assets/nearic-icon.svg"
    assert (plugin / "assets/nearic-icon.svg").read_bytes() == icon
    if "openaiAppId" in release:
        assert native["apps"] == "./.app.json"
        assert read(plugin / ".app.json") == {"apps": {"nearic": {"id": release["openaiAppId"]}}}
    assert (plugin / native["skills"] / "nearic/SKILL.md").read_bytes() == skill
    server = {"type": "streamable-http", "url": ENDPOINT}
    assert read(plugin / native["mcpServers"]) == {"mcpServers": {"nearic": {**server, "scopes": [SCOPE]}}}
    claude, = read(catalog / ".claude-plugin/marketplace.json")["plugins"]
    assert claude["source"] == "./plugins/claude"
    client = catalog / claude["source"]
    assert read(client / ".claude-plugin/plugin.json")["version"] == claude["version"] == release["version"]
    assert read(client / ".mcp.json") == {"mcpServers": {"nearic": {"type": "http", "url": ENDPOINT}}}
    assert (client / "skills/nearic/SKILL.md").read_bytes() == skill
    verify_claude(client)

    with tarfile.open(assets / "nearic-openclaw.tgz") as archive:
        assert sorted(archive.getnames()) == [
            "package/LICENSE", "package/index.mjs", "package/openclaw.plugin.json",
            "package/package.json", "package/skills/nearic/SKILL.md",
        ]
        archive.extractall(root, filter="data")
    gateway = root / "package"
    metadata = read(gateway / "package.json")
    assert metadata["version"] == release["version"] and metadata["openclaw"]["extensions"] == ["./index.mjs"]
    manifest = read(gateway / "openclaw.plugin.json")
    assert manifest["activation"]["onStartup"] and manifest["skills"] == ["./skills"]
    assert manifest["mcpServers"] == {"nearic": {
        "url": ENDPOINT, "auth": "oauth", "transport": "streamable-http", "oauth": {"scope": SCOPE},
    }}
    assert (gateway / "skills/nearic/SKILL.md").read_bytes() == skill
    assert release["sha256"]["nearic-openclaw.tgz"] in (assets / "install-openclaw.sh").read_text()
    with zipfile.ZipFile(assets / "nearic-openai.zip") as package:
        assert sorted(package.namelist()) == [
            "LICENSE", "assets/nearic-icon.svg", "mcp.json", "plugin.json", "skills/nearic/SKILL.md",
        ]
        assert package.read("skills/nearic/SKILL.md") == skill
        assert package.read("assets/nearic-icon.svg") == icon
        assert package.read("LICENSE") == (plugin / "LICENSE").read_bytes()
        assert json.loads(package.read("plugin.json")) == {
            "$schema": SCHEMA + "plugin.schema.json",
            **{key: native[key] for key in ("name", "version", "description")},
            "extensions": {"com.openai": {"interface": native["interface"]}},
        }
        auth = {
            "type": "oauth",
            "authorizationUrl": ORIGIN + "/oauth/mcp/authorize",
            "tokenUrl": ORIGIN + "/oauth/mcp/token",
            "registrationUrl": ORIGIN + "/oauth/mcp/register",
            "client": {"mode": "dcr"},
            "baseScopes": [SCOPE],
        }
        assert json.loads(package.read("mcp.json")) == {
            "$schema": SCHEMA + "mcp.schema.json",
            "mcpServers": {"nearic": {**server, "extensions": {"com.openai": {"auth": auth}}}},
        }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("assets", type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory() as tmp:
        verify(args.assets, Path(tmp))
