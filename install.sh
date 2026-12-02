#!/bin/sh
set -eu

main() {
    if [ "$(uname -s)" != Darwin ]; then
        printf 'This installer is for macOS. See https://github.com/Hireminds/nearic-connectors/blob/main/distribution/INSTALL.md\n' >&2
        exit 1
    fi

    macos=$(sw_vers -productVersion)
    if [ "${macos%%.*}" -lt 15 ]; then
        printf 'Nearic requires macOS 15 or newer.\n' >&2
        exit 1
    fi
    if ! command -v brew >/dev/null 2>&1; then
        printf 'Install Homebrew from https://brew.sh, then run this command again.\n' >&2
        exit 1
    fi

    architecture=$(uname -m)
    case "$architecture" in
        arm64) checksum=e19954fa9073776c955e9f36d9d5693bb427dd88a8608d8e12d933d6c22cabd4 ;;
        x86_64) checksum=39c140c4362a496a71b4e6a4f2e1aa807144979be45f5610ba7f2b75820c7be4 ;;
        *)
            printf 'This Mac architecture is unsupported: %s\n' "$architecture" >&2
            exit 1
            ;;
    esac

    release=https://github.com/Hireminds/nearic-connectors/releases/download/cli-preview-e60f488
    wheel="nearic-0.1.0.dev1796207907+ge60f4889b1c3-py3-none-macosx_15_0_${architecture}.whl"
    download=$(mktemp -d "${TMPDIR:-/tmp}/nearic-install.XXXXXXXX")
    trap 'rm -rf -- "$download"' EXIT

    curl --fail --location --silent --show-error --proto '=https' --proto-redir '=https' \
        --output "$download/$wheel" "$release/$wheel"
    (cd "$download" && printf '%s  %s\n' "$checksum" "$wheel" | shasum -a 256 -c -)

    uv="$(brew --prefix uv)/bin/uv"
    if [ ! -x "$uv" ]; then
        brew install uv
    fi

    "$uv" tool install --python 3.12 --reinstall "$download/$wheel"
    "$uv" tool update-shell
    printf '\nOpen a new Terminal window and run nearic --version.\n'
}

main
