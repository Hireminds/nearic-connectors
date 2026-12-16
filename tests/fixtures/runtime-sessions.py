"""Exercise the packaged CLI as a host that only preserves a conversation address."""

from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import platform
import shutil
import subprocess
import sys
import tempfile
import time
from uuid import uuid4

from runtime_service import fixture


def exercise(binary, root, service):
    env = dict(HOME=str(root), PATH="/usr/bin:/bin", NEARIC_ORIGIN=service.origin,
               NEARIC_CA_FILE=str(service.cert), NEARIC_CONTEXT_PROFILE="host")
    other = root / "another workspace"
    other.mkdir()

    def run(chat, *args, cwd=root, profile="host"):
        result = subprocess.run(
            [binary, *args, "--json"], cwd=cwd, check=True, timeout=35, capture_output=True,
            env=dict(env, NEARIC_CONTEXT_ID=chat, NEARIC_CONTEXT_PROFILE=profile))
        return json.loads(result.stdout)

    def expect(chat, expected, *args, **options):
        reply = run(chat, *args, **options)
        assert reply["outcome"] == expected, (args[0], expected, reply["outcome"])
        return reply

    missing = expect("one", "authentication_required", "ping")
    assert "connect --json" in missing["message"] and "continue --request-id" in missing["message"]
    assert service.starts == service.pings == 0
    first = expect("one", "authorization_pending", "connect", "--session", "design", "--title", "Weekly")
    service.approved = True
    time.sleep(first["retryAfterMs"] / 1000 + .1)
    original = expect("one", "connected", "continue")["channelId"]
    assert run("one", "status", cwd=other)["session"] == "design"
    assert run("one", "status")["title"] == "Weekly"
    form = json.dumps({"title": "When?", "options": [{"id": "today", "label": "Today"}]})
    question_id = expect("one", "pending", "ask", "--question", form)["requestId"]
    expect("one", "pending", "ask", "--request-id", question_id, "--question", form)
    assert len(service.questions) == 1
    response = expect("one", "answered", "ask", "--request-id", question_id)
    assert response["answer"]["text"] == "  Another time "
    assert expect("one", "answered", "ask", "--request-id", question_id) == response
    expect("two", "disconnected", "disconnect")
    unlinked = expect("two", "connect_required", "ping")
    assert "connect --json" in unlinked["message"] and "verificationUri" not in unlinked["message"]
    separate = expect("two", "connected", "connect", "--session", "docs")["channelId"]
    assert separate != original
    expect("two", "request_not_found", "ask", "--request-id", question_id)
    assert not run("one", "status", profile="another host").get("session")
    assert service.starts == service.exchanges == 1 and service.pings == 0

    # Two independent recipients ask before either confirms. Exactly one may win.
    def ask(chat):
        return expect(chat, "transfer_required", "connect", "--session", "design")["transfer"]

    contenders = ("two", "three")
    confirmations = list(map(ask, contenders))
    assert run("one", "status")["session"] == "design"
    assert run("two", "status")["session"] == "docs"

    def confirm(chat, token):
        return run(chat, "connect", "--session", "design", "--transfer", token)

    with ThreadPoolExecutor(max_workers=2) as pool:
        results = list(pool.map(confirm, contenders, confirmations))
    winners = [i for i, r in enumerate(results) if r["outcome"] == "connected"]
    assert len(winners) == 1, [r["outcome"] for r in results]
    index = winners[0]
    assert results[index]["channelId"] == original
    winner = contenders[index]
    loser = contenders[1-index]
    assert confirm(loser, confirmations[1-index])["outcome"] != "connected"
    assert not run("one", "status").get("session")
    assert run(loser, "status").get("session") == ("docs" if loser == "two" else None)
    assert run("one", "ping")["outcome"] != "ok" and service.pings == 0
    assert expect(winner, "ok", "ping", cwd=other)["channelId"] == original
    expect(winner, "disconnected", "disconnect")
    assert not run(winner, "status").get("session")
    assert expect("four", "connected", "connect", "--session", "design")["channelId"] == original
    # Separate Claude hook invocations must never hand the same native answer to the host twice.
    session_id = str(uuid4())
    (root / ".claude").mkdir(exist_ok=True)
    native_env = {k: v for k, v in env.items() if k != "NEARIC_CONTEXT_PROFILE"}
    native_env.update(CLAUDE_CODE_SESSION_ID=session_id, NEARIC_DISABLE_AUTO_BRIDGE="1")
    attached = subprocess.run([binary, "connect", "--json"], cwd=root, env=native_env,
                              capture_output=True, check=True, timeout=35)
    assert json.loads(attached.stdout)["outcome"] == "connected"

    def hook(event, **extra):
        params = dict(hook_event_name=event, session_id=session_id, tool_name="AskUserQuestion",
                      tool_input={"questions": [{"question": "When?", "header": "Schedule",
                                                 "options": [{"label": "Today"}, {"label": "Tomorrow"}]}]}, **extra)
        return subprocess.run([binary, "claude-question"], cwd=root, env=native_env, timeout=35,
                              input=json.dumps(params), text=True, capture_output=True, check=True).stdout

    call_id = "toolu_fixture_1"
    assert not hook("PreToolUse", tool_use_id=call_id)
    decision = json.loads(hook("PermissionRequest"))["hookSpecificOutput"]["decision"]
    assert decision["behavior"] == "allow" and decision["updatedInput"]["answers"] == {"When?": "  Another time "}
    assert not hook("PermissionRequest")
    assert len(service.receipts) == 1 and service.receipts[0][1] == "unknown"
    for _ in range(2):
        assert not hook("PostToolUse", tool_use_id=call_id, tool_response={"answers": {"When?": "  Another time "}})
    assert service.receipts == [(service.receipts[0][0], state) for state in ("unknown", "accepted")]
    assert not hook("PreToolUse", tool_use_id=call_id)
    assert not hook("PermissionRequest")
    assert len(service.questions) == 2
    expect("four", "logged_out", "logout")
    assert not run("four", "status").get("signedIn")
    print("Portable sessions passed across processes, directories and concurrent transfers")


if __name__ == "__main__":
    arch = {"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[platform.machine()]
    target = f"nearic-{platform.system().lower()}-{arch}"
    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        binary = shutil.copyfile(Path(sys.argv[1]) / target, root / "nearic")
        binary.chmod(0o755)
        with fixture(root) as service:
            exercise(binary, root, service)
