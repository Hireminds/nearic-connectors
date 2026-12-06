"""Check the exact files, revision, OAuth policy and common skill in both candidates."""

import argparse
import hashlib
import json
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


def verify(assets, root):
    release = read(assets / "release.json")
    expected = {"nearic-catalog.tar.gz", "nearic-openai.zip"}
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
        "VERSION.json", ".agents/plugins/marketplace.json", "plugins/codex/.codex-plugin/plugin.json",
        "plugins/codex/.mcp.json", "plugins/codex/skills/nearic/SKILL.md", "plugins/codex/LICENSE",
    }
    assert read(catalog / "VERSION.json") == {key: release[key] for key in ("revision", "version", "endpoint", "scope")}
    marketplace = read(catalog / ".agents/plugins/marketplace.json")
    entry, = marketplace["plugins"]
    assert entry["name"] == marketplace["name"] == "nearic"
    assert entry["policy"] == {"installation": "AVAILABLE", "authentication": "ON_INSTALL"}
    assert entry["source"] == {"source": "local", "path": "./plugins/codex"}
    plugin = catalog / entry["source"]["path"]
    native = read(plugin / ".codex-plugin/plugin.json")
    assert native["name"] == "nearic" and native["version"] == release["version"]
    assert (plugin / native["skills"] / "nearic/SKILL.md").read_bytes() == skill
    server = {"type": "streamable-http", "url": ENDPOINT}
    assert read(plugin / native["mcpServers"]) == {"mcpServers": {"nearic": {**server, "scopes": [SCOPE]}}}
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
