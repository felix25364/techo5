package streaming

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
	"github.com/HuskerMinion/techo5/echod/internal/layout"
	"github.com/HuskerMinion/techo5/echod/internal/lib/rootonly"
	"github.com/HuskerMinion/techo5/echod/internal/lib/seccheck"
)

func SoloistSupported() bool { return Here && runtime.GOOS == "linux" && runtime.GOARCH == "arm" }

var soloistDir = func() string {
	return filepath.Join(filepath.Dir(layout.StateDir), "techo5-soloist")
}

func checkSoloistRuntime(dir string) error {
	if !rootonly.Dir(dir) || !rootonly.File(filepath.Join(dir, "runtime.tar.gz")) {
		return errors.New("install the Soloist runtime archive first")
	}
	return nil
}

// A daemon killed before cleanup may leave an extracted copy in RAM.
func clearSoloistRunDirs() {
	if !rootonly.Dir(runDir) {
		return
	}
	entries, _ := os.ReadDir(runDir)
	for _, entry := range entries {
		path := filepath.Join(runDir, entry.Name())
		if strings.HasPrefix(entry.Name(), "soloist-") && rootonly.Dir(path) {
			_ = os.RemoveAll(path)
		}
	}
}

// The archive is installed by the administrator. The programs and their config live under a
// root-owned directory, with just the socket directory and cache writable by the receiver.
func runSoloist(ctx context.Context, name string) {
	if !SoloistSupported() {
		slog.Error("streaming: Soloist requires Linux ARMv7")
		return
	}
	cred := receiverCred()
	if cred == nil {
		slog.Error("streaming: Soloist requires the streaming user")
		return
	}
	superviseReceiver(ctx, "Soloist and PipeWire", 0, func(ctx context.Context) error {
		rt, err := prepareSoloist(ctx, cred)
		if err != nil {
			return err
		}
		defer os.RemoveAll(rt.dir)
		if installedSoloistVersion(soloistDir()) == "" {
			if version, err := probeSoloistVersion(ctx, rt); err == nil {
				path := filepath.Join(soloistDir(), "version")
				_ = os.Remove(path)
				_ = os.WriteFile(path, []byte(version+"\n"), 0o644)
			}
		}
		return rt.run(ctx, name)
	})
}

type soloistRuntime struct {
	dir, state, session string
	cred                *syscall.Credential
}

func unpackSoloist(ctx context.Context, archive, dir string, cred *syscall.Credential) (soloistRuntime, error) {
	rt := soloistRuntime{dir: dir, state: filepath.Join(soloistDir(), "state"), session: filepath.Join(dir, "session"), cred: cred}
	if err := exec.CommandContext(ctx, "tar", "-xzf", archive, "-C", dir).Run(); err != nil {
		return rt, fmt.Errorf("unpack the administrator-installed archive: %w", err)
	}
	for _, path := range []string{"soloist", "bin/pipewire", "bin/pw-link", "bin/pw-cli", "lib/ld-linux-armhf.so.3", "config/pipewire/pipewire.conf", "config/pipewire/client.conf"} {
		if !rootonly.File(filepath.Join(dir, path)) {
			return rt, fmt.Errorf("runtime is missing a root-owned %s", path)
		}
	}
	return rt, os.Chmod(dir, 0o755)
}

func prepareSoloist(ctx context.Context, cred *syscall.Credential) (rt soloistRuntime, err error) {
	base := soloistDir()
	if err := checkSoloistRuntime(base); err != nil {
		return rt, err
	}
	dir, err := os.MkdirTemp(runDir, "soloist-")
	if err != nil {
		return rt, err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
		}
	}()
	rt, err = unpackSoloist(ctx, filepath.Join(base, "runtime.tar.gz"), dir, cred)
	if err != nil {
		return rt, err
	}
	for _, path := range []string{rt.state, rt.session, filepath.Join(dir, "cache")} {
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return rt, err
		}
		st, err := os.Lstat(path)
		if err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
			return rt, errors.New("Soloist needs private state and cache directories")
		}
		if err := os.Lchown(path, int(cred.Uid), int(cred.Gid)); err != nil {
			return rt, err
		}
	}
	if err := rt.configurePipeWire(); err != nil {
		return rt, err
	}
	return rt, nil
}

const soloistSink = "soloist-fifo"

func (rt soloistRuntime) configurePipeWire() error {
	dir := filepath.Join(rt.dir, "config/pipewire/pipewire.conf.d")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// The DSP ports carry planar floats. The pipe-tunnel adapter resamples and
	// interleaves them at the receiver pump's wire format.
	conf := fmt.Sprintf(`context.properties = {
    default.clock.rate = %d
    default.clock.quantum = 1024
    support.dbus = false
}
module.access.args = {
    access.socket = { pipewire-0 = "unrestricted" pipewire-0-manager = "unrestricted" }
}
context.modules = [
    { name = libpipewire-module-pipe-tunnel
      args = {
        tunnel.mode = sink
        pipe.filename = %q
        audio.rate = %d
        audio.channels = %d
        audio.format = S16LE
        audio.position = [ FL FR ]
        stream.props = {
          node.name = %q
          media.class = "Audio/Sink"
          adapter.auto-port-config = { mode = dsp monitor = false control = false position = preserve }
        }
      }
    }
]
`, audioRate, filepath.Join(rt.session, "audio.pcm"), audioRate, audioChannels, soloistSink)
	if err := os.WriteFile(filepath.Join(dir, "90-soloist.conf"), []byte(conf), 0o644); err != nil {
		return err
	}
	dir = filepath.Join(rt.dir, "config/pipewire/client.conf.d")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "90-soloist.conf"), []byte(`stream.properties = {
    adapter.auto-port-config = { mode = dsp monitor = false control = false position = preserve }
}
`), 0o644)
}

func (rt soloistRuntime) program(path string, args ...string) program {
	lib := filepath.Join(rt.dir, "lib")
	modules := filepath.Join(lib, "pipewire-0.3")
	return program{
		name: filepath.Base(path), path: filepath.Join(lib, "ld-linux-armhf.so.3"),
		args: append([]string{"--library-path", lib + ":" + modules, filepath.Join(rt.dir, path)}, args...),
		env: []string{
			"HOME=" + rt.state,
			"SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt",
			"XDG_RUNTIME_DIR=" + rt.session,
			"XDG_CACHE_HOME=" + filepath.Join(rt.dir, "cache"),
			"PIPEWIRE_RUNTIME_DIR=" + rt.session,
			"XDG_CONFIG_HOME=" + filepath.Join(rt.dir, "config"),
			"PIPEWIRE_CONFIG_DIR=" + filepath.Join(rt.dir, "config/pipewire"),
			"PIPEWIRE_MODULE_DIR=" + modules,
			"SPA_PLUGIN_DIR=" + filepath.Join(lib, "spa-0.2"),
		},
		cred: rt.cred, dieWithDaemon: true, privateOutput: io.Discard,
	}
}

func (rt soloistRuntime) run(parent context.Context, name string) error {
	ctx, cancel := context.WithCancel(parent)
	var children []<-chan error
	var closeDoor func()
	record := "/" + seccheck.SoloistPortRecord
	defer func() {
		cancel()
		for _, child := range children {
			<-child
		}
		if closeDoor != nil {
			_ = os.Remove(record)
			closeDoor()
		}
	}()
	start := func(p program) {
		// The result is retained for cleanup even if another child fails first.
		done := make(chan error, 1)
		children = append(children, done)
		go func() {
			err := runProgram(ctx, p)
			done <- err
			close(done)
			cancel()
		}()
	}

	for _, file := range []string{"audio.pcm", "pipewire-0", "pipewire-0.lock", "pipewire-0-manager", "pipewire-0-manager.lock"} {
		_ = os.Remove(filepath.Join(rt.session, file))
	}
	for _, file := range []string{"ws.port", "ws.addr", "soloist.pid"} {
		_ = os.Remove(filepath.Join(rt.state, file))
	}
	start(rt.program("bin/pipewire"))
	fifo := filepath.Join(rt.session, "audio.pcm")
	if err := waitSoloist(ctx, func(context.Context) bool {
		st, err := os.Lstat(fifo)
		socket, sockErr := os.Lstat(filepath.Join(rt.session, "pipewire-0"))
		return err == nil && st.Mode()&os.ModeNamedPipe != 0 && sockErr == nil && socket.Mode()&os.ModeSocket != 0
	}); err != nil {
		return soloistExit(children[0], "PipeWire did not create its socket and audio FIFO")
	}
	fd, err := unix.Open(fifo, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	pcm := os.NewFile(uintptr(fd), fifo)
	defer pcm.Close()

	port := make(chan int, 1)
	p := rt.program("soloist", "--device-name", name, "--data-dir", rt.state,
		"--cache-dir", filepath.Join(rt.dir, "cache"), "--cache-size", "16",
		"--audio-device", soloistSink, "--initial-volume", strconv.Itoa(soloistPercent(media.Get().Volume())),
		"--volume-passthrough", "--ws", "127.0.0.1:0", "--verbose")
	p.privateOutput = &soloistLog{ports: port}
	pids := make(chan int, 1)
	p.onStart = func(pid int) { pids <- pid }
	start(p)
	select {
	case number := <-port:
		pid := <-pids
		birth, birthErr := seccheck.StartTime("/proc", pid)
		if birthErr != nil || !seccheck.ProcessListensTCP("/proc", pid, number) {
			return errors.New("Soloist did not own the announced ZeroConf listener")
		}
		closeDoor, err = openSoloistFirewall(number)
		if err != nil {
			return err
		}
		_ = os.Remove(record)
		if err := os.WriteFile(record, fmt.Appendf(nil, "%d %d %s\n", pid, number, birth), 0o644); err != nil {
			return err
		}
	case <-ctx.Done():
		return soloistExit(children[1], "Soloist startup interrupted")
	case <-time.After(20 * time.Second):
		return errors.New("Soloist did not announce a ZeroConf port; check the runtime and Spotify setup")
	}

	control := newSoloistControl()
	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		pumpWhen(ctx, home.SpotifyName, &pipe{File: pcm}, nil, &control.starts, control.playing.Load, control.publishTrack)
		cancel()
	}()
	defer func() {
		cancel()
		pcm.Close()
		<-pumpDone
	}()
	linkDone := make(chan struct{})
	go func() {
		defer close(linkDone)
		rt.linkLoop(ctx)
	}()
	defer func() { cancel(); <-linkDone }()
	err = control.run(ctx, rt.state)
	if ctx.Err() != nil && parent.Err() == nil {
		return soloistExit(children[1], "Soloist or PipeWire exited")
	}
	return err
}

func soloistExit(done <-chan error, message string) error {
	select {
	case err := <-done:
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 10 {
			return errors.New("Soloist build expired; install a current Spotify release")
		}
	default:
	}
	return errors.New(message)
}

func waitSoloist(ctx context.Context, ready func(context.Context) bool) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		if ready(ctx) {
			return nil
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
	return ctx.Err()
}

// Soloist currently announces this port only in verbose output. Pass only the
// validated number onward, since other lines may contain account information.
var soloistPortLine = regexp.MustCompile(`Started ZeroConf service on port ([0-9]{1,5})\s*$`)

type soloistLog struct {
	ports   chan<- int
	line    []byte
	discard bool
}

func (l *soloistLog) Write(p []byte) (int, error) {
	for _, b := range p {
		switch {
		case b == '\n':
			if m := soloistPortLine.FindSubmatch(bytes.TrimSpace(l.line)); !l.discard && m != nil {
				if port, err := strconv.Atoi(string(m[1])); err == nil && port > 1023 && port <= 65535 {
					select {
					case l.ports <- port:
					default:
					}
				}
			}
			l.line, l.discard = l.line[:0], false
		case len(l.line) == 4096:
			l.discard = true
		case !l.discard:
			l.line = append(l.line, b)
		}
	}
	return len(p), nil
}

func (rt soloistRuntime) linkLoop(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		rt.link(ctx)
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}

func (rt soloistRuntime) link(ctx context.Context) {
	query := func(path string, args ...string) string {
		cctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		var out bytes.Buffer
		p := rt.program(path, args...)
		p.privateOutput, p.stdout = nil, &out
		p.keep = func(string) bool { return false }
		if runProgram(cctx, p) != nil {
			return ""
		}
		return out.String()
	}
	ports := "\n" + query("bin/pw-link", "-o")
	if !strings.Contains(ports, "\nspotify:output_FL\n") {
		nodes := query("bin/pw-cli", "ls", "Node")
		var id string
		for line := range strings.SplitSeq(nodes, "\n") {
			line = strings.TrimSpace(line)
			if first, rest, ok := strings.Cut(line, " "); ok && first == "id" {
				id, _, _ = strings.Cut(rest, ",")
			}
			if line == `node.name = "spotify"` {
				if _, err := strconv.ParseUint(id, 10, 32); err == nil {
					query("bin/pw-cli", "set-param", id, "PortConfig",
						fmt.Sprintf("{ direction = Output, mode = dsp, monitor = false, control = false, format = { mediaType = audio, mediaSubtype = raw, format = F32P, rate = %d, channels = %d, position = [ FL FR ] } }", audioRate, audioChannels))
				}
				break
			}
		}
		return
	}
	links := query("bin/pw-link", "-l")
	for _, channel := range []string{"FL", "FR"} {
		in := soloistSink + ":playback_" + channel
		if !strings.Contains(links, "|-> "+in) {
			query("bin/pw-link", "spotify:output_"+channel, in)
		}
	}
}
