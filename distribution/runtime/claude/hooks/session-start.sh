#!/bin/bash
set -eu

# Claude supplies the current session separately to every Bash invocation.
# Only the stable executable path belongs in the session environment file.
if [ -z "${CLAUDE_ENV_FILE:-}" ]; then
    exit 0
fi
launcher="${CLAUDE_PLUGIN_ROOT:?}/scripts/nearic"
test -x "$launcher"
printf 'export NEARIC_CLAUDE_BIN=%q\n' "$launcher" >> "$CLAUDE_ENV_FILE"
