#!/bin/sh
# Verify the actual wheel installed as a user tool on the current runner.
set -eu

wheel=$(python3 -c 'from pathlib import Path; import sys; print(Path(sys.argv[1]).resolve(strict=True))' "$1")
workspace=$(mktemp -d)
export UV_TOOL_DIR="$workspace/tools" UV_TOOL_BIN_DIR="$workspace/bin"
export PATH="$UV_TOOL_BIN_DIR:$PATH"
uv tool install --python "$(command -v python3)" "$wheel"
uv_python="$UV_TOOL_DIR/nearic/bin/python"
expected=$("$uv_python" -c 'from importlib.metadata import version; print(version("nearic"))')
mkdir "$workspace/elsewhere"
for directory in "$workspace" "$workspace/elsewhere"; do
    (cd "$directory" && test "$(sh -c 'nearic --version')" = "$expected" && sh -c 'nearic --help')
done

(cd "$workspace" && nearic prepare --help && nearic operator login --help && nearic codex --help)
"$uv_python" - <<'PY'
import json
from pathlib import Path
import subprocess

import esptool, keyring, reportlab
import nearic_cli

root = Path(nearic_cli.__file__).resolve().parent
metadata = json.loads((root / "VERSION.json").read_text())
assert (root / "station/release/pilot-signing.pub").is_file()
assert (root / "station/scripts/nearic-station.py").is_file()
if metadata["os"] == "darwin":
    binary = root / "marketplace/plugins/nearic/bin/nearic"
    assert (root / "marketplace/.agents/plugins/marketplace.json").is_file()
else:
    binary = root / "bin/nearic-connector"
assert subprocess.check_output([binary, "--version"], text=True).strip() == metadata["version"]
PY

uv tool uninstall nearic
test ! -e "$UV_TOOL_BIN_DIR/nearic"
