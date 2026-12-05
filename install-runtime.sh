# Source this release asset in Bash or Zsh to update the current PATH.
if sh -s -- "${1:-install}" <<'NEARIC_INSTALL'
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
        linux-amd64) expected=6bbde917646a92074a5e0a96fbd6f8e6af2bd686b8ea714476285e6f2be955b6 ;;
        linux-arm64) expected=1d120f24316701f9f252989b6c1992dd984069db7de489f029485c0ad9cd0530 ;;
        darwin-amd64) expected=ea0102e62cbeca041d35629a7e810724c3f501dcca41933adc5ea7cf3cfdf21f ;;
        darwin-arm64) expected=2ab1e29ec646b537b9862333211c957401da250c7778ed59f2163cad467f4b8b ;;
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
            --output "$temporary" 'https://github.com/Hireminds/nearic-connectors/releases/download/runtime-v0.2.0-preview.gf9acab8533c2/nearic-'"$target"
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

    # Keep startup changes idempotent, including when Ubuntu already sets PATH.
    line='if [ -x "$HOME/.local/bin/nearic" ] || [ -x "$HOME/.local/bin/nearic-runtime" ]; then case ":$PATH:" in *":$HOME/.local/bin:"*) ;; *) export PATH="$HOME/.local/bin:$PATH" ;; esac; fi # Nearic CLI'
    case "${SHELL:-}" in
        */zsh) set -- "${ZDOTDIR:-$HOME}/.zshrc" ;;
        *)
            profile="$HOME/.profile"
            for candidate in "$HOME/.bash_profile" "$HOME/.bash_login"; do
                if [ -f "$candidate" ]; then profile=$candidate; break; fi
            done
            set -- "$profile" "$HOME/.bashrc"
            ;;
    esac
    for profile in "$@"; do
        if ! grep -Fqx "$line" "$profile" 2>/dev/null; then
            printf '\n%s\n' "$line" >> "$profile"
        fi
    done
    "$link" --version
    printf 'Sign in with %s login\n' "$name"
)

nearic_install "$1"
NEARIC_INSTALL
then
    if [ "${1:-install}" = install ]; then
        case ":$PATH:" in
            *":$HOME/.local/bin:"*) ;;
            *) export PATH="$HOME/.local/bin:$PATH" ;;
        esac
    fi
else
    false
fi
