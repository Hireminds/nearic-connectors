#!/usr/bin/env python3
"""Build Nearic CLI and the independent portable skill from one Git commit."""

import argparse
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

from package_cli_wheel import fetch_station
from package_common import GO_VERSION, digest, output, prepare_release, write_archive, write_checksums


TARGETS = ("linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64")


def build_binaries(source, destination, version):
    for target in TARGETS:
        platform, architecture = target.split("-")
        binary = destination / ("nearic-" + target)
        env = dict(os.environ, CGO_ENABLED="0", GOTOOLCHAIN="local", GOENV="off",
                   GOFLAGS="", GOWORK="off", GOAMD64="v1", GOARM64="v8.0",
                   GOEXPERIMENT="", GOOS=platform, GOARCH=architecture)
        subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-mod=readonly",
                        "-ldflags", f"-s -w -X main.version={version}", "-o", binary,
                        "./cmd/nearic-runtime"], cwd=source, env=env, check=True)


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


def build_installer(source, root, destination, version):
    templates = source / "distribution/runtime"
    packages = build_cli(source, root, destination)
    installer = (templates / "install.sh.in").read_text().replace("@PACKAGES@", packages).replace("@VERSION@", version)
    (destination / "install.sh").write_text(installer, encoding="utf-8")
    (destination / "install-runtime.sh").write_text(installer, encoding="utf-8")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--skill-only", action="store_true", help="package just SKILL.md without Go or USB dependencies")
    with tempfile.TemporaryDirectory(prefix="nearic-runtime-") as temporary:
        root = Path(temporary)
        args, revision, version, source, destination = prepare_release(parser, root)
        skill = source / "skills/nearic"
        write_archive(destination / "nearic-skill.tar.gz", skill)
        shutil.copyfile(skill / "SKILL.md", destination / "SKILL.md")
        metadata = {"revision": revision, "version": version}
        if not args.skill_only:
            if output("go", "env", "GOVERSION", env=dict(os.environ, GOTOOLCHAIN="local")) != GO_VERSION:
                parser.error("package build requires " + GO_VERSION)
            build_binaries(source, destination, version)
            build_installer(source, root, destination, version)
            metadata.update(tag="runtime-v" + version, targets=list(TARGETS), go=GO_VERSION)
        write_checksums(destination, metadata)


if __name__ == "__main__":
    main()
