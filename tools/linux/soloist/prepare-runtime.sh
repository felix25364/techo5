#!/usr/bin/env bash
# Prepare a private, administrator-installed ARMv7 runtime on a workstation.
set -euo pipefail
umask 077

usage() {
    echo "Usage: $0 build BUILD_DIR OUTPUT.tar.gz [SPOTIFY_SHA256]" >&2
    echo "       $0 support BUILD_DIR OUTPUT.tar.gz" >&2
    echo "       $0 reuse EXISTING_RUNTIME.tar.gz OUTPUT.tar.gz" >&2
    echo "       $0 update EXISTING_RUNTIME.tar.gz OUTPUT.tar.gz [SPOTIFY_SHA256]" >&2
    exit 2
}
[[ $# == 3 || $# == 4 ]] || usage
mode=$1 input=$2 output=$3 checksum=${4:-}
if [[ ( "$mode" == reuse || "$mode" == support ) && -n "$checksum" ]]; then usage; fi
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
bundle=$work/bundle
mkdir -p "$bundle"/{bin,lib,config/pipewire}

case "$mode" in
    build|support)
        stage=$input/stage/usr
        libc=$input/glibc/usr/lib/arm-linux-gnueabihf
        for program in pipewire pw-cli pw-link; do
            install -m 755 "$stage/bin/$program" "$bundle/bin/"
        done
        for lib in ld-linux-armhf.so.3 libc.so.6 libm.so.6 libpthread.so.0 libdl.so.2 libatomic.so.1 librt.so.1 libgcc_s.so.1; do
            install -m 755 "$libc/$lib" "$bundle/lib/"
        done
        cp -L "$stage/lib/libpipewire-0.3.so.0" "$bundle/lib/"
        cp -a "$stage/lib/"{pipewire-0.3,spa-0.2} "$bundle/lib/"
        cp "$stage/share/pipewire/"{pipewire,client}.conf "$bundle/config/pipewire/"
        mkdir "$bundle/licenses"
        cp "$input/pipewire/COPYING" "$bundle/licenses/PipeWire-COPYING"
        cp "$input/pipewire/LICENSE" "$bundle/licenses/PipeWire-LICENSE"
        cp "$input/glibc/usr/share/doc/libc6/copyright" "$bundle/licenses/Debian-libc6"
        gcc_notice=$input/licenses/gcc-runtime
        if [[ ! -r "$gcc_notice" ]]; then
            gcc_notice=/usr/share/doc/gcc-14-base/copyright
        fi
        cp "$gcc_notice" "$bundle/licenses/Debian-gcc-runtime"
        for file in LGPL-2.1 GPL-2 GPL-3 GFDL-1.3; do
            if [[ -r "/usr/share/common-licenses/$file" ]]; then
                cp -L "/usr/share/common-licenses/$file" "$bundle/licenses/"
            fi
        done
        ;;
    reuse|update)
        # Import only the runtime pieces. Legacy config drop-ins, wrappers,
        # settings and account state are deliberately absent from the archive.
        mkdir "$work/old"
        tar --no-same-owner --no-same-permissions -xzf "$input" -C "$work/old"
        old=$work/old
        cp -a "$old/"{bin,lib} "$bundle/"
        cp -L "$old/config/pipewire/"{pipewire,client}.conf "$bundle/config/pipewire/"
        if [[ "$mode" == reuse ]]; then
            install -m 755 "$old/soloist" "$bundle/soloist"
        fi
        ;;
    *) usage ;;
esac
if [[ "$mode" != reuse && "$mode" != support ]]; then
    curl -fL --retry 3 --proto '=https' --proto-redir '=https' \
        https://soloist-builds.spotifycdn.com/soloist_release_arm32.tar.gz -o "$work/spotify.tar.gz"
    if [[ -n "$checksum" ]]; then
        [[ "$checksum" =~ ^[[:xdigit:]]{64}$ ]] || usage
        printf '%s  %s\n' "$checksum" "$work/spotify.tar.gz" | sha256sum -c -
    fi
    tar -xOzf "$work/spotify.tar.gz" soloist > "$bundle/soloist"
    chmod 755 "$bundle/soloist"
fi
programs=(bin/pipewire bin/pw-cli bin/pw-link lib/ld-linux-armhf.so.3)
if [[ "$mode" != support ]]; then
    programs+=(soloist)
fi
for program in "${programs[@]}"; do
    LC_ALL=C readelf -h "$bundle/$program" | awk '/Machine:.*ARM/ { found=1 } END { exit !found }'
done
test -f "$bundle/lib/pipewire-0.3/libpipewire-module-pipe-tunnel.so"
# The runtime is extracted as root and read by the dedicated streaming user.
chmod -R u+rwX,go+rX,go-w "$bundle"
members=(bin lib config)
if [[ -d "$bundle/licenses" ]]; then
    members+=(licenses)
fi
if [[ "$mode" != support ]]; then
    members+=(soloist)
fi
tar --owner=0 --group=0 -czf "$output" -C "$bundle" "${members[@]}"
