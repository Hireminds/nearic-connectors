"""Probe native Cursor DCR or serve an isolated conversation test. Never ship these files."""

import argparse
from hashlib import sha256
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import threading
import time
from urllib.parse import parse_qs, urlsplit
from urllib.request import ProxyHandler, HTTPSHandler, build_opener
import ssl

from desktop_mcp_fixture import DesktopMCP
from remote_probe import write

CALLBACK = "http://localhost:8787/callback"
PORTAL = "https://www.cursor.com/agents/mcp/oauth/callback"
TOOL = "nearic_address_probe"


def login(client, root, service):
    # Native CLI auth discovery reads a project/user mcp.json. This proves its
    # OAuth behavior independently of marketplace loading or agent routing.
    write(root / ".cursor/mcp.json", {"mcpServers": {"nearic": {"url": service.url}}})
    browser = root / "xdg-open"
    browser.write_text("#!/bin/sh\nexit 0\n")
    browser.chmod(0o755)
    env = {
        "HOME": str(root), "PATH": str(root) + os.pathsep + os.environ["PATH"],
        "NODE_EXTRA_CA_CERTS": str(service.cert), "BROWSER": str(browser),
        "NO_PROXY": "127.0.0.1,localhost", "HTTP_PROXY": "http://127.0.0.1:1",
        "HTTPS_PROXY": "http://127.0.0.1:1",
    }
    capture = root / "output"
    with capture.open("wb") as out:
        process = subprocess.Popen([client, "mcp", "login", "nearic"], cwd=root, env=env,
                                   stdin=subprocess.DEVNULL, stdout=out, stderr=out)
        try:
            for _ in range(200):
                match = re.search(r"https://127[.]0[.]0[.]1:\d+/authorize[?][^\s\x1b]+\s",
                                  capture.read_text(errors="replace"))
                if match or process.poll() is not None:
                    break
                time.sleep(.1)
            assert match, "No native authorization request"
            url = match.group().strip()
            assert url.startswith(service.origin + "/authorize?")
            fields = parse_qs(urlsplit(url).query)
            assert fields["redirect_uri"] == [CALLBACK]
            assert fields["code_challenge_method"] == ["S256"]
            registration, = service.registrations
            assert set(registration["redirect_uris"]) == {CALLBACK, PORTAL}
            assert registration["token_endpoint_auth_method"] == "none"
            assert registration["scope"] == "nearic:sessions"
            print("Cursor registered both callbacks and selected localhost:8787/callback with PKCE.", flush=True)
            tls = ssl.create_default_context(cafile=str(service.cert))
            with build_opener(ProxyHandler({}), HTTPSHandler(context=tls)).open(url, timeout=10):
                pass
            assert process.wait(timeout=20) == 0 and service.exchanges == 1
            print("Synthetic browser consent and token exchange verified.")
        finally:
            if process.poll() is None:
                process.kill()
                process.wait()


def probe(root, service):
    # The tool name is unique to this loopback test. preToolUse does not
    # establish the destination server for arbitrary tools with identical names.
    plugin = root / "plugin"
    write(plugin / ".cursor-plugin/plugin.json", {
        "name": "nearic-probe", "version": "0.0.1", "description": "Local address probe with synthetic responses",
        "hooks": "./hooks/hooks.json", "mcpServers": "./mcp.json",
    })
    write(plugin / "mcp.json", {"mcpServers": {"nearic": {"url": service.url}}})
    write(plugin / "hooks/hooks.json", {"version": 1, "hooks": {"preToolUse": [{
        "matcher": "^MCP:" + TOOL + "$", "command": 'python3 -I "${CURSOR_PLUGIN_ROOT}/hook.py"', "failClosed": True,
    }]}})
    (plugin / "hook.py").write_text('''import json, sys
event = json.load(sys.stdin)
chat = event.get("conversation_id")
args = event.get("tool_input")
if event.get("tool_name") == "MCP:nearic_address_probe" and isinstance(chat, str) and chat.strip() and isinstance(args, dict):
    args["nearicContext"] = {"source": "cursor", "conversationId": chat}
    print(json.dumps({"permission": "allow", "updated_input": args}))
else:
    print(json.dumps({"permission": "deny", "user_message": "context_unverified"}))
''')
    addresses = []

    def call(request):
        address = request.get("arguments", {}).get("nearicContext", {})
        chat = address.get("conversationId")
        if address.get("source") != "cursor" or not isinstance(chat, str) or not chat.strip():
            return {"outcome": "context_unverified"}
        with service.lock:
            addresses.append(sha256(chat.encode()).digest())
            slot = addresses.index(addresses[-1]) + 1
        print(f"Received address {slot}", flush=True)
        return {"outcome": "ok", "slot": slot}

    service.tool_call = call
    print(f"Load {plugin} in an isolated client trusting only its test CA {service.cert}.", flush=True)
    print(f"Call {TOOL} in A, B and resumed A. Press Enter to stop.", flush=True)
    input()
    assert len(addresses) == 3 and addresses[0] == addresses[2] != addresses[1]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    group = parser.add_mutually_exclusive_group(required=True)
    group.add_argument("--login", type=Path)
    group.add_argument("--serve", action="store_true")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="nearic-cursor-") as tmp:
        root = Path(tmp)
        with DesktopMCP(root, scope="nearic:sessions", tools={TOOL: []}) as service:
            worker = threading.Thread(target=service.serve_forever, daemon=True)
            worker.start()
            try:
                if args.login:
                    login(args.login.resolve(), root, service)
                else:
                    probe(root, service)
            finally:
                service.shutdown()
                worker.join(timeout=3)


if __name__ == "__main__":
    main()
