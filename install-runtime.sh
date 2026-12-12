#!/bin/sh
# Source in Bash or Zsh for immediate activation, or open a new terminal after sh.
if ZDOTDIR="${ZDOTDIR:-$HOME}" sh -s -- "${1:-install}" <<'NEARIC_INSTALL'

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
    case "$1" in
        install) ;;
        --uninstall)
            for file in "$HOME/.bash_profile" "$HOME/.bash_login" "$HOME/.profile" "$HOME/.bashrc" "$ZDOTDIR/.zshrc"; do
                clean_profile "$file"
            done
            rm -f "$integration"
            for link in "$bin/nearic" "$bin/nearic-runtime"; do
                if owned "$link"; then
                    "$link" voice-bridge --stop >/dev/null 2>&1 || true
                    rm -f "$link"
                fi
            done
            exit 0
            ;;
        *) echo 'Expected install or --uninstall.' >&2; exit 2 ;;
    esac
    fetch() {
        curl --fail --location --silent --show-error --proto '=https' --proto-redir '=https' --output "$2" "$1"
        if command -v sha256sum >/dev/null 2>&1; then
            sum=$(sha256sum < "$2")
        else
            sum=$(shasum -a 256 < "$2")
        fi
        [ "${sum%% *}" = "$3" ] || { echo 'Ошибка контрольной суммы загрузки Nearic.' >&2; exit 1; }
    }
    previous_operator() {
        old=$(readlink "$1" || true)
        case "$old" in /*/nearic/bin/nearic) ;; *) return 1 ;; esac
        [ -f "${old%/bin/nearic}/uv-receipt.toml" ] &&
            grep -Fq 'from nearic_cli.cli import main' "$old"
    }
    link="$bin/nearic"
    current=$(command -v nearic || true)
    if { [ -n "$current" ] && [ "$current" != "$link" ]; } ||
       { { [ -e "$link" ] || [ -L "$link" ]; } && ! owned "$link" && ! previous_operator "$link"; }; then
        echo "Имя nearic занято другой программой (${current:-$link}). Освободите его и повторите установку." >&2
        exit 1
    fi
    case "$(uname -s)-$(uname -m)" in
        Darwin-arm64) target=darwin-arm64; uv_target=aarch64-apple-darwin; uv_sha=5aeca67f2283f75235de40d0bd9c0a5bbc5fce23b6d48b3bf9fa1b2db08382ca ;;
        Darwin-x86_64) target=darwin-amd64; uv_target=x86_64-apple-darwin; uv_sha=617a3211261b0fc739562f0071aa34e9739797c510208ede8e2977c30903d041 ;;
        Linux-aarch64|Linux-arm64) target=linux-arm64; uv_target=aarch64-unknown-linux-gnu; uv_sha=0797542018e541a9288855df555c8077eed06f7a47d206362030480e8ecc9f3d ;;
        Linux-x86_64) target=linux-amd64; uv_target=x86_64-unknown-linux-gnu; uv_sha=a7fbaff2b9a271d85c1bdb540941090fd1ce011797b4abeb48e4dcd39c2471d5 ;;
        *) echo 'Поддерживаются macOS и Linux на ARM64 и x86-64.' >&2; exit 1 ;;
    esac
    case "$target" in
        linux-amd64) expected=7a409f849e0e507975cda3c8f1d3ab43db69bb3576f45f26cfbcd1a64e93f46c ;;
        linux-arm64) expected=4b2580de91f3971516dd7858616e2f2ad7927b16531de531fef44c924b54c191 ;;
        darwin-amd64) expected=838113b6d543bea2b9addc6355875dfe85506058021d8e21923ecc6b0fdbf9c2 ;;
        darwin-arm64) expected=cfbb517506d2095cf37c2fc336f65595125f79020543277f7a5d1017d75e479f ;;
    esac
    base="$HOME/.local/share/nearic/runtime"
    mkdir -p "$bin" "$base"
    stage=$(mktemp -d "$bin/.nearic.XXXXXXXX")
    trap 'rm -rf "$stage"' EXIT
    trap 'exit 1' HUP INT TERM
    # Build privately. A failed download or dependency install leaves the old CLI usable.
    pending=$(mktemp -d "$base/cli.XXXXXXXX")
    trap 'rm -rf "$stage"; if [ -n "$pending" ]; then rm -rf "$pending"; fi' EXIT
    directory="$pending"
    binary="$directory/nearic"
    fetch "https://github.com/Hireminds/nearic-connectors/releases/download/runtime-v0.5.0-preview.gfb9d85564dd7/nearic-cli-$target.tar.gz" "$stage/cli.tar.gz" "$expected"
    if ! uv=$(command -v uv); then
        fetch "https://github.com/astral-sh/uv/releases/download/0.13.9/uv-$uv_target.tar.gz" "$stage/uv.tar.gz" "$uv_sha"
        tar -xzf "$stage/uv.tar.gz" -C "$stage" "uv-$uv_target/uv"
        uv="$stage/uv-$uv_target/uv"
    fi
    tar -xzf "$stage/cli.tar.gz" -C "$directory" --strip-components=1
    "$uv" venv --quiet --python 3.12 "$directory/usb"
    python="$directory/usb/bin/python"
    "$uv" pip install --quiet --python "$python" -r "$directory/nearic_cli/station/scripts/station-requirements.txt" "truststore==0.10.5; sys_platform == 'darwin'"
    site=$("$python" -I -c 'import sysconfig; print(sysconfig.get_path("purelib"))')
    ln -sfn "$directory/nearic_cli" "$site/nearic_cli"
    "$binary" operator login --help >/dev/null
    "$binary" --version
    ln -s "$binary" "$stage/nearic"
    pending=
    mv -f "$stage/nearic" "$link"
    if owned "$bin/nearic-runtime"; then rm "$bin/nearic-runtime"; fi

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
    if "$binary" doctor --repair-permissions >/dev/null; then
        echo 'Nearic установлен. В новом терминале выполните nearic connect или nearic operator login.'
    else
        echo 'Nearic установлен. Для входа владельца проверьте профиль командой nearic doctor. Операторский вход доступен через nearic operator login.'
    fi
)

nearic_install "$1"
NEARIC_INSTALL
then
    if [ -z "${BASH_VERSION:-}${ZSH_VERSION:-}" ]; then
        :
    elif [ "${1:-install}" = install ]; then
        _nearic_install_now=i
        . "$HOME/.local/share/nearic/shell.sh"
        unset _nearic_install_now
    else
        unset NEARIC_SHELL_ID NEARIC_SHELL_PID _nearic_initialized
    fi
else
    false
fi
