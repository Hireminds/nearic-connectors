"""Assemble the installable CLI from the checked connector and station sources."""

import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
from urllib.request import urlopen


# The Mac wheels contain Python and Marketplace data. Native dependencies
# are resolved for the target OS when the wheel is installed.
PLATFORMS = {
    ("linux", "amd64"): "linux_x86_64",
    ("darwin", "arm64"): "macosx_14_0_arm64",
    ("darwin", "amd64"): "macosx_14_0_x86_64",
}
STATION_FILES = (
    "scripts/nearic-station.py",
    "scripts/station-requirements.txt",
    "release/pilot-signing.pub",
)


def fetch_station(source, station):
    lock = json.loads((source / "distribution/station-source.json").read_text())
    revision = lock["revision"]
    if not re.fullmatch("[0-9a-f]{40}", revision):
        raise ValueError("Expected a full firmware revision in station-source.json")
    for name in STATION_FILES:
        url = f"https://raw.githubusercontent.com/Hireminds/nearic/{revision}/{name}"
        with urlopen(url, timeout=30) as response:
            data = response.read()
        if hashlib.sha256(data).hexdigest() != lock["sha256"][name]:
            raise ValueError(f"Unexpected content of firmware {revision}/{name}")
        path = station / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(data)
    return revision


def build_wheel(source, stage, destination, station, tag, version, epoch):
    wheel_root = stage.parent / ("wheel-" + tag)
    package = wheel_root / "nearic_cli"
    shutil.copytree(source / "nearic_cli", package)
    shutil.copytree(station, package / "station")
    share = wheel_root / f"nearic-{version}.data/data/share/nearic/skills"
    shutil.copytree(stage / "skills/nearic", share / "nearic")
    shutil.copyfile(stage / "VERSION.json", package / "VERSION.json")
    if (stage / "plugins").is_dir():
        marketplace = package / "marketplace"
        for directory in (".agents", "plugins"):
            shutil.copytree(stage / directory, marketplace / directory)
    else:
        (package / "bin").mkdir()
        shutil.copy2(stage / "nearic", package / "bin/nearic-connector")

    info = wheel_root / f"nearic-{version}.dist-info"
    info.mkdir()
    requirements = (station / "scripts/station-requirements.txt").read_text().splitlines()
    requirements.append("truststore==0.10.5; sys_platform == 'darwin'")
    metadata = [
        "Metadata-Version: 2.1",
        "Name: nearic",
        f"Version: {version}",
        "Summary: Nearic USB preparation and Codex connector",
        "Requires-Python: >=3.11",
        *(f"Requires-Dist: {requirement}" for requirement in requirements if requirement.strip()),
    ]
    (info / "METADATA").write_text("\n".join(metadata) + "\n")
    (info / "WHEEL").write_text(
        f"Wheel-Version: 1.0\nGenerator: nearic\nRoot-Is-Purelib: false\nTag: py3-none-{tag}\n"
    )
    (info / "entry_points.txt").write_text("[console_scripts]\nnearic = nearic_cli.cli:main\n")
    shutil.copyfile(source / "LICENSE", info / "LICENSE")
    # wheel pack writes RECORD and preserves executable modes. Normalize local umasks.
    for file in wheel_root.rglob("*"):
        if file.is_file():
            file.chmod(0o755 if file.stat().st_mode & 0o111 else 0o644)
    subprocess.run(
        [sys.executable, "-m", "wheel", "pack", str(wheel_root), "--dest-dir", str(destination)],
        env={**os.environ, "SOURCE_DATE_EPOCH": epoch},
        check=True,
    )
    return destination / f"nearic-{version}-py3-none-{tag}.whl"
