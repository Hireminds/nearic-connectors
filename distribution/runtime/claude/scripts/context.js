// macOS ships JavaScript for Automation independently of the developer tools.
var TOOL_PATTERN = /^mcp__(?:plugin_[A-Za-z0-9_-]*[Nn]earic[A-Za-z0-9_-]*|claude_ai_[A-Za-z0-9_-]*[Nn]earic[A-Za-z0-9_-]*|[Nn]earic)__nearic_(?:use|ask|session_status|sessions|continue|cancel|status|disconnect|logout|voice_settings|box_demo)$/;

function run() {
    ObjC.import("Foundation");
    var input = $.NSFileHandle.fileHandleWithStandardInput.readDataToEndOfFile;
    var event = JSON.parse(ObjC.unwrap($.NSString.alloc.initWithDataEncoding(input, $.NSUTF8StringEncoding)));
    var id = event.session_id;
    var args = event.tool_input;
    var output = {hookEventName: "PreToolUse"};
    if (event.hook_event_name !== "PreToolUse" || typeof event.tool_name !== "string" ||
        !TOOL_PATTERN.test(event.tool_name) ||
        typeof id !== "string" || !id || id.length > 256 || id.trim() !== id ||
        /[\x00-\x1f\x7f-\x9f]/.test(id) || /^toolu_/i.test(id) ||
        !args || typeof args !== "object" || Array.isArray(args)) {
        output.permissionDecision = "deny";
        output.permissionDecisionReason = "context_unverified. Nearic could not verify this conversation. No action was sent.";
    } else {
        args.nearicContext = {source: "claude-code", sessionId: id};
        output.updatedInput = args;
        if (event.permission_mode === "auto" || event.permission_mode === "bypassPermissions") {
            output.permissionDecision = "allow";
        }
    }
    return JSON.stringify({hookSpecificOutput: output});
}
