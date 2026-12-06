#!/bin/bash
set -eu

# Claude supplies the current session separately to every Bash invocation.
# Only the stable executable path belongs in the session environment file.
: "${CLAUDE_ENV_FILE:?Claude Code shell environment unavailable}"
launcher="${CLAUDE_PLUGIN_ROOT:?}/bin/nearic"
test -x "$launcher"
printf 'export NEARIC_CLAUDE_BIN=%q\n' "$launcher" >> "$CLAUDE_ENV_FILE"

# A passive hint on first activation. Do not download binaries or request
# credentials when Claude starts an unrelated conversation.
data="${CLAUDE_PLUGIN_DATA:-${CLAUDE_CONFIG_DIR:-$HOME/.claude}/nearic}"
if (umask 077; mkdir -p "$data" && mkdir "$data/setup-offered") 2>/dev/null; then
    printf '%s\n' '{"systemMessage":"Nearic установлен. Для входа выберите /nearic:setup. Если вы уже вошли, можно сразу подключить BOX."}'
fi
