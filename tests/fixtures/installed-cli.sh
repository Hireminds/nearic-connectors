#!/bin/sh
# Verify the actual wheel installed as a user tool on the current runner.
set -eu

wheel=$(python3 -c 'from pathlib import Path; import sys; print(Path(sys.argv[1]).resolve(strict=True))' "$1")
repository=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
workspace=$(mktemp -d)
trap 'rm -rf "$workspace"' EXIT
export UV_TOOL_DIR="$workspace/tools" UV_TOOL_BIN_DIR="$workspace/bin"
export PATH="$UV_TOOL_BIN_DIR:$PATH"
uv tool install --python "${NEARIC_TEST_PYTHON:-$(command -v python3)}" "$wheel"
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
nearic operator reset --help
nearic operator label --help
nearic codex --help
# A profile absent on this host cannot authorize a BOX, even with a chat address.
export NEARIC_INSTALL="$workspace/unconfigured"
unset NEARIC_MCP_NAMESPACE NEARIC_MCP_SESSION
"$uv_python" - "$repository/distribution/legacy/skills/nearic/SKILL.md" "$repository/distribution/station-source.json" <<'PY'
from contextlib import closing, redirect_stderr, redirect_stdout
import hashlib
from io import BytesIO, StringIO
import json
import os
from pathlib import Path
from runpy import run_path
import sqlite3
import subprocess
import sys
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest.mock import patch
from urllib.error import HTTPError
import zipfile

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
assert execute.call_args.args[1][1:] == ["-I", "-m", "nearic_cli.station_entry", "prepare"]

station_path = root / "station/scripts/nearic-station.py"
with patch("nearic_cli.cli.os.execve") as execute:
    main(["operator", "reset"])
assert execute.call_args.args[1][1:] == ["-I", "-m", "nearic_cli.station_entry", "reset"]
subprocess.run(
    [sys.executable, "-I", str(station_path), "reset", "--help"],
    env={**os.environ, "NEARIC_UNIFIED_CLI": "1"},
    check=True,
)
no_credentials = {key: val for key, val in os.environ.items() if key != "NEARIC_STATION_ORIGIN"}
no_credentials["PYTHON_KEYRING_BACKEND"] = "keyring.backends.null.Keyring"
for settings in ({}, {"NEARIC_STATION_ORIGIN": "https://stand.invalid"}):
    for action in ("prepare", "reset"):
        refused = subprocess.run(["nearic", "operator", action], env=no_credentials | settings,
                                 capture_output=True, text=True, timeout=10)
        assert refused.returncode != 0 and "Сначала выполните nearic operator login." in refused.stderr
        assert "с HTTPS-адресом" not in refused.stderr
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

pilot_origin = "https://nearic.ru"
old_origin = "https://old-pilot.invalid"
stand_origin = "https://stand.invalid"
fixture_token = "A" * 43
profile_key = ("nearic-station-profile", "origin")

def run_station(arguments, settings, **fixture):
    env = {key: val for key, val in os.environ.items() if key != "NEARIC_STATION_ORIGIN"}
    with patch.dict(os.environ, env | settings, clear=True), patch("nearic_cli.cli.os.execve") as execute:
        main(["operator", *arguments])
    _, command, env = execute.call_args.args
    with (
        patch.dict(station["main"].__globals__, fixture),
        patch.dict(os.environ, env, clear=True),
        patch.object(sys, "argv", [str(station_path), *command[4:]]),
        patch.object(os, "umask"),
    ):
        station["main"]()

def check_operator_login(options, settings, target, saved=None, *, denied=False):
    state = {} if saved is None else {profile_key: saved, ("nearic-station", saved): "v2:old-fixture"}
    previous = state.copy()
    requests = []

    def session(path):
        requests.append(path)
        assert state == previous, "Write credentials only after the session is authorized"
        if denied:
            raise HTTPError(target + path, 401, "denied", {}, None)
        return {"operatorName": "Оператор проверки"}

    def service(origin, token):
        assert (origin, token) == (target, fixture_token)
        return SimpleNamespace(request=session)

    stdin_login = "--credential-stdin" in options
    stdin = StringIO(json.dumps({"stationToken": fixture_token}) if stdin_login else "")
    login_output = StringIO()
    with (
        patch.object(stdin, "isatty", return_value=not stdin_login),
        patch.object(sys, "stdin", stdin),
        patch("builtins.input", side_effect=AssertionError("Unexpected address prompt")),
        patch("getpass.getpass", return_value=fixture_token) as token_prompt,
        patch("keyring.get_password", side_effect=lambda *key: state.get(key)) as read,
        patch("keyring.set_password", side_effect=lambda scope, key, value: state.update({(scope, key): value})),
        redirect_stderr(StringIO()),
        redirect_stdout(login_output),
    ):
        try:
            run_station(["login", *options], settings, Service=service)
        except SystemExit as error:
            assert denied and error.code == 1
        else:
            assert not denied and "выполните nearic operator prepare." in login_output.getvalue()
        read.assert_not_called()
        if stdin_login:
            token_prompt.assert_not_called()
        else:
            token_prompt.assert_called_once_with("Служебный токен Nearic: ")
    if denied:
        assert requests == ["/station/v2/session", "/station/v1/session"]
        assert state == previous
    else:
        assert requests == ["/station/v2/session"]
        assert state == previous | {profile_key: target, ("nearic-station", target): "v2:" + fixture_token}
    return state

check_operator_login([], {}, pilot_origin)
check_operator_login([], {}, pilot_origin, old_origin)
check_operator_login([], {}, pilot_origin, old_origin, denied=True)
check_operator_login([], {"NEARIC_STATION_ORIGIN": stand_origin}, stand_origin, old_origin)
operator_state = check_operator_login([stand_origin, "--credential-stdin"],
                                      {"NEARIC_STATION_ORIGIN": old_origin}, stand_origin, old_origin)

operation = "A" * 22

def station_label(path):
    assert path == f"{station['PERSONAL_API']}/{operation}/label"
    return {"operationId": operation, "deviceId": operation}

def label_service(origin, token, *, api):
    assert (origin, token) == (stand_origin, fixture_token)
    assert api == station["PERSONAL_API"]
    return SimpleNamespace(api=api, request=station_label)

with patch("keyring.get_password", side_effect=lambda *key: operator_state.get(key)):
    run_station(["label", operation], {}, Service=label_service, print_label=lambda reply, pdf: None)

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
        marker = station["AUTO_STATION"]
        image.write_bytes((b"\xe9" + marker.encode("ascii") + b"\0").ljust(4096, b"\0"))

        def signature_command(*args):
            subprocess.run([sys.executable, "-m", espsecure.__name__, *args],
                           env={**os.environ, "PATH": str(work)}, check=True)

        signature_command("generate_signing_key", "--version", "2", key)
        public_key = serialization.load_pem_private_key(key.read_bytes(), password=None).public_key()
        public.write_bytes(public_key.public_bytes(
            serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo,
        ))
        signature_command("sign_data", "--version", "2", "--keyfile", key, "--output", signed, image)

        app = signed.read_bytes()
        digest = hashlib.sha256(app).hexdigest()
        firmware_version = "1.0.0"
        layout = station["LAYOUT"]
        archive = BytesIO()
        with zipfile.ZipFile(archive, "w") as bundle:
            bundle.writestr("bootloader.bin", b"bootloader fixture")
            bundle.writestr("partition-table.bin", b"partition table fixture")
            bundle.writestr("ota-data.bin", b"\xff" * 0x2000)
            bundle.writestr("nearic.bin", app)
            bundle.writestr("ota.json", json.dumps({
                "sha256": digest, "size": len(app), "version": firmware_version,
            }))
            flash_args = ["--flash_mode", "dio", "--flash_size", "16MB", "--flash_freq", "80m"]
            for name, (address, _) in layout.items():
                flash_args.extend((hex(address), name))
            bundle.writestr("flash_args", " ".join(flash_args))

        # The package verifies the real v2 signature, then reuses the live image
        # and finishes the same operation on a station with an empty journal.
        data = archive.getvalue()
        hardware = "001122334455"
        encode = station["b64"]
        operation, device, challenge = (encode(bytes([i]) * 16) for i in range(1, 4))
        api = station["PERSONAL_API"]
        operation_path = f"{api}/{operation}"
        done = {"status": "ready", "operationId": operation, "deviceId": device}
        responses = {
            api: {
                **done, "status": "reserved",
                "hardwareId": {"kind": "esp32-base-mac", "value": hardware},
                "release": {
                    "version": firmware_version, "appSha256": digest, "appSize": len(app),
                    "bundle": {
                        "path": operation_path + "/bundle",
                        "sha256": hashlib.sha256(data).hexdigest(), "size": len(data),
                    },
                },
            },
            operation_path + "/bundle": data,
            operation_path + "/challenge": {"challengeId": challenge, "challenge": encode(bytes(32))},
            operation_path + "/complete": done,
        }
        service = SimpleNamespace(
            origin="https://nearic.invalid", api=api,
            request=lambda path, *args, **kwargs: responses[path],
        )

        def usb_reply(port, frame, prefix, *args, **kwargs):
            if frame == marker:
                return [marker, hardware, firmware_version]
            if frame == f"{marker} {len(app)}":
                return [*prefix, "0x20000", digest]
            assert frame.split()[1:6] == [hardware, firmware_version, device, operation, challenge]
            return [*prefix, encode(bytes(91)), "fixture-proof"]

        prepare = station["prepare"]
        with (
            patch.dict(os.environ, {"PATH": str(work)}),
            patch.dict(prepare.__globals__, {"usb_reply": usb_reply}),
            patch("esptool.detect_chip", side_effect=AssertionError("The original image is running")),
            patch("esptool.main", side_effect=AssertionError("Resume must not write again")),
            closing(sqlite3.connect(":memory:")) as db,
        ):
            assert prepare(service, box.device, public, db) == done

    assert (root / "marketplace/.agents/plugins/marketplace.json").is_file()
    assert (root / "marketplace/plugins/nearic/skills/nearic/SKILL.md").read_bytes() == skill
    server = json.loads((root / "marketplace/plugins/nearic/.mcp.json").read_text())["mcpServers"]["nearic"]
    assert metadata["desktopMode"] == "mcp-oauth-ping" and server["type"] == "streamable-http"
    assert server["url"] == "https://nearic.ru/connector/mcp"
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

"$uv_python" -I "$repository/tests/fixtures/installed-station-tls.py" "$UV_TOOL_BIN_DIR/nearic"

if [ "$(uname -s)" = Linux ]; then
    "$uv_python" "$repository/tests/fixtures/installed-owner.py"
elif [ "$#" -eq 2 ]; then
    python3 -B "$repository/tests/fixtures/desktop-app-server.py" "$(dirname -- "$wheel")" \
        --codex "$2" --installed-nearic "$UV_TOOL_BIN_DIR/nearic"
fi

if [ -n "${NEARIC_RUNTIME_ASSETS:-}" ]; then
    python3 -B "$repository/tests/fixtures/runtime-package.py" "$NEARIC_RUNTIME_ASSETS" \
        --operator "$UV_TOOL_BIN_DIR/nearic"
fi

uv tool uninstall nearic
test ! -e "$UV_TOOL_BIN_DIR/nearic"
