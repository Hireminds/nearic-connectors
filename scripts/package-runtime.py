#!/usr/bin/env python3
"""Build Nearic CLI, the unified marketplace plugin catalog, and the portable skill from one Git commit."""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

from package_cli_wheel import fetch_station
from package_common import (
    GO_VERSION,
    digest,
    output,
    prepare_release,
    write_archive,
    write_checksums,
    write_json,
    write_zip,
)


TARGETS = ("linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64")


def build_binaries(source, destination, version):
    checksums = {}
    for target in TARGETS:
        platform, architecture = target.split("-")
        binary = destination / ("nearic-" + target)
        env = dict(os.environ, CGO_ENABLED="0", GOTOOLCHAIN="local", GOENV="off",
                   GOFLAGS="", GOWORK="off", GOAMD64="v1", GOARM64="v8.0",
                   GOEXPERIMENT="", GOOS=platform, GOARCH=architecture)
        subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-mod=readonly",
                        "-ldflags", f"-s -w -X main.version={version}", "-o", binary,
                        "./cmd/nearic-runtime"], cwd=source, env=env, check=True)
        checksums[target] = digest(binary)
    return checksums


def stage_plugin(source, directory, client, version, launcher):
    shutil.copytree(source / "distribution/runtime" / client, directory)
    shutil.copytree(source / "distribution/runtime/skills/nearic", directory / "skills/nearic")
    shutil.copyfile(source / "LICENSE", directory / "LICENSE")
    # Claude Desktop rejects a top-level bin directory during marketplace sync.
    binary = directory / ("scripts" if client == "claude" else "bin") / "nearic"
    binary.parent.mkdir(exist_ok=True)
    binary.write_text(launcher, encoding="utf-8")
    binary.chmod(0o755)
    for filename in (".codex-plugin/plugin.json", ".claude-plugin/plugin.json",
                     "plugin.json", "package.json", "openclaw.plugin.json"):
        manifest = directory / filename
        if manifest.exists():
            data = json.loads(manifest.read_text(encoding="utf-8"))
            if filename == "openclaw.plugin.json" and "version" not in data:
                continue
            data["version"] = version
            write_json(manifest, data)


def build_cli(source, root, destination):
    bundle = root / "nearic-cli"
    package = bundle / "nearic_cli"
    fetch_station(source, package / "station")
    for name in ("__init__.py", "operator_cli.py", "station_entry.py"):
        shutil.copyfile(source / "nearic_cli" / name, package / name)
    shutil.copyfile(source / "LICENSE", bundle / "LICENSE")
    cases = []
    for target in TARGETS:
        shutil.copy2(destination / ("nearic-" + target), bundle / "nearic")
        archive = destination / f"nearic-cli-{target}.tar.gz"
        write_archive(archive, bundle)
        cases.append(f"        {target}) expected={digest(archive)} ;;")
    return "\n".join(cases)


def build_catalog(source, root, destination, revision, version, checksums):
    templates = source / "distribution/runtime"
    cases = "\n".join(f"        {target}) expected={value} ;;" for target, value in checksums.items())
    fetch = (templates / "fetch.sh.in").read_text(encoding="utf-8").replace("@CHECKSUMS@", cases).replace("@VERSION@", version)
    launcher = '#!/bin/sh\nset -eu\n' + fetch + '\nbinary=$(nearic_binary plugin)\nexec "$binary" "$@"\n'
    packages = build_cli(source, root, destination)
    installer = (templates / "install.sh.in").read_text(encoding="utf-8").replace("@PACKAGES@", packages).replace("@VERSION@", version)
    (destination / "install.sh").write_text(installer, encoding="utf-8")
    (destination / "install-runtime.sh").write_text(installer, encoding="utf-8")

    catalog = root / "nearic-catalog"
    write_json(catalog / ".agents/plugins/marketplace.json", {
        "name": "nearic",
        "plugins": [{
            "name": "nearic",
            "source": {"source": "local", "path": "./plugins/codex"},
            "policy": {"installation": "AVAILABLE", "authentication": "ON_USE"},
            "category": "Productivity",
        }],
    })
    write_json(catalog / ".claude-plugin/marketplace.json", {
        "name": "nearic",
        "owner": {"name": "Nearic"},
        "plugins": [{"name": "nearic", "source": "./plugins/claude", "version": version}],
    })
    for client in ("codex", "claude", "openclaw"):
        stage_plugin(source, catalog / "plugins" / client, client, version, launcher)
    shutil.copytree(source / "skills/nearic", catalog / "skills/nearic")
    shutil.copyfile(source / "LICENSE", catalog / "LICENSE")
    write_json(catalog / "VERSION.json", {
        "revision": revision,
        "version": version,
        "go": GO_VERSION,
        "binaries": checksums,
    })
    shutil.copyfile(destination / "install-runtime.sh", catalog / "install-runtime.sh")
    shutil.copyfile(destination / "install.sh", catalog / "install.sh")
    write_archive(destination / "nearic-catalog.tar.gz", catalog)
    write_zip(destination / "nearic-codex.zip", catalog / "plugins/codex")
    write_archive(destination / "nearic-claude.tar.gz", catalog / "plugins/claude")
    write_archive(destination / "nearic-skill.tar.gz", catalog / "skills/nearic")
    package = root / "package"
    shutil.copytree(catalog / "plugins/openclaw", package)
    gateway = destination / "nearic-openclaw.tgz"
    write_archive(gateway, package)
    template = (templates / "install-openclaw.sh.in").read_text(encoding="utf-8")
    installer_oc = (
        template
        .replace("@REPOSITORY@", "nearic-connectors")
        .replace("@VERSION@", version)
        .replace("@SHA256@", digest(gateway))
    )
    (destination / "install-openclaw.sh").write_text(installer_oc, encoding="utf-8")
    shutil.copyfile(source / "skills/nearic/SKILL.md", destination / "SKILL.md")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--skill-only", action="store_true", help="package just SKILL.md without Go or USB dependencies")
    with tempfile.TemporaryDirectory(prefix="nearic-runtime-") as temporary:
        root = Path(temporary)
        args, revision, version, source, destination = prepare_release(parser, root)
        metadata = {"revision": revision, "version": version}
        if args.skill_only:
            skill = source / "skills/nearic"
            write_archive(destination / "nearic-skill.tar.gz", skill)
            shutil.copyfile(skill / "SKILL.md", destination / "SKILL.md")
        else:
            if output("go", "env", "GOVERSION", env=dict(os.environ, GOTOOLCHAIN="local")) != GO_VERSION:
                parser.error("package build requires " + GO_VERSION)
            checksums = build_binaries(source, destination, version)
            build_catalog(source, root, destination, revision, version, checksums)
            metadata.update(tag="runtime-v" + version, targets=list(TARGETS), go=GO_VERSION)
        write_checksums(destination, metadata)


if __name__ == "__main__":
    main()
