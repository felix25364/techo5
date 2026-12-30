#!/usr/bin/env bash
# Run on a Debian Trixie build host (or in a Trixie container) with the ARMHF
# cross compiler, Meson, Ninja, Git and dpkg-dev installed.
set -euo pipefail

if [[ $# != 1 ]]; then
    echo "Usage: $0 WORK_DIRECTORY" >&2
    exit 2
fi
mkdir -p "$1"
cd "$1"
if [[ ! -d pipewire ]]; then
    git clone --depth 1 --branch 1.4.11 https://github.com/PipeWire/pipewire.git pipewire
fi
cat > armhf.ini <<'INI'
[binaries]
c = 'arm-linux-gnueabihf-gcc'
cpp = 'arm-linux-gnueabihf-g++'
ar = 'arm-linux-gnueabihf-ar'
strip = 'arm-linux-gnueabihf-strip'
pkg-config = 'pkg-config'
[host_machine]
system = 'linux'
cpu_family = 'arm'
cpu = 'armv7'
endian = 'little'
[properties]
needs_exe_wrapper = true
pkg_config_libdir = ['/usr/arm-linux-gnueabihf/lib/pkgconfig', '/usr/lib/arm-linux-gnueabihf/pkgconfig']
[built-in options]
c_args = ['-march=armv7-a', '-mfpu=neon-vfpv4', '-mfloat-abi=hard']
cpp_args = ['-march=armv7-a', '-mfpu=neon-vfpv4', '-mfloat-abi=hard']
INI
meson setup --reconfigure build pipewire --cross-file armhf.ini --prefix=/usr --libdir=lib \
    --buildtype=minsize --wrap-mode=nodownload -Dstrip=true -Db_lto=true -Db_ndebug=true \
    -Dauto_features=disabled -Dsystemd=disabled -Dselinux=disabled -Ddbus=disabled \
    -Dalsa=disabled -Dbluez5=disabled -Dpipewire-alsa=disabled -Dpipewire-jack=disabled \
    -Dpipewire-v4l2=disabled -Dvideoconvert=disabled -Dvideotestsrc=disabled \
    -Daudiotestsrc=disabled -Dflatpak=disabled -Dspa-plugins=enabled -Dsupport=enabled \
    -Daudioconvert=enabled -Daudiomixer=enabled '-Dsession-managers=[]' \
    -Dexamples=disabled -Dtests=disabled -Ddocs=disabled -Dman=disabled
meson compile -C build -j "${SOLOIST_BUILD_JOBS:-4}"
DESTDIR="$PWD/stage" meson install -C build

# APT verifies these downloads against Debian's signed package indexes. Enable
# armhf and refresh the indexes before running the build.
mkdir -p packages glibc
cd packages
apt-get download libc6:armhf libatomic1:armhf libgcc-s1:armhf
for pkg in libc6 libatomic1 libgcc-s1; do
    files=("${pkg}"_*_armhf.deb)
    if [[ "${#files[@]}" != 1 ]]; then
        echo "Keep one Debian version of $pkg in $PWD" >&2
        exit 1
    fi
    dpkg-deb -x "${files[0]}" ../glibc
done
mkdir -p ../licenses
cp /usr/share/doc/gcc-14-base/copyright ../licenses/gcc-runtime
