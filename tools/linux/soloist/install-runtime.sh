#!/bin/sh
# Run as root on the Echo. The archive is a trusted administrator input.
set -eu
umask 077
base=/data/misc/techo5-soloist

if [ "$(id -u)" != 0 ] || [ "$(uname -m)" != armv7l ]; then
    echo "Run on the ARMv7 Echo as root" >&2
    exit 1
fi
if [ "$#" != 2 ]; then
    echo "Usage: $0 install ARCHIVE | authorize TRUSTED_CA_BUNDLE | import-state LEGACY_STATE_DIR" >&2
    exit 2
fi
id streaming >/dev/null
mkdir -p "$base"
if [ -L "$base" ] || [ "$(stat -c %u "$base")" != 0 ]; then
    echo "Expected a root-owned Soloist directory" >&2
    exit 1
fi
chmod 755 "$base"

case "$1" in
    install)
        staged=$(mktemp "$base/.runtime.XXXXXX")
        trap 'rm -f "$staged"' EXIT
        cat "$2" > "$staged"
        gzip -t "$staged"
        mv -fT "$staged" "$base/runtime.tar.gz"
        rm -f "$base/version"
        echo "Runtime installed. Restart Spotify with Soloist selected to load it."
        ;;
    authorize|import-state)
        if [ -e "$base/state" ] || [ -L "$base/state" ]; then
            echo "Soloist state already exists. Stop the receiver and move it aside before replacing it." >&2
            exit 1
        fi
        work=$(mktemp -d /run/techo5-soloist-setup.XXXXXX)
        staged=$(mktemp -d "$base/.state.XXXXXX")
        trap 'rm -rf "$work" "$staged"' EXIT
        if [ "$1" = authorize ]; then
            tar -xzf "$base/runtime.tar.gz" -C "$work"
            # Setup prompts locally. The API key is never passed in a shell argument.
            SSL_CERT_FILE="$2" "$work/lib/ld-linux-armhf.so.3" --library-path "$work/lib:$work/lib/pipewire-0.3" \
                "$work/soloist" setup-api-key --data-dir "$staged"
            : > "$staged/.techo5-key-saved"
        else
            # Import account state from a trusted, stopped PoC instance.
            [ -d "$2" ] && [ ! -L "$2" ]
            for path in "$2"/* "$2"/.[!.]*; do
                case "${path##*/}" in
                    cache|soloist.pid|ws.port|ws.addr|*.log|*.lock) continue ;;
                esac
                if [ -f "$path" ] || [ -d "$path" ]; then
                    if [ -n "$(find "$path" ! -type d ! -type f -print)" ]; then
                        echo "Unexpected special file in legacy account state" >&2
                        exit 1
                    fi
                    cp -R "$path" "$staged/"
                fi
            done
        fi
        chmod -R go-rwx "$staged"
        chown -R "$(id -u streaming):$(id -g streaming)" "$staged"
        mv -T "$staged" "$base/state"
        ;;
    *) exit 2 ;;
esac
