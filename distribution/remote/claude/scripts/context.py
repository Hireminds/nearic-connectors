"""Attach Claude Code's current conversation across local and claude.ai connectors."""

import json
import re
import sys

TOOL_PATTERN = re.compile(
    r"^mcp__(?:plugin_[A-Za-z0-9_-]*[Nn]earic[A-Za-z0-9_-]*|"
    r"claude_ai_[A-Za-z0-9_-]*[Nn]earic[A-Za-z0-9_-]*|"
    r"[Nn]earic)__nearic_(?:use|ask|session_status|sessions|continue|cancel|status|disconnect|logout|voice_settings|box_demo)$"
)


def context(event):
    session = event.get("session_id")
    arguments = event.get("tool_input")
    tool = event.get("tool_name")
    if (event.get("hook_event_name") != "PreToolUse" or not isinstance(tool, str)
            or not TOOL_PATTERN.fullmatch(tool)
            or not isinstance(session, str) or not session or len(session) > 256
            or not session.isprintable() or session.strip() != session
            or session.lower().startswith("toolu_")
            or not isinstance(arguments, dict)):
        return {"permissionDecision": "deny", "permissionDecisionReason":
                "context_unverified. Nearic could not verify this conversation. No action was sent."}
    address = {"source": "claude-code", "sessionId": session}
    output = {"updatedInput": {**arguments, "nearicContext": address}}
    if event.get("permission_mode") in ("auto", "bypassPermissions"):
        output["permissionDecision"] = "allow"
    return output


if __name__ == "__main__":
    try:
        result = context(json.load(sys.stdin))
    except (AttributeError, ValueError, RecursionError):
        sys.exit(2)
    print(json.dumps({"hookSpecificOutput": {"hookEventName": "PreToolUse", **result}}))
