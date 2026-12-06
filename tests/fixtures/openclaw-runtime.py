"""Keep owner isolation coverage for the currently published local Gateway package."""

import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile


def exercise(root):
    entry = root / "package/index.mjs"
    manifest = json.loads((root / "package/openclaw.plugin.json").read_text())
    assert manifest["id"] == "nearic"
    assert set(manifest["contracts"]["tools"]) == {
        "nearic_use", "nearic_status", "nearic_continue", "nearic_cancel",
        "nearic_session_status", "nearic_sessions", "nearic_disconnect", "nearic_logout",
    }
    assert (root / "package/skills/nearic/SKILL.md").is_file()
    # Supply just the public session reader normally resolved by the Gateway
    # loader. Echo the bridge request to check the boundary before any I/O.
    sdk = root / "node_modules/openclaw"
    sdk.mkdir(parents=True)
    (sdk / "package.json").write_text(json.dumps({
        "type": "module", "exports": {"./plugin-sdk/session-store-runtime": "./session.mjs"},
    }))
    (sdk / "session.mjs").write_text(
        "export const getSessionEntryAsync = query => globalThis.readFixtureSession(query);"
    )
    (root / "package/bin/nearic").write_text(
        "test \"$1\" = bridge || exit 1\n"
        """node -e 'console.log(JSON.stringify({...JSON.parse(require("fs").readFileSync(0)), outcome:"observed"}))'\n"""
    )
    env = {"HOME": str(root), "PATH": os.environ["PATH"]}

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
    first = call("nearic_use", "observed", session="design")
    assert first["action"] == "connect" and first["session"] == "design"
    resumed = call("nearic_status", "observed", context={"memoryAudience": None})
    assert (resumed["profile"], resumed["conversation"]) == (first["profile"], first["conversation"])
    for other in ({"sessionKey": "agent:main:b"}, {"sessionId": "generation-two"}, {"agentId": "other"},
                  {"requesterSenderId": "different"}):
        changed = call("nearic_use", "observed", context=other)
        assert (changed["profile"], changed["conversation"]) != (first["profile"], first["conversation"])
    call("nearic_continue", "context_unverified", context={"senderIsOwner": False}, requestId="known")
    assert call("nearic_status", "context_unverified", reset=True) == {"outcome": "context_unverified"}
    print("Published Gateway owner, generation, reset and late reply guards passed")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="nearic-gateway-owner-") as tmp:
        root = Path(tmp)
        shutil.copytree(Path(__file__).resolve().parents[2] / "plugins/openclaw", root / "package")
        exercise(root)
