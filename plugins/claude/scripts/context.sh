#!/bin/sh
# Exit 2 blocks the call when a runtime is missing or the hook cannot run.
case "$(uname -s)" in
    Darwin) /usr/bin/osascript -l JavaScript "$CLAUDE_PLUGIN_ROOT/scripts/context.js" && exit 0 ;;
    *) python3 -I -S "$CLAUDE_PLUGIN_ROOT/scripts/context.py" && exit 0 ;;
esac
echo 'context_unverified. Nearic could not run the conversation hook. No action was sent.' >&2
exit 2
