"""A local-only fixture for macOS parent and responsible launch constraints."""
import argparse
import ctypes
from importlib.util import module_from_spec, spec_from_file_location
import hashlib
import json
import os
from pathlib import Path
import plistlib
import shutil
import subprocess
import tempfile
import threading


TEAM = "2DC432GLL2"


def actual_codex(root_pid, app):
    # The app bundle includes a launcher script. Ask Darwin which Mach-O
    # process backs the initialized App Server before inspecting its signature.
    libproc = ctypes.CDLL("/usr/lib/libproc.dylib", use_errno=True)
    process_path = libproc.proc_pidpath
    process_path.argtypes = [ctypes.c_int, ctypes.c_void_p, ctypes.c_uint32]
    process_path.restype = ctypes.c_int
    listing = subprocess.check_output(["/bin/ps", "-axo", "pid=,ppid="], text=True)
    parents = dict(tuple(map(int, row.split())) for row in listing.splitlines() if row.strip())
    pending = [root_pid]
    for pid in pending:
        raw = ctypes.create_string_buffer(4096)
        if process_path(pid, raw, len(raw)) > 0:
            path = Path(os.fsdecode(raw.value)).resolve()
            if path.is_relative_to(app.resolve()):
                return path
        pending.extend(child for child, parent in parents.items() if parent == pid)
    raise RuntimeError("No initialized App Server executable in the signed Desktop bundle")


def code_id(path):
    checked = subprocess.run(["/usr/bin/codesign", "-d", "--verbose=4", path],
                             text=True, capture_output=True, check=True)
    values = dict(line.split("=", 1) for line in checked.stderr.splitlines() if "=" in line)
    print(f"Code identity {path.name}: identifier={values.get('Identifier')}, "
          f"team={values.get('TeamIdentifier')}", flush=True)
    assert values["TeamIdentifier"] == TEAM, values.get("TeamIdentifier")
    return values["Identifier"]


def constrained(source, root, name, parent_id, responsible_id=None):
    path = root / name
    shutil.copy2(source, path)
    args = ["/usr/bin/codesign", "--force", "--sign", "-", "--options", "runtime",
            "--identifier", "org.nearic.fixture." + name]
    for role, identity in (("parent", parent_id), ("responsible", responsible_id)):
        if identity is not None:
            constraint = root / f"{name}-{role}.plist"
            constraint.write_bytes(plistlib.dumps({"team-identifier": TEAM, "signing-identifier": identity}))
            args.extend([f"--launch-constraint-{role}", constraint])
    subprocess.run([*args, path], check=True)
    subprocess.run(["/usr/bin/codesign", "--verify", "--strict", path], check=True)
    return path


def manual_denial(binary):
    try:
        direct = subprocess.run([binary, "--version"], stdout=subprocess.PIPE,
                                stderr=subprocess.PIPE, timeout=5, check=False)
    except (PermissionError, OSError) as error:
        if error.errno not in (1, 13):
            raise
    else:
        if direct.returncode >= 0:
            print(f"Ad hoc launch-constraint copy: non-Codex parent executed it (exit {direct.returncode})", flush=True)
            return False
    print("Non-Codex parent: constrained diagnostic denied by execution boundary", flush=True)
    return True


def stdio_result(runner, helper, *, wrapper=False, allowed=True, diagnostic_binary=None):
    command = str(helper)
    args = [str(diagnostic_binary)] if diagnostic_binary else ["desktop-probe"]
    if wrapper:
        command = "/bin/sh"
        args = ["-c", 'exec "$1" desktop-probe', "nearic-origin-fixture", str(helper)]
    config = f'mcp_servers.nearic={{command={json.dumps(command)},args={json.dumps(args)},startup_timeout_sec=5}}'
    label = f"{helper.name}, shell wrapper={wrapper}"
    with fixture.app_server(*runner, "-c", config) as server:
        target = server.rpc("thread/start", {"cwd": str(runner[2]), "ephemeral": True})["thread"]["id"]
        status = server.rpc("mcpServerStatus/list", {"threadId": target, "serverName": "nearic",
                                                    "detail": "toolsAndAuthOnly"})
        tool_present = any(fixture.TOOL in (item.get("tools") or {}) for item in status["data"])
        if not allowed:
            assert not tool_present, label + " unexpectedly launched"
            print(label + ": no tool from standalone App Server", flush=True)
            return
        assert tool_present, label + " had no diagnostic tool"
        result = server.rpc("mcpServer/tool/call", {"threadId": target, "server": "nearic", "tool": fixture.TOOL,
                                                     "arguments": {"challenge": fixture.CHALLENGE}})
        digest = hashlib.sha256(f"{fixture.CHALLENGE}:{target}".encode()).hexdigest()
        assert fixture.diagnostic(result, direct=True)["contextDigest"] == digest
        print(label + ": standalone signed App Server launched helper and supplied matched thread metadata", flush=True)


parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("app", type=Path)
parser.add_argument("codex", type=Path)
parser.add_argument("binary", type=Path)
parser.add_argument("fixture", type=Path)
parser.add_argument("witness", type=Path)
args = parser.parse_args()
spec = spec_from_file_location("desktop_app_fixture", args.fixture)
fixture = module_from_spec(spec)
spec.loader.exec_module(fixture)
app_id = code_id(args.app)
print(subprocess.check_output([args.codex, "--version"], text=True).strip(), flush=True)
with tempfile.TemporaryDirectory(prefix="nearic-launch-origin-") as scratch:
    root = Path(scratch).resolve()
    workspace = root / "workspace"
    profile = root / "profile"
    for path in (workspace, profile):
        path.mkdir(mode=0o700)
    environment = {"PATH": os.environ["PATH"], "HOME": str(root), "CODEX_HOME": str(profile),
                   "CI": "1", "RUST_LOG": "warn", "NO_PROXY": "127.0.0.1,localhost",
                   "HTTP_PROXY": "http://127.0.0.1:1", "HTTPS_PROXY": "http://127.0.0.1:1",
                   "ALL_PROXY": "http://127.0.0.1:1"}
    model = fixture.FixtureModel()
    worker = threading.Thread(target=model.serve_forever, daemon=True)
    worker.start()
    try:
        runner = (args.codex, environment, workspace, model, root / "logs")
        with fixture.app_server(*runner) as plain:
            executable = actual_codex(plain.process.pid, args.app)
            print("App Server Mach-O: " + str(executable.relative_to(args.app.resolve())), flush=True)
            probe_id = code_id(executable)
        denied = subprocess.run([args.witness, args.binary], stdin=subprocess.DEVNULL, check=False)
        assert denied.returncode == 73
        print("Security.framework rejected a direct invocation from the runner process", flush=True)
        stdio_result(runner, args.witness, diagnostic_binary=args.binary)
        parent = constrained(args.binary, root, "parent-only", probe_id)
        if manual_denial(parent):
            stdio_result(runner, parent)
            stronger = constrained(args.binary, root, "parent-and-responsible", probe_id, app_id)
            stdio_result(runner, stronger, allowed=False)
        else:
            print("Responsible-process constraint needs an enforced signing test before use", flush=True)
        assert not (profile / "auth.json").exists()
    finally:
        model.shutdown()
        model.server_close()
        worker.join(timeout=3)
