#!/bin/sh
set -eu

fetch_verified() (
    cd "$download"
    curl --fail --location --silent --show-error --proto '=https' --proto-redir '=https' \
        --output "$2" "$1/$2"
    printf '%s  %s\n' "$3" "$2" | shasum -a 256 -c -
)

main() {
    if [ "$#" -gt 1 ] || { [ "$#" -eq 1 ] && [ "$1" != --uninstall ]; }; then
        printf 'Usage: sh install.sh [--uninstall]\n' >&2
        exit 2
    fi
    if [ "$(uname -s)" != Darwin ]; then
        printf 'This installer is for macOS. See https://github.com/Hireminds/nearic-connectors/blob/main/distribution/INSTALL.md\n' >&2
        exit 1
    fi

    macos=$(sw_vers -productVersion)
    if [ "${macos%%.*}" -lt 14 ]; then
        printf 'Nearic requires macOS 14 or newer.\n' >&2
        exit 1
    fi

    architecture=$(uname -m)
    case "$architecture" in
        arm64)
            wheel_checksum=afc2dc4165938b58ed0745f992e6c17a6caa9cda2d7a0c2c4c9d2ed1b13d188c
            uv_target=aarch64-apple-darwin
            uv_checksum=5aeca67f2283f75235de40d0bd9c0a5bbc5fce23b6d48b3bf9fa1b2db08382ca
            ;;
        x86_64)
            wheel_checksum=9df43ea99fc7e14095598d8ed27b6d16a9ea70d9e02a69d5c4cb17022aa39ec2
            uv_target=x86_64-apple-darwin
            uv_checksum=617a3211261b0fc739562f0071aa34e9739797c510208ede8e2977c30903d041
            ;;
        *)
            printf 'This Mac architecture is unsupported: %s\n' "$architecture" >&2
            exit 1
            ;;
    esac

    download=$(mktemp -d "${TMPDIR:-/tmp}/nearic-install.XXXXXXXX")
    trap 'rm -rf -- "$download"' EXIT

    if ! uv=$(command -v uv); then
        uv_archive="uv-$uv_target"
        fetch_verified https://github.com/astral-sh/uv/releases/download/0.13.9 "$uv_archive.tar.gz" "$uv_checksum"
        tar -xzf "$download/$uv_archive.tar.gz" -C "$download" "$uv_archive/uv"
        uv="$download/$uv_archive/uv"
    fi

    if [ "$#" -eq 1 ]; then
        "$uv" tool uninstall nearic
        return
    fi

    release=https://github.com/Hireminds/nearic-connectors/releases/download/cli-preview-d10ddf6
    wheel="nearic-0.1.0.dev1796230320+gd10ddf6a91d3-py3-none-macosx_14_0_${architecture}.whl"
    fetch_verified "$release" "$wheel" "$wheel_checksum"

    "$uv" tool install --python 3.12 --reinstall "$download/$wheel"
    "$uv" tool update-shell
    printf '\nOpen a new Terminal window and run nearic --version.\n'
}

main "$@"
