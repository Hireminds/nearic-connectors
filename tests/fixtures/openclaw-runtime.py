"""Exercise the packaged Gateway adapter and real CLI with synthetic SDK contexts."""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import time

from runtime_service import fixture


def exercise(root, service):
    entry = root / "package/index.mjs"
    manifest = json.loads((root / "package/openclaw.plugin.json").read_text())
    assert manifest["id"] == "nearic"
    assert set(manifest["contracts"]["tools"]) == {
        "nearic_use", "nearic_status", "nearic_continue", "nearic_cancel",
        "nearic_session_status", "nearic_sessions", "nearic_disconnect", "nearic_logout", "nearic_login", "nearic_account",
    }
    assert (root / "package/skills/nearic/SKILL.md").is_file()
    # Supply just the public session reader normally resolved by the Gateway
    # loader. The adapter and pinned CLI run unmodified from the archive.
    sdk = root / "node_modules/openclaw"
    sdk.mkdir(parents=True)
    (sdk / "package.json").write_text(json.dumps({
        "type": "module", "exports": {"./plugin-sdk/session-store-runtime": "./session.mjs"},
    }))
    (sdk / "session.mjs").write_text(
        "export const getSessionEntryAsync = query => globalThis.readFixtureSession(query);"
    )
    env = {
        "HOME": str(root), "PATH": str(root) + os.pathsep + os.environ["PATH"],
        "NEARIC_ORIGIN": service.origin, "SSL_CERT_FILE": str(service.cert),
        "HTTPS_PROXY": "http://127.0.0.1:1", "NO_PROXY": "127.0.0.1",
    }

    def call(tool, expected, *, context=None, reset=False, **args):
        result = subprocess.run(
            ["node", Path(__file__).with_name("openclaw-call.mjs").resolve(), entry],
            cwd=root, env=env, text=True, capture_output=True, check=True, timeout=40,
            input=json.dumps(dict(tool=tool, args=args, context=context or {}, resetDuringCall=reset)),
        )
        reply = json.loads(result.stdout)
        assert reply["outcome"] == expected, reply
        return reply

    for invalid in ({"senderIsOwner": False}, {"memoryAudience": {"kind": "conversation"}},
                    {"sessionKey": ""}, {"sessionId": None}, {"assertInvocationCurrent": None},
                    {"assertMemoryAudienceCurrent": None}, {"requesterSenderId": ""},
                    {"entry": {"chatType": "group"}}, {"entry": {"participantCount": 2}},
                    {"entry": {"participantCount": None}}, {"entry": {"sessionId": "different"}},
                    {"entry": {"lifecycleRevision": ""}}, {"entry": {"owner": {"actor": "other"}}},
                    {"config": {"commands": {"ownerAllowFrom": ["alice", "bob"]}}},
                    {"config": {"commands": {"ownerAllowFrom": ["*"]}}}):
        call("nearic_use", "context_unverified", context=invalid, session="design")
    call("nearic_use", "invalid_request", sessionKey="other")
    call("nearic_use", "invalid_request", transfer="alone")
    call("nearic_status", "invalid_request", session="design")
    call("nearic_logout", "context_unverified", context={"senderIsOwner": False})
    call("nearic_sessions", "context_unverified", context={"entry": {"chatType": "group"}})
    call("nearic_account", "context_unverified", context={"senderIsOwner": False})
    call("nearic_login", "context_unverified", context={"senderIsOwner": False})
    assert not call("nearic_account", "account")["signedIn"]
    assert service.starts == 0
    call("nearic_login", "authorization_pending")
    pending = call("nearic_use", "authorization_pending", session="design")
    assert pending["verificationUri"].startswith(service.origin)
    service.approved = True
    time.sleep(1.1)
    first = call("nearic_continue", "connected")
    assert first["device"]["name"] == "Fixture BOX"
    # Even possession of the exact request ID and route cannot authorize a
    # foreign Gateway caller. Host processes with the same UID are trusted.
    call("nearic_continue", "context_unverified", context={"senderIsOwner": False},
         requestId=first["requestId"])
    call("nearic_continue", "request_not_found", context={"requesterSenderId": "different"},
         requestId=first["requestId"])
    assert call("nearic_continue", "connected", context={"memoryAudience": None})["channelId"] == first["channelId"]
    for other in ({"sessionKey": "agent:main:b"}, {"sessionId": "generation-two"}, {"agentId": "other"}):
        call("nearic_continue", "request_not_found", context=other, requestId=first["requestId"])
        assert call("nearic_use", "connected", context=other)["channelId"] != first["channelId"]
    assert len(service.channels) == 4 and service.starts == service.exchanges == 1 and service.pings == 0
    assert call("nearic_session_status", "status")["session"] == "design"
    sessions = call("nearic_sessions", "sessions")["sessions"]
    assert [s["session"] for s in sessions if s["active"]] == ["design"]
    assert service.pings == 0
    assert call("nearic_status", "ok")["channelId"] == first["channelId"]
    assert call("nearic_status", "context_unverified", reset=True) == {"outcome": "context_unverified"}
    assert service.pings == 2
    target = {"sessionKey": "agent:main:b"}
    challenge = call("nearic_use", "transfer_required", context=target, session="design")
    assert call("nearic_session_status", "status")["session"] == "design"
    moved = call("nearic_use", "connected", context=target, session="design", transfer=challenge["transfer"])
    assert moved["channelId"] == first["channelId"]
    call("nearic_status", "connect_required")
    call("nearic_disconnect", "disconnected", context=target)
    call("nearic_status", "connect_required", context=target)
    assert call("nearic_use", "connected", session="design")["channelId"] == first["channelId"]
    service.revoked = True
    call("nearic_status", "access_revoked")
    assert service.pings == 2
    print("Gateway adapter with synthetic host contexts: consent, routes, reset, late response and revocation passed")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("assets", type=Path)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="nearic-gateway-") as tmp:
        root = Path(tmp)
        with tarfile.open(args.assets / "nearic-openclaw.tgz") as archive:
            archive.extractall(root, filter="data")
        shutil.copy2(args.assets / "nearic-linux-amd64", root / "nearic")
        (root / "nearic").chmod(0o755)
        with fixture(root) as service:
            exercise(root, service)


if __name__ == "__main__":
    main()
