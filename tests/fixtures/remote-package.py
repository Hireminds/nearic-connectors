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

ENDPOINT = "https://nearic.ru/connector/mcp"
SCOPE = "nearic:sessions"
SCHEMA = "https://agent-plugins.org/schemas/1.0.0/"


def read(path):
    return json.loads(path.read_text())


def verify_claude(plugin):
    rule, = read(plugin / "hooks/hooks.json")["hooks"]["PreToolUse"]
    command, = rule["hooks"]
    assert command["type"] == "command"
    tool = "mcp__plugin_nearic_nearic__nearic_logout"
    assert re.search(rule["matcher"], tool) and not re.search(rule["matcher"], "other__nearic_logout")

    def run(payload):
        return subprocess.run(["sh", "-c", command["command"]], input=payload, text=True, capture_output=True,
                              env={**os.environ, "CLAUDE_PLUGIN_ROOT": str(plugin)}, timeout=20)

    event = {"session_id": "host", "hook_event_name": "PreToolUse", "tool_name": tool,
             "tool_input": {"session": "chosen", "nearicContext": {"sessionId": "forged"}}}
    result = run(json.dumps(event))
    assert result.returncode == 0, result.stderr
    assert json.loads(result.stdout)["hookSpecificOutput"] == {
        "hookEventName": "PreToolUse",
        "updatedInput": {"session": "chosen", "nearicContext": {"source": "claude-code", "sessionId": "host"}},
    }
    for changes in ({"session_id": None}, {"session_id": " "}, {"session_id": "x\n"}, {"session_id": "x"*257},
                    {"tool_input": []}, {"tool_name": "other"}, {"hook_event_name": "PostToolUse"}):
        output = json.loads(run(json.dumps({**event, **changes})).stdout)["hookSpecificOutput"]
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
    assert b"nearic_use" in skill and b"context_unverified" in skill and b"authentication_required" in skill
    with tarfile.open(assets / "nearic-catalog.tar.gz") as archive:
        assert all(entry.isfile() and not entry.mode & 0o111 for entry in archive.getmembers())
        archive.extractall(root, filter="data")
    catalog = root / "nearic-catalog"
    assert set(p.relative_to(catalog).as_posix() for p in root.rglob("*") if p.is_file()) == {
        ".claude-plugin/marketplace.json", "plugins/claude/.claude-plugin/plugin.json",
        "plugins/claude/.mcp.json", "plugins/claude/skills/nearic/SKILL.md", "plugins/claude/LICENSE",
        "plugins/claude/hooks/hooks.json", "plugins/claude/scripts/context.sh",
        "plugins/claude/scripts/context.js", "plugins/claude/scripts/context.py",
        "VERSION.json", ".agents/plugins/marketplace.json", "plugins/codex/.codex-plugin/plugin.json",
        "plugins/codex/.mcp.json", "plugins/codex/skills/nearic/SKILL.md", "plugins/codex/LICENSE",
    }
    assert read(catalog / "VERSION.json") == {key: release[key] for key in ("revision", "version", "endpoint", "scope", "marketplace")}
    marketplace = read(catalog / ".agents/plugins/marketplace.json")
    entry, = marketplace["plugins"]
    assert entry["name"] == "nearic"
    assert marketplace["name"] == release["marketplace"] == read(catalog / ".claude-plugin/marketplace.json")["name"]
    repo_name = {"nearic": "nearic-connectors", "nearic-pilot": "nearic-pilot"}[marketplace["name"]]
    assert f"/Hireminds/{repo_name}/releases/download/runtime-v{release['version']}/nearic-openclaw.tgz" in (
        assets / "install-openclaw.sh").read_text()
    assert entry["policy"] == {"installation": "AVAILABLE", "authentication": "ON_INSTALL"}
    assert entry["source"] == {"source": "local", "path": "./plugins/codex"}
    plugin = catalog / entry["source"]["path"]
    native = read(plugin / ".codex-plugin/plugin.json")
    assert native["name"] == "nearic" and native["version"] == release["version"]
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
        assert sorted(package.namelist()) == ["LICENSE", "mcp.json", "plugin.json", "skills/nearic/SKILL.md"]
        assert package.read("skills/nearic/SKILL.md") == skill
        assert package.read("LICENSE") == (plugin / "LICENSE").read_bytes()
        assert json.loads(package.read("plugin.json")) == {
            "$schema": SCHEMA + "plugin.schema.json",
            **{key: native[key] for key in ("name", "version", "description")},
        }
        # OpenAI documents this vendor extension even though the generic 1.0.0
        # schema rejects extension fields. Only the actual importer can qualify it.
        auth = {"type": "oauth", "client": {"mode": "dcr"}, "baseScopes": [SCOPE]}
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
