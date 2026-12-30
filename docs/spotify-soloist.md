# Spotify Connect with Soloist

The **Spotify backend** setting under **Play to this device** in Setup and the
configuration select of the same name in Home Assistant offer `librespot` and
`soloist`. The **Spotify Connect** switch enables the selected backend.
Existing configurations default to librespot. The bitrate and normalization
settings in TECHO5 apply to librespot. Soloist manages its own playback quality
and normalization.

Soloist runs locally on Linux ARMv7, using Spotify’s official binary, a private
glibc loader and a minimal PipeWire server. echod links Soloist’s stereo DSP
ports to a PipeWire sink that converts to interleaved 44.1 kHz stereo S16LE.
The existing Spotify PCM pump sends those samples through TECHO5’s normal
speaker pipeline. Soloist’s local WebSocket supplies playback events and
transport controls. Volume passthrough keeps echod in charge of speaker level
and synchronizes Spotify’s slider with the buttons and Home Assistant.

The Spotify app must be on the speaker’s Wi-Fi LAN for initial pairing. echod
uses the dynamic ZeroConf TCP port reported at Soloist startup and permits
access from the on-link subnets on `wlan0`. The WebSocket binds only to
loopback. PipeWire’s socket and cache are private under `/run/techo5-streaming`.
The runtime archive and account state are under `/data/misc/techo5-soloist`.
The account directory is mode 0700 and belongs to the `streaming` user.
Disabling Spotify Connect, selecting librespot, restarting the device and
updating either Soloist or TECHO5 preserve the Soloist API key and account
files. **Forget Spotify account** in Setup removes both after confirmation.

## Set up Soloist without SSH

1. Under **Play to this device**, select **soloist** as the **Spotify backend** and save.
2. Select **Install runtime** if Setup shows it as missing. On a Soloist-ready
   ARMv7 build, echod supplies PipeWire and the isolated libraries and downloads
   Spotify’s official ARM32 executable directly from Spotify.
3. Save your API key using **Save API key** on the secure Setup page, or run the
   Home Assistant action below. Setup over plain LAN HTTP shows the key-entry
   options when you switch to HTTPS or an encrypted tailnet connection.
   [Enable HTTPS from Setup](setup.md#the-setup-page-over-https)
4. Enable **Spotify Connect**.
5. In the Spotify app on the same Wi-Fi LAN, select the device and start playback.

The key authorizes Soloist to use Spotify. The Spotify app connects your
account separately. Setup reports the installed version, whether a key was
saved on the device, and whether Soloist reports a connected account. The
**Update runtime** button fetches a current official build while keeping your
saved key and account. You can replace a key using either provisioning method.
[Spotify Soloist setup](https://developer.spotify.com/documentation/soloist/tutorials/getting-started)

### Home Assistant

Use `esphome.<device>_soloist_set_api_key` with the string field `api_key`.
The action requires TECHO5’s authenticated native API with an encryption key.
No separate Home Assistant integration is needed. The key goes directly to
Soloist’s official `setup-api-key` command on stdin.

If your Spotify API key is permitted on multiple personal devices, a Home
Assistant script can accept the key once and call the named actions for each
speaker you explicitly select. For example, use the actual action names of
your devices in this script.

```yaml
alias: Authorize Soloist on two speakers
trace:
  stored_traces: 0
fields:
  api_key:
    name: Spotify Soloist API key
    required: true
    selector:
      text:
        type: password
sequence:
  - action: esphome.kitchen_speaker_soloist_set_api_key
    data:
      api_key: "{{ api_key }}"
  - action: esphome.bedroom_speaker_soloist_set_api_key
    data:
      api_key: "{{ api_key }}"
```

Home Assistant scripts, traces, or logs may retain action inputs depending on
your configuration. Enter the key at run time, protect access to Home
Assistant, and check its trace and logging settings before provisioning.
TECHO5 shows authorization status and keeps the key out of readable entities,
web responses and diagnostics.

## Prepare a runtime or a Soloist-ready ARMv7 build

Read Spotify’s setup instructions and terms before obtaining a key or binary.
Use your own API key. Keep your runtime archive private and out of Git and
firmware images. Soloist 2.1.1.22 is the version used by the reference
hardware setup. Native integration requires a current official ARM32 build
with `--volume-passthrough`. [Spotify Soloist setup](https://developer.spotify.com/documentation/soloist/tutorials/getting-started)

If you already have the proof-of-concept archive, copy it from the Echo and
reuse the binaries and base PipeWire config. Stop the proof-of-concept manager
using its stop command before deploying echod. Check that the manager has
stopped its children and removed its librespot bind mount and firewall rule.

```sh
mkdir -p build
scp -O "root@$DEVICE:/data/techo5-linux/soloist-native/runtime.tar.gz" build/previous-runtime.tar.gz
tools/linux/soloist/prepare-runtime.sh reuse build/previous-runtime.tar.gz build/soloist-runtime.tar.gz
```

For a fresh build, use a Debian Trixie workstation or container with a
working ARMHF repository. Run these commands from the TECHO5 checkout.

```sh
sudo dpkg --add-architecture armhf
sudo apt-get update
sudo apt-get install build-essential gcc-arm-linux-gnueabihf g++-arm-linux-gnueabihf \
  libc6-dev-armhf-cross meson ninja-build pkg-config python3 git curl binutils ca-certificates
tools/linux/soloist/build-pipewire.sh build/soloist-armhf
tools/linux/soloist/embed-support.sh build/soloist-armhf
```

The generated, Git-ignored support archive contains PipeWire and Debian
ARMHF libraries. The ARMv7 daemon can embed that archive, or the image build
can place it at `/usr/share/techo5/soloist-support-armhf.tar.gz`. APT verifies
the libraries against signed Debian indexes. The on-device installer uses
the system public CA bundle to download Soloist over HTTPS. The Spotify
executable stays outside the support archive, Git and the firmware.
[PipeWire source](https://github.com/PipeWire/pipewire/tree/1.4.11) ·
[Debian glibc source](https://tracker.debian.org/pkg/glibc) ·
[Debian GCC runtime source](https://tracker.debian.org/pkg/gcc-14)

To stage a complete private runtime on a workstation instead, run:

```sh
tools/linux/soloist/prepare-runtime.sh build build/soloist-armhf build/soloist-runtime.tar.gz
```

The workstation preparation script accepts Spotify’s authoritative SHA-256
as its optional final argument when Spotify publishes one for the download.

## Install and test on an existing Echo Dot 5

Enable SSH and set `DEVICE` to the Echo’s address. Use the existing TECHO5
bench deployment workflow. Check that persistent storage has room for the
compressed archive and its staging copy, and that `/run` has room for the
unpacked runtime, test daemon and cache. [Bench deployment](../CONTRIBUTING.md#getting-a-build-onto-your-device)

If you are reusing an existing proof-of-concept archive instead of using
**Install runtime** in Setup, install its repacked archive before deploying
the daemon. Import a stopped proof of concept’s saved state only if you want
to keep its existing login.

```sh
scp -O build/soloist-runtime.tar.gz "root@$DEVICE:/run/soloist-runtime.tar.gz"
scp -O tools/linux/soloist/install-runtime.sh "root@$DEVICE:/run/install-soloist"
ssh "root@$DEVICE" 'sh /run/install-soloist install /run/soloist-runtime.tar.gz'
```

To import existing state from a stopped proof-of-concept manager:

```sh
ssh "root@$DEVICE" 'sh /run/install-soloist import-state /data/techo5-linux/soloist-native/state'
```

Build and deploy the daemon.

```sh
mkdir -p bin
(cd echod && GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 \
  go build -tags dot,cannoli -o ../bin/echod-cannoli ./cmd/echod)
scp -O bin/echod-cannoli "root@$DEVICE:/run/echod-test"
ssh "root@$DEVICE" 'chmod 755 /run/echod-test &&
  mount --bind /run/echod-test /usr/local/bin/echod && killall echod'
```

Follow the Setup steps above. Confirm the runtime version appears after
installation and the key field remains empty after saving. In the Spotify
app, select the Echo and confirm that audio, title, artist and artwork reach it.
Test pause, resume, and skipping from the app and from Home Assistant. Test
the Spotify slider, physical buttons and Home Assistant volume from a low
starting level. Confirm Spotify does not take the speaker back after another
source starts until Spotify is asked to play again. Switch to librespot and
confirm Soloist and PipeWire exit and the `TECHO5-SOLOIST` firewall chain is
gone. Switch back, turn Spotify Connect off and on, then restart echod to
verify the retained login. Update the runtime and verify it again. Finally,
test **Forget Spotify account** when you are ready to remove the test key and
login. Pairing, audible output, volume levels and network access require
physical hardware.

## Update or roll back

Use **Update runtime** to fetch a current official build if Spotify expires
the installed release. For workstation-managed archives,
`tools/linux/soloist/prepare-runtime.sh update OLD.tar.gz NEW.tar.gz`
replaces the Soloist executable in a private local archive. Save the previous
archive privately if you need to revert a broken update. TECHO5 firmware
updates can continue on their regular schedule.

For a backend rollback, select librespot in Setup or Home Assistant. To roll
back the bench daemon, select librespot first, then reboot or run:

```sh
ssh "root@$DEVICE" 'umount /usr/local/bin/echod && killall echod'
```

The stock daemon comes back under TECHO5’s supervisor. Use **Forget Spotify
account** before rolling back if you want to remove the key and login. The
runtime archive can be removed separately from `/data/misc/techo5-soloist`.
