package streaming

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
)

func TestSpotifyBackendSelection(t *testing.T) {
	for _, tt := range []struct {
		input, backend string
		spotify        bool
	}{
		{`{"spotify":true}`, config.SpotifyLibrespot, true},
		{`{"spotify":true,"spotify_backend":"librespot"}`, config.SpotifyLibrespot, true},
		{`{"spotify":true,"spotify_backend":"soloist"}`, config.SpotifySoloist, true},
		{`{"spotify_backend":"soloist"}`, config.SpotifySoloist, false},
		{`{"spotify":true,"spotify_backend":"unknown"}`, config.SpotifyLibrespot, true},
	} {
		var c config.Streaming
		if err := json.Unmarshal([]byte(tt.input), &c); err != nil {
			t.Fatal(err)
		}
		w := wanted{spotify: c.Spotify, spotifyBackend: c.Backend()}
		if w.spotifyBackend != tt.backend || w.soloist() != (tt.spotify && tt.backend == config.SpotifySoloist) ||
			w.librespot() != (tt.spotify && tt.backend == config.SpotifyLibrespot) {
			t.Fatalf("%s selected %+v", tt.input, w)
		}
	}
}

func TestSoloistRuntimeMissing(t *testing.T) {
	if err := checkSoloistRuntime(t.TempDir()); err == nil || !strings.Contains(err.Error(), "install the Soloist runtime") {
		t.Fatalf("missing runtime reported %v", err)
	}
}

func TestSoloistPipeWireNegotiatesPumpFormat(t *testing.T) {
	rt := soloistRuntime{dir: t.TempDir(), session: t.TempDir()}
	if err := rt.configurePipeWire(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(rt.dir, "config/pipewire/pipewire.conf.d/90-soloist.conf"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"audio.rate = 44100", "audio.channels = 2", "audio.format = S16LE",
		"audio.position = [ FL FR ]", "tunnel.mode = sink", filepath.Join(rt.session, "audio.pcm")} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing %q in PipeWire config", want)
		}
	}
}

func TestSoloistLogsOnlyProvideValidPorts(t *testing.T) {
	ports := make(chan int, 5)
	log := soloistLog{ports: ports}
	fmt.Fprint(&log, "account information\nStarted ZeroConf service on port 65536\nStarted ZeroConf service")
	fmt.Fprint(&log, " on port 47321\r\n")
	fmt.Fprint(&log, strings.Repeat("x", 5000)+"Started ZeroConf service on port 45915\n")
	if len(ports) != 1 || <-ports != 47321 {
		t.Fatal("did not isolate the valid ZeroConf announcement")
	}
}

func TestSoloistFirewallScopeAndCleanup(t *testing.T) {
	old := iptables
	t.Cleanup(func() { iptables = old })
	chains, jumps := map[string]bool{}, map[string]bool{}
	var commands []string
	var fail bool
	iptables = func(tool string, args ...string) error {
		commands = append(commands, tool+" "+strings.Join(args, " "))
		switch args[0] {
		case "-C", "-D":
			if !jumps[tool] {
				return errors.New("no jump")
			}
			if args[0] == "-D" {
				delete(jumps, tool)
			}
		case "-N":
			chains[tool] = true
		case "-X":
			delete(chains, tool)
		case "-I":
			jumps[tool] = true
		case "-A":
			if fail && slices.Contains(args, "DROP") {
				return errors.New("insert failed")
			}
		}
		return nil
	}
	prefixes := [2][]string{{"192.0.2.0/24"}, {"fe80::/64"}}
	closeDoor, err := installSoloistFirewall("wlan0", prefixes, 47321)
	if err != nil {
		t.Fatal(err)
	}
	want := "iptables-legacy -A TECHO5-SOLOIST -p tcp --dport 47321 -i wlan0 -s 192.0.2.0/24 -j ACCEPT"
	if !slices.Contains(commands, want) || !jumps["iptables-legacy"] {
		t.Fatalf("firewall did not scope and attach the rule: %v", commands)
	}
	closeDoor()
	if len(chains)+len(jumps) != 0 {
		t.Fatal("firewall rules remained after stop")
	}
	fail = true
	if _, err := installSoloistFirewall("wlan0", prefixes, 47321); err == nil || len(chains)+len(jumps) != 0 {
		t.Fatal("firewall left rules after an error")
	}
}

func TestSoloistVolumeFollowsDeviceAndSlider(t *testing.T) {
	var sent []int
	step := 5
	v := soloistVolume{
		device:   func() int { return step },
		set:      func(to int) { step = to },
		capRaise: func(to int) int { return min(to, 18) },
		send:     func(percent int) bool { sent = append(sent, percent); return true },
		sent:     make(map[int]time.Time),
	}
	now := time.Now()
	v.readyAt = now.Add(connectQuiet)
	v.tell(step, now)
	v.heard(100, now)
	if step != 5 || !slices.Equal(sent, []int{soloistPercent(5)}) {
		t.Fatalf("startup slider moved the device: step %d, sent %v", step, sent)
	}
	v.readyAt = time.Time{}
	step = 6
	v.tell(step, now)
	v.heard(soloistPercent(5), now)
	if step != 6 {
		t.Fatalf("a stale echo moved the device to %d", step)
	}
	v.heard(50, now)
	if step != media.VolumeSteps/2 || v.shown != step || len(sent) != 2 {
		t.Fatalf("Spotify slider did not move the device once: step %d, sent %v", step, sent)
	}
	v.heard(100, now)
	if step != 18 || sent[len(sent)-1] != soloistPercent(18) {
		t.Fatalf("volume cap was not reflected: step %d, sent %v", step, sent)
	}
}

func TestSoloistPlaybackUsesActiveDeviceAndTransitions(t *testing.T) {
	var pauses []bool
	var ended int
	var track string
	s := &soloistControl{
		track: func(title, _, _, _ string) { track = title },
		pause: func(paused bool) { pauses = append(pauses, paused) },
		end:   func() { ended++ },
		volume: soloistVolume{
			device: func() int { return 5 }, send: func(int) bool { return true },
			sent: make(map[int]time.Time),
		},
	}
	event := func(raw string) {
		t.Helper()
		var e soloistEvent
		if err := json.Unmarshal([]byte(raw), &e); err != nil {
			t.Fatal(err)
		}
		s.event(e, time.Now())
	}
	event(`{"type":"playback_state","status":"playing"}`)
	if s.playing.Load() {
		t.Fatal("another Connect device took the speaker")
	}
	event(`{"type":"auth_state","logged_in":true,"is_active":true}`)
	event(`{"type":"playback_state","status":"playing","item":{"decorations":{"identity":{"name":"Test Track"}}}}`)
	event(`{"type":"playback_changed","status":"playing"}`)
	if track != "Test Track" || !s.playing.Load() || s.starts.count() != 1 {
		t.Fatal("track or start missing, or repeated playing event reclaimed the source")
	}
	event(`{"type":"playback_changed","status":"paused"}`)
	event(`{"type":"playback_changed","status":"playing"}`)
	event(`{"type":"device_changed","is_active":false}`)
	if s.playing.Load() || s.starts.count() != 2 || track != "" || ended != 1 || !slices.Equal(pauses, []bool{false, true, false}) {
		t.Fatalf("unexpected state after switching away: playing %v, starts %d, track %q, ended %d, pauses %v",
			s.playing.Load(), s.starts.count(), track, ended, pauses)
	}
}

func TestSoloistSupervisorRetriesProcessExitAndStopsOnCancel(t *testing.T) {
	oldFirst, oldMost := restartFirst, restartMost
	restartFirst, restartMost = time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() { restartFirst, restartMost = oldFirst, oldMost })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var starts int
	gaveUp := superviseReceiver(ctx, "test receiver pair", 0, func(ctx context.Context) error {
		starts++
		p := program{name: "test child", path: "/bin/sh", args: []string{"-c", "exit 7"}}
		if starts == 2 {
			p.args = []string{"-c", "exec sleep 60"}
			time.AfterFunc(50*time.Millisecond, cancel)
		}
		return runProgram(ctx, p)
	})
	if gaveUp || starts != 2 || !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("supervisor stopped after %d starts, gave up %v, context %v", starts, gaveUp, ctx.Err())
	}
}

func TestSoloistWebSocketEndpointIsLoopback(t *testing.T) {
	dir := t.TempDir()
	state, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	for input, want := range map[string]string{
		"23456\n":         "ws://127.0.0.1:23456",
		"192.0.2.4:23456": "",
		"65536":           "",
		"0":               "",
	} {
		if err := os.WriteFile(filepath.Join(dir, "ws.port"), []byte(input), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := soloistEndpoint(state); got != want {
			t.Errorf("port %q produced %q, want %q", input, got, want)
		}
	}
}

func TestSoloistPCMWaitsForPlaybackAndRespectsSourceSwitch(t *testing.T) {
	oldPlay, oldAside := play, setAside
	setAside = 20 * time.Millisecond
	started := make(chan media.PCMSource, 4)
	play = func(_ string, src media.PCMSource, rate, channels int) {
		if rate != 44100 || channels != 2 {
			t.Errorf("pump uses %d Hz and %d channels", rate, channels)
		}
		started <- src
	}
	t.Cleanup(func() { play, setAside = oldPlay, oldAside })
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	var starts startCount
	var active atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		pumpWhen(ctx, "Spotify", &pipe{File: r}, nil, &starts, active.Load, nil)
	}()
	defer func() { cancel(); w.Close(); r.Close(); <-done }()
	write := func() {
		t.Helper()
		if _, err := w.Write([]byte{1, 2, 3, 4, 5, 6, 7, 8}); err != nil {
			t.Fatal(err)
		}
	}
	noTrack := func() {
		t.Helper()
		select {
		case <-started:
			t.Fatal("Soloist claimed the speaker without a new playback event")
		case <-time.After(100 * time.Millisecond):
		}
	}
	track := func() media.PCMSource {
		t.Helper()
		select {
		case src := <-started:
			return src
		case <-time.After(2 * time.Second):
			t.Fatal("Soloist did not start playing")
			return nil
		}
	}
	write()
	noTrack()
	starts.start()
	active.Store(true)
	write()
	first := track()
	buf := make([]byte, 8)
	if n, err := first.Read(buf); err != nil || n != 8 || !slices.Equal(buf, []byte{1, 2, 3, 4, 5, 6, 7, 8}) {
		t.Fatalf("PCM changed at unity: %v, %d bytes, %v", buf, n, err)
	}
	first.Close()
	write()
	noTrack()
	write()
	noTrack()
	starts.start()
	write()
	track().Close()
}

func TestSoloistWebSocketPlaybackAndTransport(t *testing.T) {
	commands := make(chan soloistCommand, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		active := true
		if err := conn.WriteJSON(soloistEvent{Type: "auth_state", Active: &active}); err != nil {
			return
		}
		if err := conn.WriteJSON(soloistEvent{Type: "playback_state", Status: "playing"}); err != nil {
			return
		}
		for {
			var command soloistCommand
			if conn.ReadJSON(&command) != nil {
				return
			}
			select {
			case commands <- command:
			case <-t.Context().Done():
				return
			}
		}
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ws.port"), []byte(port), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newSoloistControl()
	playing := make(chan struct{}, 1)
	s.pause = func(paused bool) {
		if !paused {
			playing <- struct{}{}
		}
	}
	s.track = func(_, _, _, _ string) {}
	s.end = func() {}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.run(ctx, dir) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("WebSocket receiver did not stop")
		}
	}()
	select {
	case <-playing:
	case <-time.After(3 * time.Second):
		t.Fatal("Soloist did not receive playback_state")
	}
	if !s.transport(media.TransportNext)() {
		t.Fatal("transport command was rejected")
	}
	for {
		select {
		case cmd := <-commands:
			if cmd.Type == "command" && cmd.Command == "skip_next" {
				return
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Soloist did not receive skip_next")
		}
	}
}
