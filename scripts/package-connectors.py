#!/usr/bin/env python3
"""Build the installable CLI and pilot connector archives from a Git revision."""

import argparse
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile

from package_cli_wheel import PLATFORMS, build_wheel, fetch_station


GO_VERSION = "go1.27.4"
CODEX_SSH_VERSION = "0.162.0"
PLUGIN_VERSION = "0.1.0"


def output(*command, **options):
    return subprocess.check_output(command, text=True, **options).strip()


def write_archive(path, root):
    with path.open("wb") as compressed:
        with gzip.GzipFile(filename="", fileobj=compressed, mode="wb", mtime=0) as stream:
            with tarfile.open(fileobj=stream, mode="w", format=tarfile.USTAR_FORMAT) as tar:
                for item in sorted(root.rglob("*")):
                    if not item.is_file():
                        continue
                    info = tarfile.TarInfo(str(item.relative_to(root.parent)))
                    info.mode = 0o755 if item.stat().st_mode & 0o111 else 0o644
                    info.size = item.stat().st_size
                    with item.open("rb") as payload:
                        tar.addfile(info, payload)


def build(root, source, destination, revision, platform, architecture, env, station_revision, wheel_version):
    version = f"{PLUGIN_VERSION}-preview.{revision[:12]}"
    name = f"nearic-{version}-{platform}-{architecture}"
    stage = root / name
    stage.mkdir()
    shutil.copytree(source / "skills/nearic", stage / "skills/nearic")
    binary = stage / "nearic"
    if platform == "darwin":
        shutil.copytree(source / "distribution/codex", stage, dirs_exist_ok=True)
        shutil.copytree(stage / "skills/nearic", stage / "plugins/nearic/skills/nearic")
        manifest = stage / "plugins/nearic/.codex-plugin/plugin.json"
        data = json.loads(manifest.read_text(encoding="utf-8"))
        data["version"] = version
        manifest.write_text(json.dumps(data, indent=2) + "\n", encoding="utf-8")
        binary = stage / "plugins/nearic/bin/nearic"
        binary.parent.mkdir()
    subprocess.run(
        ["go", "build", "-trimpath", "-buildvcs=false", "-ldflags", f"-X main.version={version}",
         "-o", str(binary), "./cmd/nearic"],
        cwd=source, env={**env, "GOOS": platform, "GOARCH": architecture}, check=True,
    )
    for path in ("LICENSE", "distribution/INSTALL.md"):
        shutil.copyfile(source / path, stage / Path(path).name)
    (stage / "VERSION.json").write_text(json.dumps({
        "version": version, "revision": revision, "go": GO_VERSION, "os": platform,
        "arch": architecture, "codexSsh": CODEX_SSH_VERSION if platform == "linux" else None,
        "desktopMode": "diagnostic" if platform == "darwin" else None,
        "wheelVersion": wheel_version, "stationRevision": station_revision,
    }, indent=2) + "\n", encoding="utf-8")
    archive = destination / (name + ".tar.gz")
    write_archive(archive, stage)
    return stage, archive


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--revision", default="HEAD")
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    repository = Path(__file__).resolve().parents[1]
    revision = output("git", "rev-parse", "--verify", "--end-of-options", args.revision + "^{commit}", cwd=repository)
    env = {**os.environ, "CGO_ENABLED": "0", "GOTOOLCHAIN": "local", "GOENV": "off", "GOFLAGS": "",
           "GOWORK": "off", "GOAMD64": "v1", "GOARM64": "v8.0", "GOEXPERIMENT": ""}
    if output("go", "env", "GOVERSION", env=env) != GO_VERSION:
        parser.error("package build requires " + GO_VERSION)
    epoch = output("git", "show", "-s", "--format=%ct", revision, cwd=repository)
    wheel_version = f"{PLUGIN_VERSION}.dev{epoch}+g{revision[:12]}"
    source_tar = subprocess.check_output(["git", "archive", revision], cwd=repository)
    destination = args.out.resolve()
    destination.mkdir(parents=True, exist_ok=True)
    if any(destination.iterdir()):
        parser.error("--out must be an empty directory")
    with tempfile.TemporaryDirectory(prefix="nearic-packages-") as temporary:
        root = Path(temporary)
        source = root / "source"
        source.mkdir()
        with tarfile.open(fileobj=io.BytesIO(source_tar)) as tar:
            tar.extractall(source, filter="data")
        station = root / "station"
        station_revision = fetch_station(source, station)
        artifacts = []
        for (platform, arch), tag in PLATFORMS.items():
            stage, archive = build(
                root, source, destination, revision, platform, arch, env, station_revision, wheel_version
            )
            artifacts.append(archive)
            artifacts.append(build_wheel(source, stage, destination, station, tag, wheel_version, epoch))
    with (destination / "SHA256SUMS").open("w", encoding="utf-8") as checksums:
        for archive in sorted(artifacts):
            with archive.open("rb") as file:
                digest = hashlib.file_digest(file, "sha256").hexdigest()
            checksums.write(f"{digest}  {archive.name}\n")


if __name__ == "__main__":
    main()
