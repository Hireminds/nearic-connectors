#!/usr/bin/env python3
"""Build the Nearic marketplace, Gateway package and OpenAI import archive."""

import argparse
import json
from pathlib import Path
import re
import shutil
import tempfile

from package_common import digest, prepare_release, write_archive, write_checksums, write_json, write_zip


ORIGIN = "https://nearic.ru"
URL = ORIGIN + "/connector/mcp"
SCOPE = "nearic:sessions"
SCHEMAS = "https://agent-plugins.org/schemas/1.0.0/"
DESCRIPTION = "Connect this conversation to your Nearic BOX, manage sessions and check live connectivity."
APP_ID_PATTERN = re.compile(r"^asdk_app_[A-Za-z0-9_-]{8,128}$")

INTERFACE = {
    "displayName": "Nearic",
    "shortDescription": "Connect conversations to your Nearic BOX, manage sessions, and verify live device status.",
    "longDescription": (
        "Connect each conversation to your Nearic BOX through Nearic Service, "
        "switch or transfer named sessions across chats, and run live device connectivity checks."
    ),
    "developerName": "Nearic",
    "category": "Productivity",
    "capabilities": ["Interactive", "Write"],
    "websiteURL": ORIGIN,
    "privacyPolicyURL": ORIGIN + "/privacy",
    "termsOfServiceURL": ORIGIN + "/terms",
    "defaultPrompt": [
        "Connect my Nearic BOX to this conversation",
        "Show my active Nearic session and available sessions",
        "Ping my Nearic BOX and report firmware and uptime",
    ],
    "brandColor": "#070809",
    "composerIcon": "./assets/nearic-icon.svg",
    "logo": "./assets/nearic-icon.svg",
}


def contents(source, plugin):
    target = plugin / "skills/nearic"
    target.mkdir(parents=True)
    shutil.copyfile(source / "distribution/remote/skills/nearic/SKILL.md", target / "SKILL.md")
    shutil.copyfile(source / "LICENSE", plugin / "LICENSE")


def copy_codex_assets(source, plugin):
    assets = plugin / "assets"
    assets.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(source / "distribution/remote/codex/assets/nearic-icon.svg", assets / "nearic-icon.svg")


def resolve_openai_app_id(source, cli_app_id):
    app_id = cli_app_id
    if app_id is None:
        config_path = source / "distribution/remote/codex/openai-app.json"
        if config_path.exists():
            app_id = json.loads(config_path.read_text(encoding="utf-8")).get("id")
    if app_id is None:
        return None
    if not isinstance(app_id, str) or not APP_ID_PATTERN.fullmatch(app_id):
        raise ValueError(f"invalid OpenAI ChatGPT App ID: {app_id!r}")
    return app_id


def build(source, root, destination, revision, version, openai_app_id=None):
    marketplace = "nearic"
    app_id = resolve_openai_app_id(source, openai_app_id)
    metadata = {
        "revision": revision,
        "version": version,
        "endpoint": URL,
        "scope": SCOPE,
        "marketplace": marketplace,
        **({"openaiAppId": app_id} if app_id else {}),
    }
    manifest = {"name": "nearic", "version": version, "description": DESCRIPTION}
    server = {"type": "streamable-http", "url": URL}

    # Codex reads marketplace policy before it starts the plugin. Ask the host
    # for native OAuth at install when available. Keep the server name stable.
    catalog = root / "nearic-catalog"
    plugin = catalog / "plugins/codex"
    contents(source, plugin)
    copy_codex_assets(source, plugin)
    codex_manifest = {
        **manifest,
        "author": {"name": "Nearic", "url": ORIGIN},
        "license": "MIT",
        "homepage": ORIGIN,
        "repository": "https://github.com/Hireminds/nearic-connectors",
        "skills": "./skills/",
        "mcpServers": "./.mcp.json",
        **({"apps": "./.app.json"} if app_id else {}),
        "interface": INTERFACE,
    }
    write_json(plugin / ".codex-plugin/plugin.json", codex_manifest)
    write_json(plugin / ".mcp.json", {"mcpServers": {"nearic": {**server, "scopes": [SCOPE]}}})
    if app_id:
        write_json(plugin / ".app.json", {"apps": {"nearic": {"id": app_id}}})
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
        installer.replace("@REPOSITORY@", "nearic-connectors").replace("@VERSION@", version).replace("@SHA256@", digest(archive))
    )

    # The Agent Plugins importer uses root manifests and OpenAI extensions.
    portable = root / "openai"
    contents(source, portable)
    copy_codex_assets(source, portable)
    write_json(portable / "plugin.json", {
        "$schema": SCHEMAS + "plugin.schema.json",
        **manifest,
        "extensions": {"com.openai": {"interface": INTERFACE}},
    })
    auth = {
        "type": "oauth",
        "authorizationUrl": ORIGIN + "/oauth/mcp/authorize",
        "tokenUrl": ORIGIN + "/oauth/mcp/token",
        "registrationUrl": ORIGIN + "/oauth/mcp/register",
        "client": {"mode": "dcr"},
        "baseScopes": [SCOPE],
    }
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
        parser.add_argument("--openai-app-id", help="optional ChatGPT App ID (asdk_app_...) to bind via .app.json")
        args, revision, version, source, destination = prepare_release(parser, root)
        build(source, root, destination, revision, version, openai_app_id=args.openai_app_id)


if __name__ == "__main__":
    main()
