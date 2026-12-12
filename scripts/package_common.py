"""Deterministic archive and build helpers shared by both distributions."""

import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tarfile
import zipfile


GO_VERSION = "go1.27.4"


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


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def write_json(path, document):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(document, indent=2) + "\n", encoding="utf-8")


def write_zip(path, root):
    with zipfile.ZipFile(path, "w") as archive:
        for file in sorted(root.rglob("*")):
            if file.is_file():
                info = zipfile.ZipInfo(file.relative_to(root).as_posix())
                info.create_system = 3
                info.external_attr = (0o100755 if os.access(file, os.X_OK) else 0o100644) << 16
                archive.writestr(info, file.read_bytes(), compress_type=zipfile.ZIP_DEFLATED)


def prepare_release(parser, root):
    parser.add_argument("--revision", default="HEAD")
    parser.add_argument("--version", help="release SemVer, defaults to a preview tied to the commit")
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    repo = Path(__file__).resolve().parents[1]
    revision = output("git", "rev-parse", "--verify", "--end-of-options", args.revision + "^{commit}", cwd=repo)
    version = args.version or "0.5.1-preview.g" + revision[:12]
    if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*)?", version):
        parser.error("expected a release version such as 0.5.0 or 0.5.0-rc.1")
    destination = args.out.resolve()
    destination.mkdir(parents=True, exist_ok=True)
    if any(destination.iterdir()):
        parser.error("--out must be empty")
    source = root / "source"
    archive = subprocess.check_output(["git", "archive", revision], cwd=repo)
    with tarfile.open(fileobj=io.BytesIO(archive)) as tar:
        tar.extractall(source, filter="data")
    return args, revision, version, source, destination


def write_checksums(destination, metadata):
    assets = {file.name: digest(file) for file in sorted(destination.iterdir())}
    write_json(destination / "release.json", {**metadata, "sha256": assets})
    assets["release.json"] = digest(destination / "release.json")
    (destination / "SHA256SUMS").write_text("".join(f"{value}  {name}\n" for name, value in assets.items()))
