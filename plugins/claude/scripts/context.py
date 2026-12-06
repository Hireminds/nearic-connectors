"""Attach Claude Code's current conversation without changing tool permissions."""

import json
import sys


def context(event):
    session = event.get("session_id")
    arguments = event.get("tool_input")
    tool = event.get("tool_name")
    if (event.get("hook_event_name") != "PreToolUse" or not isinstance(tool, str)
            or not tool.startswith("mcp__plugin_nearic_nearic__nearic_")
            or not isinstance(session, str) or not session or len(session) > 256
            or not session.isprintable() or session.strip() != session or not isinstance(arguments, dict)):
        return {"permissionDecision": "deny", "permissionDecisionReason":
                "context_unverified. Nearic could not verify this conversation. No action was sent."}
    address = {"source": "claude-code", "sessionId": session}
    return {"updatedInput": {**arguments, "nearicContext": address}}


if __name__ == "__main__":
    try:
        result = context(json.load(sys.stdin))
    except (AttributeError, ValueError, RecursionError):
        sys.exit(2)
    print(json.dumps({"hookSpecificOutput": {"hookEventName": "PreToolUse", **result}}))
