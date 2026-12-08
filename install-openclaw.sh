#!/bin/sh
set -eu

install_nearic() {
    echo 'Nearic shares this login across the Gateway. Install only on your own private Gateway.'
    command -v openclaw >/dev/null || { echo 'Install OpenClaw first.' >&2; exit 1; }
    command -v node >/dev/null || { echo 'OpenClaw requires Node.js on PATH.' >&2; exit 1; }
    # An invalid profile falls back to the default in OpenClaw. Never
    # preflight a different directory from the one --force could replace.
    node -e '
        const profile = process.env.OPENCLAW_PROFILE;
        if (profile && !/^[a-z0-9][a-z0-9_-]{0,63}$/i.test(profile)) {
            console.error("Invalid OPENCLAW_PROFILE. Check the profile name before installing.");
            process.exit(1);
        }
    '
    umask 077
    work=$(mktemp -d "${TMPDIR:-/tmp}/nearic-openclaw.XXXXXXXX")
    trap 'rm -rf "$work"' EXIT
    trap 'exit 1' HUP INT TERM
    archive="$work/nearic-openclaw.tgz"
    curl --fail --location --silent --show-error --proto '=https' --proto-redir '=https' \
        --output "$archive" 'https://github.com/Hireminds/nearic-connectors/releases/download/runtime-v0.5.0-preview.g060dc5f25bea/nearic-openclaw.tgz'
    if command -v sha256sum >/dev/null 2>&1; then
        digest=$(sha256sum < "$archive")
    else
        digest=$(shasum -a 256 < "$archive")
    fi
    if [ "${digest%% *}" != 'dc86703dc08c43ac4ba7f566c54924aa155be477b96894223530c9ff213ded92' ]; then
        echo 'Nearic archive failed SHA-256 verification.' >&2
        exit 1
    fi

    # OpenClaw 2026.12.3 couples confirmation of a local source to replacement.
    # Check both registered plugins and the destination, including broken links.
    openclaw plugins list --json > "$work/plugins.json" </dev/null
    node - "$work/plugins.json" "$archive" <<'NODE'
const fs = require("node:fs");
const path = require("node:path");
const { execFileSync } = require("node:child_process");

const registry = JSON.parse(fs.readFileSync(process.argv[2], "utf8"));
if (!Array.isArray(registry.plugins)) throw Error("Could not read the OpenClaw plugin list.");
function expand(value, home) {
    return path.resolve(value.replace(/^~(?=\/|$)/, () => home));
}
const home = expand(process.env.OPENCLAW_HOME?.trim() || process.env.HOME, process.env.HOME);
const profile = process.env.OPENCLAW_PROFILE;
const suffix = profile && profile.toLowerCase() !== "default" ? "-" + profile : "";
const state = expand(process.env.OPENCLAW_STATE_DIR?.trim() || path.join(home, ".openclaw" + suffix), home);
const target = path.join(state, "extensions", "nearic");
const lock = path.join(state, ".nearic-install");
fs.mkdirSync(state, {recursive: true, mode: 0o700});
fs.mkdirSync(lock, {mode: 0o700});
try {
    if (registry.plugins.some(plugin => plugin.id === "nearic") ||
        fs.lstatSync(target, {throwIfNoEntry: false})) {
        console.error("Nearic already exists. Inspect it with openclaw plugins inspect nearic before a manual upgrade.");
        process.exitCode = 1;
    } else {
        console.log("Verified the GitHub archive. Accepting its source and capabilities for OpenClaw.");
        execFileSync("openclaw", ["plugins", "install", "--force", "--accept-capabilities", process.argv[3]],
                     {stdio: ["ignore", "inherit", "inherit"]});
    }
} finally {
    fs.rmdirSync(lock);
}
NODE
    printf '%s\n' 'Start Gateway to load Nearic. For a running Gateway use openclaw gateway restart.'
    printf '%s\n' 'Sign in with openclaw mcp login nearic and use your private Gateway control chat.'
}

install_nearic
