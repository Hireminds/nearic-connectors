#!/usr/bin/env python3
"""Build release assets and the ready-to-tag plugin catalog from one Git commit."""

import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tempfile
import zipfile

from package_cli_wheel import fetch_station
from package_common import GO_VERSION, output, write_archive


TARGETS = ("linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64")


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def write_json(path, document):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(document, indent=2) + "\n", encoding="utf-8")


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


def write_zip(path, root):
    with zipfile.ZipFile(path, "w") as archive:
        for file in sorted(root.rglob("*")):
            if file.is_file():
                info = zipfile.ZipInfo(file.relative_to(root).as_posix())
                info.create_system = 3
                info.external_attr = (0o100755 if os.access(file, os.X_OK) else 0o100644) << 16
                archive.writestr(info, file.read_bytes(), compress_type=zipfile.ZIP_DEFLATED)


def stage_plugin(source, directory, client, version, launcher):
    shutil.copytree(source / "distribution/runtime" / client, directory)
    shutil.copytree(source / "skills/nearic", directory / "skills/nearic")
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
            data = json.loads(manifest.read_text())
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
    fetch = (templates / "fetch.sh.in").read_text().replace("@CHECKSUMS@", cases).replace("@VERSION@", version)
    launcher = '#!/bin/sh\nset -eu\n' + fetch + '\nbinary=$(nearic_binary plugin)\nexec "$binary" "$@"\n'
    packages = build_cli(source, root, destination)
    installer = (templates / "install.sh.in").read_text().replace("@PACKAGES@", packages).replace("@VERSION@", version)
    (destination / "install.sh").write_text(installer, encoding="utf-8")
    (destination / "install-runtime.sh").write_text(installer, encoding="utf-8")

    catalog = root / "nearic-catalog"
    write_json(catalog / ".agents/plugins/marketplace.json", {
        "name": "nearic", "plugins": [{
            "name": "nearic", "source": {"source": "local", "path": "./plugins/codex"},
            "policy": {"installation": "AVAILABLE", "authentication": "ON_USE"},
            "category": "Productivity",
        }],
    })
    write_json(catalog / ".claude-plugin/marketplace.json", {
        "name": "nearic", "owner": {"name": "Nearic"},
        "plugins": [{"name": "nearic", "source": "./plugins/claude", "version": version}],
    })
    for client in ("codex", "claude", "openclaw"):
        stage_plugin(source, catalog / "plugins" / client, client, version, launcher)
    shutil.copytree(source / "skills/nearic", catalog / "skills/nearic")
    shutil.copyfile(source / "LICENSE", catalog / "LICENSE")
    write_json(catalog / "VERSION.json", {"revision": revision, "version": version,
                                         "go": GO_VERSION, "binaries": checksums})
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
    template = (templates / "install-openclaw.sh.in").read_text()
    installer = template.replace("@VERSION@", version).replace("@SHA256@", digest(gateway))
    (destination / "install-openclaw.sh").write_text(installer, encoding="utf-8")
    shutil.copyfile(source / "skills/nearic/SKILL.md", destination / "SKILL.md")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--revision", default="HEAD")
    parser.add_argument("--version", help="release SemVer, defaults to a preview tied to the commit")
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    repo = Path(__file__).resolve().parents[1]
    revision = output("git", "rev-parse", "--verify", "--end-of-options", args.revision + "^{commit}", cwd=repo)
    version = args.version or "0.4.1-preview.g" + revision[:12]
    if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*)?", version):
        parser.error("expected a release version such as 0.2.0 or 0.2.0-rc.1")
    if output("go", "env", "GOVERSION", env=dict(os.environ, GOTOOLCHAIN="local")) != GO_VERSION:
        parser.error("package build requires " + GO_VERSION)
    destination = args.out.resolve()
    destination.mkdir(parents=True, exist_ok=True)
    if any(destination.iterdir()):
        parser.error("--out must be empty")
    with tempfile.TemporaryDirectory(prefix="nearic-runtime-") as temporary:
        root = Path(temporary)
        source = root / "source"
        archive = subprocess.check_output(["git", "archive", revision], cwd=repo)
        with tarfile.open(fileobj=io.BytesIO(archive)) as tar:
            tar.extractall(source, filter="data")
        checksums = build_binaries(source, destination, version)
        build_catalog(source, root, destination, revision, version, checksums)
    assets = {file.name: digest(file) for file in sorted(destination.iterdir())}
    write_json(destination / "release.json", {
        "revision": revision, "version": version, "tag": "runtime-v" + version,
        "targets": list(TARGETS), "sha256": assets,
    })
    assets["release.json"] = digest(destination / "release.json")
    (destination / "SHA256SUMS").write_text("".join(f"{value}  {name}\n" for name, value in assets.items()))


if __name__ == "__main__":
    main()
