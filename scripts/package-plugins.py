#!/usr/bin/env python3
"""Build candidates for native marketplaces and portable OpenAI import."""

import argparse
from pathlib import Path
import shutil
import tempfile

from package_common import digest, prepare_release, write_archive, write_checksums, write_json, write_zip


URL = "https://nearic.ru/connector/mcp"
SCOPE = "nearic:sessions"
SCHEMAS = "https://agent-plugins.org/schemas/1.0.0/"
DESCRIPTION = "Connect this conversation to your Nearic BOX, manage sessions and check live connectivity."


def contents(source, plugin):
    target = plugin / "skills/nearic"
    target.mkdir(parents=True)
    shutil.copyfile(source / "distribution/remote/skills/nearic/SKILL.md", target / "SKILL.md")
    shutil.copyfile(source / "LICENSE", plugin / "LICENSE")


def build(source, root, destination, revision, version, *, pilot):
    marketplace = "nearic-pilot" if pilot else "nearic"
    repository = "nearic-pilot" if pilot else "nearic-connectors"
    metadata = {"revision": revision, "version": version, "endpoint": URL, "scope": SCOPE, "marketplace": marketplace}
    manifest = {"name": "nearic", "version": version, "description": DESCRIPTION}
    server = {"type": "streamable-http", "url": URL}

    # Codex reads marketplace policy before it starts the plugin. Ask the host
    # for native OAuth at install when available. Keep the server name stable.
    catalog = root / "nearic-catalog"
    plugin = catalog / "plugins/codex"
    contents(source, plugin)
    write_json(plugin / ".codex-plugin/plugin.json", {
        **manifest, "author": {"name": "Nearic"}, "license": "MIT",
        "homepage": "https://nearic.ru", "skills": "./skills/", "mcpServers": "./.mcp.json",
    })
    write_json(plugin / ".mcp.json", {"mcpServers": {"nearic": {**server, "scopes": [SCOPE]}}})
    write_json(catalog / ".agents/plugins/marketplace.json", {
        "name": marketplace, "plugins": [{
            "name": "nearic", "source": {"source": "local", "path": "./plugins/codex"},
            "policy": {"installation": "AVAILABLE", "authentication": "ON_INSTALL"},
            "category": "Productivity",
        }],
    })
    claude = catalog / "plugins/claude"
    shutil.copytree(source / "distribution/remote/claude", claude)
    contents(source, claude)
    write_json(claude / ".claude-plugin/plugin.json", {**manifest, "license": "MIT"})
    write_json(claude / ".mcp.json", {"mcpServers": {"nearic": {"type": "http", "url": URL}}})
    write_json(catalog / ".claude-plugin/marketplace.json", {
        "name": marketplace, "owner": {"name": "Nearic"},
        "plugins": [{**manifest, "source": "./plugins/claude"}],
    })
    write_json(catalog / "VERSION.json", metadata)
    write_archive(destination / "nearic-catalog.tar.gz", catalog)

    gateway = root / "package"
    shutil.copytree(source / "distribution/remote/openclaw", gateway)
    contents(source, gateway)
    write_json(gateway / "package.json", {
        **manifest, "name": "@nearic/openclaw", "license": "MIT", "type": "module",
        "openclaw": {"extensions": ["./index.mjs"], "compat": {"pluginApi": ">=2026.12.3"}},
    })
    write_json(gateway / "openclaw.plugin.json", {
        "id": "nearic", "name": "Nearic", "description": DESCRIPTION, "skills": ["./skills"],
        "activation": {"onStartup": True},
        "contracts": {"tools": ["nearic__nearic_use"]},
        "configSchema": {"type": "object", "properties": {}, "additionalProperties": False},
        "mcpServers": {"nearic": {
            "url": URL, "transport": "streamable-http", "auth": "oauth", "oauth": {"scope": SCOPE},
        }},
    })
    archive = destination / "nearic-openclaw.tgz"
    write_archive(archive, gateway)
    installer = (source / "distribution/runtime/install-openclaw.sh.in").read_text()
    (destination / "install-openclaw.sh").write_text(
        installer.replace("@REPOSITORY@", repository).replace("@VERSION@", version).replace("@SHA256@", digest(archive))
    )

    # The Agent Plugins importer uses root manifests and OpenAI extensions.
    portable = root / "openai"
    contents(source, portable)
    write_json(portable / "plugin.json", {"$schema": SCHEMAS + "plugin.schema.json", **manifest})
    auth = {"type": "oauth", "client": {"mode": "dcr"}, "baseScopes": [SCOPE]}
    write_json(portable / "mcp.json", {
        "$schema": SCHEMAS + "mcp.schema.json",
        "mcpServers": {"nearic": {**server, "extensions": {"com.openai": {"auth": auth}}}},
    })
    write_zip(destination / "nearic-openai.zip", portable)
    write_checksums(destination, metadata)


def main():
    with tempfile.TemporaryDirectory(prefix="nearic-plugins-") as temporary:
        root = Path(temporary)
        parser = argparse.ArgumentParser(description=__doc__)
        parser.add_argument("--pilot", action="store_true", help="Build the separate Hireminds/nearic-pilot catalog")
        args, revision, version, source, destination = prepare_release(parser, root)
        build(source, root, destination, revision, version, pilot=args.pilot)


if __name__ == "__main__":
    main()
