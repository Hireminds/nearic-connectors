"""Deterministic archive and build helpers shared by both distributions."""

import gzip
import subprocess
import tarfile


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
