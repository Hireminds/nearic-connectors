// macOS ships JavaScript for Automation independently of the developer tools.
function run() {
    ObjC.import("Foundation");
    var input = $.NSFileHandle.fileHandleWithStandardInput.readDataToEndOfFile;
    var event = JSON.parse(ObjC.unwrap($.NSString.alloc.initWithDataEncoding(input, $.NSUTF8StringEncoding)));
    var id = event.session_id;
    var args = event.tool_input;
    var output = {hookEventName: "PreToolUse"};
    if (event.hook_event_name !== "PreToolUse" || typeof event.tool_name !== "string" ||
        event.tool_name.indexOf("mcp__plugin_nearic_nearic__nearic_") !== 0 ||
        typeof id !== "string" || !id || id.length > 256 || id.trim() !== id || /[\x00-\x1f\x7f-\x9f]/.test(id) ||
        !args || typeof args !== "object" || Array.isArray(args)) {
        output.permissionDecision = "deny";
        output.permissionDecisionReason = "context_unverified. Nearic could not verify this conversation. No action was sent.";
    } else {
        args.nearicContext = {source: "claude-code", sessionId: id};
        output.updatedInput = args;
    }
    return JSON.stringify({hookSpecificOutput: output});
}
