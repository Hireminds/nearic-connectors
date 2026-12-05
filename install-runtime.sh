# Source this release asset in Bash or Zsh to update the current PATH.
if ZDOTDIR="${ZDOTDIR:-$HOME}" sh -s -- "${1:-install}" <<'NEARIC_INSTALL'
# Both the plugin launcher and standalone installer pin the release bytes.
nearic_binary() (
    set -eu
    umask 077
    case "$(uname -s)" in
        Linux) os=linux ;;
        Darwin) os=darwin ;;
        *) echo 'Nearic requires Linux or macOS.' >&2; exit 1 ;;
    esac
    case "$(uname -m)" in
        x86_64|amd64) arch=amd64 ;;
        aarch64|arm64) arch=arm64 ;;
        *) echo 'Nearic requires x86-64 or ARM64.' >&2; exit 1 ;;
    esac
    target="$os-$arch"
    case "$target" in
        linux-amd64) expected=fefa66f977b1c7e73b6a303027b8216204019c6bb370c1e92b793ada811f8cc9 ;;
        linux-arm64) expected=621edb519187671916919527a873af127f10fad2d1b2eb7297576a651de741d6 ;;
        darwin-amd64) expected=5c58658e40fa903f486723d4b216cbcf8f78925e32516e123c568144fa226360 ;;
        darwin-arm64) expected=2a2aaafc9a27c6d66fb7e49b49e429311b1ec4fd1673d9f7403e5124e16769e6 ;;
    esac
    verified() {
        [ -f "$1" ] && [ -x "$1" ] || return 1
        if command -v sha256sum >/dev/null 2>&1; then
            result=$(sha256sum < "$1") || return 1
        else
            result=$(shasum -a 256 < "$1") || return 1
        fi
        [ "${result%% *}" = "$expected" ]
    }

    if [ "$1" = plugin ]; then
        for name in nearic nearic-runtime; do
            installed=$(command -v "$name" || true)
            case "$installed" in
                /*) if verified "$installed"; then printf '%s\n' "$installed"; exit; fi ;;
            esac
        done
    fi
    directory="$HOME/.local/share/nearic/runtime/$expected"
    binary="$directory/nearic"
    if ! verified "$binary"; then
        mkdir -p "$directory"
        temporary=$(mktemp "$directory/.download.XXXXXXXX")
        trap 'rm -f "$temporary"' EXIT
        trap 'exit 1' HUP INT TERM
        curl --fail --location --silent --show-error --proto '=https' --proto-redir '=https' \
            --output "$temporary" 'https://github.com/Hireminds/nearic-connectors/releases/download/runtime-v0.3.2-preview.g6c4d828cb05e/nearic-'"$target"
        chmod 700 "$temporary"
        if ! verified "$temporary"; then
            echo 'Nearic download failed SHA-256 verification.' >&2
            exit 1
        fi
        mv -f "$temporary" "$binary"
    fi
    printf '%s\n' "$binary"
)

nearic_install() (
    set -eu
    umask 077
    bin="$HOME/.local/bin"
    integration="$HOME/.local/share/nearic/shell.sh"
    line='[ ! -r "$HOME/.local/share/nearic/shell.sh" ] || . "$HOME/.local/share/nearic/shell.sh" # Nearic CLI'
    legacy='if [ -x "$HOME/.local/bin/nearic" ] || [ -x "$HOME/.local/bin/nearic-runtime" ]; then case ":$PATH:" in *":$HOME/.local/bin:"*) ;; *) export PATH="$HOME/.local/bin:$PATH" ;; esac; fi # Nearic CLI'
    profile="$HOME/.profile"
    for candidate in "$HOME/.bash_profile" "$HOME/.bash_login"; do
        if [ -f "$candidate" ]; then profile=$candidate; break; fi
    done
    # Match only the two exact lines we own. Preserve symlinks and permissions.
    clean_profile() (
        file=$1
        [ -f "$file" ] || exit 0
        if grep -Fqx -e "$line" -e "$legacy" "$file"; then
            tmp=$(mktemp "$HOME/.nearic-profile.XXXXXXXX")
            trap 'rm -f "$tmp"' EXIT
            awk -v current="$line" -v old="$legacy" '$0 != current && $0 != old' "$file" > "$tmp"
            cat "$tmp" > "$file"
        fi
    )
    owned() {
        case "$(readlink "$1" || true)" in
            "$HOME"/.local/share/nearic/runtime/*/nearic) return 0 ;;
            *) return 1 ;;
        esac
    }
    available() {
        current=$(command -v "$1" || true)
        if [ -n "$current" ] && [ "$current" != "$bin/$1" ]; then
            return 1
        fi
        if [ -e "$bin/$1" ] || [ -L "$bin/$1" ]; then
            owned "$bin/$1"
        fi
    }
    case "$1" in
        install) ;;
        --uninstall)
            for file in "$HOME/.bash_profile" "$HOME/.bash_login" "$HOME/.profile" "$HOME/.bashrc" "$ZDOTDIR/.zshrc"; do
                clean_profile "$file"
            done
            rm -f "$integration"
            for link in "$bin/nearic" "$bin/nearic-runtime"; do
                if owned "$link"; then rm -f "$link"; fi
            done
            exit 0
            ;;
        *) echo 'Expected install or --uninstall.' >&2; exit 2 ;;
    esac
    if available nearic && ! owned "$bin/nearic-runtime"; then
        name=nearic
    elif available nearic-runtime; then
        name=nearic-runtime
    else
        echo 'Both nearic and nearic-runtime are in use. Free one name before installing.' >&2
        exit 1
    fi
    link="$bin/$name"
    binary=$(nearic_binary install)
    mkdir -p "$bin"
    stage=$(mktemp -d "$bin/.nearic.XXXXXXXX")
    trap 'rm -rf "$stage"' EXIT
    trap 'exit 1' HUP INT TERM
    ln -s "$binary" "$stage/nearic"
    mv -f "$stage/nearic" "$link"

    # The PID tracks liveness only. A fresh interactive shell replaces any
    # inherited UUID, while re-sourcing a profile or updating keeps its own.
    {
        printf '_nearic_binary=%s\n' "${binary#"$HOME/.local/share/nearic/runtime/"}"
        cat <<'NEARIC_SHELL'
case ":$PATH:" in
    *":$HOME/.local/bin:"*) ;;
    *) export PATH="$HOME/.local/bin:$PATH" ;;
esac
case "$-${_nearic_install_now:-}" in
    *i*)
        if [ -n "${BASH_VERSION:-}${ZSH_VERSION:-}" ] &&
           { [ "${_nearic_initialized:-}" != yes ] || [ "${NEARIC_SHELL_PID:-}" != "$$" ] || [ -z "${NEARIC_SHELL_ID:-}" ]; }; then
            unset NEARIC_SHELL_ID NEARIC_SHELL_PID _nearic_initialized
            if NEARIC_SHELL_ID=$("$HOME/.local/share/nearic/runtime/$_nearic_binary" shell-init); then
                _nearic_initialized=yes
                export NEARIC_SHELL_PID=$$
                export NEARIC_SHELL_ID
            fi
        fi
        ;;
esac
unset _nearic_binary
NEARIC_SHELL
    } > "$stage/shell.sh"
    mv -f "$stage/shell.sh" "$integration"
    for file in "$profile" "$HOME/.bashrc" "$ZDOTDIR/.zshrc"; do
        if grep -Fqx "$legacy" "$file" 2>/dev/null; then clean_profile "$file"; fi
        if ! grep -Fqx "$line" "$file" 2>/dev/null; then
            if [ -s "$file" ] && [ -n "$(tail -c 1 "$file")" ]; then printf '\n' >> "$file"; fi
            printf '%s\n' "$line" >> "$file"
        fi
    done
    "$link" --version
    printf 'Sign in with %s login\n' "$name"
)

nearic_install "$1"
NEARIC_INSTALL
then
    if [ "${1:-install}" = install ]; then
        _nearic_install_now=i
        . "$HOME/.local/share/nearic/shell.sh"
        unset _nearic_install_now
    else
        unset NEARIC_SHELL_ID NEARIC_SHELL_PID _nearic_initialized
    fi
else
    false
fi
