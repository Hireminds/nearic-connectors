#!/bin/sh
# Verify the actual wheel installed as a user tool on the current runner.
set -eu

wheel=$(python3 -c 'from pathlib import Path; import sys; print(Path(sys.argv[1]).resolve(strict=True))' "$1")
repository=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
workspace=$(mktemp -d)
trap 'rm -rf "$workspace"' EXIT
export UV_TOOL_DIR="$workspace/tools" UV_TOOL_BIN_DIR="$workspace/bin"
export PATH="$UV_TOOL_BIN_DIR:$PATH"
uv tool install --python "$(command -v python3)" "$wheel"
uv_python="$UV_TOOL_DIR/nearic/bin/python"
expected=$("$uv_python" -c 'from importlib.metadata import version; print(version("nearic"))')
mkdir "$workspace/elsewhere"
for directory in "$workspace" "$workspace/elsewhere"; do
    (cd "$directory" && test "$(sh -c 'nearic --version')" = "$expected" && sh -c 'nearic --help')
done

cd "$workspace"
nearic init --help
nearic ping --help
nearic mcp --help
nearic login --help
nearic operator login --help
nearic operator prepare --help
nearic operator label --help
nearic codex --help
# A profile absent on this host cannot authorize a BOX, even with a chat address.
export NEARIC_INSTALL="$workspace/unconfigured"
unset NEARIC_MCP_NAMESPACE NEARIC_MCP_SESSION
"$uv_python" - "$repository/skills/nearic/SKILL.md" "$repository/distribution/station-source.json" <<'PY'
from contextlib import redirect_stdout
import hashlib
from io import StringIO
import json
import os
from pathlib import Path
from runpy import run_path
import subprocess
import sys
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest.mock import patch

import esptool, keyring, reportlab
import nearic_cli
from nearic_cli.cli import main

root = Path(nearic_cli.__file__).resolve().parent
skill = Path(sys.argv[1]).read_bytes()
assert (Path(sys.prefix) / "share/nearic/skills/nearic/SKILL.md").read_bytes() == skill
metadata = json.loads((root / "VERSION.json").read_text())
station_lock = json.loads(Path(sys.argv[2]).read_text())
assert metadata["stationRevision"] == station_lock["revision"]
for name, checksum in station_lock["sha256"].items():
    assert hashlib.sha256((root / "station" / name).read_bytes()).hexdigest() == checksum

# Verify the default invocation and the USB selection without touching devices.
with patch("nearic_cli.cli.os.execve") as execute:
    main(["operator", "prepare"])
assert execute.call_args.args[1][3:] == ["prepare"]

station_path = root / "station/scripts/nearic-station.py"
station = run_path(str(station_path))
station_port = station["station_port"]
box = SimpleNamespace(device="/dev/cu.usbmodem-fixture", vid=0x303A, pid=0x1001)
unrelated = SimpleNamespace(device="/dev/cu.usbserial-fixture", vid=0x0403, pid=0x6001)
with patch("serial.tools.list_ports.comports", return_value=[unrelated, box]):
    assert station_port(None) == box.device
for ports in ([unrelated], [box, box]):
    with patch("serial.tools.list_ports.comports", return_value=ports):
        try:
            station_port(None)
        except ValueError as exc:
            assert "--port" in str(exc)
        else:
            raise AssertionError("USB auto-selection requires exactly one matching port")
        assert station_port(box.device) == box.device

login_output = StringIO()
credential_fixture = json.dumps({"stationToken": "A" * 43})
login_arguments = [str(station_path), "login", "https://nearic.invalid", "--credential-stdin"]
session_fixture = SimpleNamespace(request=lambda path: {"operatorName": "Оператор проверки"})
with (
    patch.dict(station["main"].__globals__, {"Service": lambda *_: session_fixture}),
    patch.dict(os.environ, {"NEARIC_UNIFIED_CLI": "1"}),
    patch.object(sys, "argv", login_arguments),
    patch.object(sys, "stdin", StringIO(credential_fixture)),
    patch.object(os, "umask"),
    patch("keyring.set_password"),
    redirect_stdout(login_output),
):
    station["main"]()
assert "выполните nearic operator prepare." in login_output.getvalue()

if metadata["os"] == "darwin":
    import espsecure
    import keyring.backends.macOS
    import serial
    from cryptography.hazmat.primitives import serialization

    # Require the same Python verification path as the station. This synthetic
    # input never reaches esptool's USB interface or the system OpenSSL CLI.
    with TemporaryDirectory() as temp:
        work = Path(temp)
        key = work / "test-private.pem"
        public = work / "test-public.pem"
        image = work / "test-image.bin"
        signed = work / "signed-image.bin"
        image.write_bytes(b"\xe9" + b"\x00" * 4095)

        def signature_command(*args):
            subprocess.run([sys.executable, "-m", espsecure.__name__, *args],
                           env={**os.environ, "PATH": str(work)}, check=True)

        signature_command("generate_signing_key", "--version", "2", key)
        public_key = serialization.load_pem_private_key(key.read_bytes(), password=None).public_key()
        public.write_bytes(public_key.public_bytes(
            serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo,
        ))
        signature_command("sign_data", "--version", "2", "--keyfile", key, "--output", signed, image)
        signature_command("verify_signature", "--version", "2", "--keyfile", public, signed)

    assert (root / "marketplace/.agents/plugins/marketplace.json").is_file()
    assert (root / "marketplace/plugins/nearic/skills/nearic/SKILL.md").read_bytes() == skill
    server = json.loads((root / "marketplace/plugins/nearic/.mcp.json").read_text())["mcpServers"]["nearic"]
    assert metadata["desktopMode"] == "mcp-oauth-ping" and server["type"] == "streamable-http"
    assert server["url"] == "https://nearic.sabotovich.pro/connector/mcp"
    assert server["scopes"] == ["nearic:channel:ping"]
    assert set(server["enabled_tools"]) == {"nearic_use", "nearic_status"}
else:
    binary = root / "bin/nearic-connector"
    assert subprocess.check_output([binary, "--version"], text=True).strip() == metadata["version"]
    hooks = json.loads(subprocess.check_output(["nearic", "claude", "setup"], text=True))["hooks"]
    hook = hooks["PostToolUse"][0]["hooks"][0]
    assert hook["command"] == str(binary)
    assert hook["args"] == ["claude-post-tool", str(Path.cwd() / "unconfigured")]
    requests = [
        {"id": 1, "method": "tools/list"},
        {"id": 2, "method": "tools/call", "params": {"name": "nearic_use", "arguments": {}}},
    ]
    wire = "".join(json.dumps({"jsonrpc": "2.0", **req}) + "\n" for req in requests)
    mcp = subprocess.run(["nearic", "mcp"], input=wire, capture_output=True, text=True,
                         check=True, timeout=10)
    listing, denial = [json.loads(line)["result"] for line in mcp.stdout.splitlines()]
    assert {tool["name"] for tool in listing["tools"]} == {"nearic_use", "nearic_status"}
    assert denial["isError"] and json.loads(denial["content"][0]["text"])["outcome"] == "context_unverified"
for action in ("init", "ping"):
    result = subprocess.run(["nearic", action], capture_output=True, text=True)
    if metadata["os"] == "darwin":
        assert result.returncode != 0 and "context_unverified" in result.stderr
    else:
        # A successful Bash tool exit lets the host run its authoritative PostToolUse hook.
        # Its preliminary receipt alone cannot authorize a request.
        result.check_returncode()
        receipt = json.loads(result.stdout)
        assert receipt["outcome"] == "context_unverified" and receipt["operation"] == action
        assert "channelId" not in receipt
PY

if [ "$(uname -s)" = Linux ]; then
    "$uv_python" "$repository/tests/fixtures/installed-owner.py"
elif [ "$#" -eq 2 ]; then
    python3 -B "$repository/tests/fixtures/desktop-app-server.py" "$(dirname -- "$wheel")" \
        --codex "$2" --installed-nearic "$UV_TOOL_BIN_DIR/nearic"
fi

uv tool uninstall nearic
test ! -e "$UV_TOOL_BIN_DIR/nearic"
