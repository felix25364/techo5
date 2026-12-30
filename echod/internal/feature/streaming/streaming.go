// Package streaming makes the device a speaker for AirPlay (shairport-sync)
// and Spotify Connect. Spotify defaults to librespot, with an optional Soloist
// runtime on Linux ARMv7. Setup and Home Assistant offer the receiver switches.
//
// Avahi advertises AirPlay and librespot. Soloist advertises itself and sends
// PCM through a private PipeWire server. Each receiver uses the media player's
// received-track pipeline and is restarted after unexpected exits.
//
// AirPlay senders can receive transport commands over DACP, and Soloist takes
// them over its loopback WebSocket. A pause here stops the received track when
// the sender has no control path, as with librespot.
package streaming

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"

	esphome "github.com/ygelfand/go-esphome-device"

	"github.com/HuskerMinion/techo5/echod/internal/component"
	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
	"github.com/HuskerMinion/techo5/echod/internal/lib/hook"
	"github.com/HuskerMinion/techo5/echod/internal/lib/rootonly"
	"github.com/HuskerMinion/techo5/echod/internal/lib/safe"
	"github.com/HuskerMinion/techo5/echod/internal/lib/seccheck"
)

func init() {
	if Here {
		component.Register(component.Network, Get(), component.Order(80))
		media.ReceiverControl(home.AirPlayName, airplayRemote.control)
		media.TellPending(home.AirPlayName, airplayPending)
		media.StopOnPause(home.SpotifyName)
	}
}

// Where the programs are in the image (tools/linux/packages-rootfs.txt, build-librespot.sh,
// build-shairport-sync.sh). The classic AirPlay receiver is Alpine's; the AirPlay 2 one, and nqptp, the clock
// it needs, are built here, and an image may not carry them.
var (
	avahiPath      = "/usr/sbin/avahi-daemon"
	shairportPath  = "/usr/bin/shairport-sync"
	shairport2Path = "/usr/local/bin/techo5-shairport-sync"
	nqptpPath      = "/usr/local/bin/techo5-nqptp"
	librespotPath  = "/usr/local/bin/techo5-librespot"
)

// runDir holds what the programs are given: their configuration, and the pipes for what they say.
const runDir = "/run/techo5-streaming"

type Feature struct {
	airplay, spotify *esphome.Switch
	spotifyBackend   *esphome.Select
	airplay2         *esphome.Switch // where the image carries AirPlay 2 (Has2)
	airplayVolume    *esphome.Switch // AirPlay sets the volume (airplayvolume.go)

	soloistOp sync.Mutex
	mu        sync.Mutex
	running   context.CancelFunc // what runs for the switches as they were last settled
	done      chan struct{}      // closed once what running stops has stopped
	wanted    wanted             // the switches and Spotify's choices, as last settled
	wake      chan struct{}

	// Changed fires when a switch changes; listeners must not block.
	Changed hook.Hook[struct{}]
}

var shared = build()

func Get() *Feature { return shared }

func build() *Feature {
	f := &Feature{wake: make(chan struct{}, 1)}
	f.airplay = &esphome.Switch{
		Base:      esphome.Base{ObjectID: "airplay", Name: "AirPlay", Icon: "mdi:apple-airplay", Category: esphome.CategoryConfig},
		OnCommand: f.SetAirPlay,
	}
	f.spotify = &esphome.Switch{
		Base:      esphome.Base{ObjectID: "spotify_connect", Name: "Spotify Connect", Icon: "mdi:spotify", Category: esphome.CategoryConfig},
		OnCommand: f.SetSpotify,
	}
	f.spotifyBackend = &esphome.Select{
		Base:    esphome.Base{ObjectID: "spotify_backend", Name: "Spotify backend", Icon: "mdi:spotify", Category: esphome.CategoryConfig},
		Options: []string{config.SpotifyLibrespot, config.SpotifySoloist},
		OnCommand: func(v string) {
			if err := f.SetSpotifyBackend(v); err != nil {
				slog.Warn("streaming: Spotify backend selection failed", "err", err)
				f.spotifyBackend.Set(config.Get().Streaming.Backend())
			}
		},
	}
	f.airplay2 = &esphome.Switch{
		Base:      esphome.Base{ObjectID: "airplay_2", Name: "AirPlay 2", Icon: "mdi:speaker-multiple", Category: esphome.CategoryConfig},
		OnCommand: f.SetAirPlay2,
	}
	f.airplayVolume = &esphome.Switch{
		Base:      esphome.Base{ObjectID: "airplay_sets_volume", Name: "AirPlay sets the volume", Icon: "mdi:volume-source", Category: esphome.CategoryConfig},
		OnCommand: f.SetAirPlaySetsVolume,
	}
	return f
}

func (f *Feature) Name() string { return "streaming" }

// Entities are the switches; AirPlay 2's only where the image carries it, since elsewhere it could only
// ever be on and do nothing. AirPlay sets the volume follows AirPlay.
func (f *Feature) Entities() []esphome.Entity {
	entities := []esphome.Entity{f.airplay}
	if Has2() {
		entities = append(entities, f.airplay2)
	}
	entities = append(entities, f.airplayVolume, f.spotify)
	if SoloistSupported() {
		entities = append(entities, f.spotifyBackend)
	}
	return entities
}

// Has2 is whether this image carries AirPlay 2: its receiver and nqptp. Whether it runs is up to the
// AirPlay 2 switch, and to the loopback and /dev/shm being there (airplay2Missing).
func Has2() bool {
	for _, p := range []string{shairport2Path, nqptpPath} {
		if _, err := os.Stat(p); err != nil {
			return false
		}
	}
	return true
}

func (f *Feature) Restore(c config.Config) {
	f.airplay.Set(c.Streaming.AirPlay)
	f.airplay2.Set(!c.Streaming.AirPlayClassic)
	f.airplayVolume.Set(c.Streaming.AirPlaySetsVolume)
	f.spotify.Set(c.Streaming.Spotify)
	f.spotifyBackend.Set(c.Streaming.Backend())
}

// SetAirPlay and SetSpotify are the switches, from Home Assistant, the screen or the setup page.
func (f *Feature) SetAirPlay(on bool) { f.set(f.airplay, on, config.Set().Streaming().AirPlay) }
func (f *Feature) SetSpotify(on bool) { f.set(f.spotify, on, config.Set().Streaming().Spotify) }

func (f *Feature) SetSpotifyBackend(v string) error {
	if v == config.SpotifySoloist && !SoloistSupported() {
		return errors.New("Soloist requires Linux ARMv7")
	}
	if err := config.Set().Streaming().SpotifyBackend(v); err != nil {
		return err
	}
	f.spotifyBackend.Set(v)
	f.Changed.Emit(struct{}{})
	select {
	case f.wake <- struct{}{}:
	default:
	}
	return nil
}

// SetAirPlay2 is the AirPlay 2 switch: off keeps AirPlay to the classic receiver, which plays on its own
// rather than in a group. AirPlay starts again on the one chosen.
func (f *Feature) SetAirPlay2(on bool) {
	f.set(f.airplay2, on, func(on bool) error { return config.Set().Streaming().AirPlayClassic(!on) })
}

// SetAirPlaySetsVolume is the AirPlay sets the volume switch. It changes shairport-sync's configuration,
// which it reads once as it starts, so the receivers start again, as for the other switches (settle).
func (f *Feature) SetAirPlaySetsVolume(on bool) {
	f.set(f.airplayVolume, on, config.Set().Streaming().AirPlaySetsVolume)
}

// SetSpotifyChoices saves Spotify Connect's quality, in kbit/s, and whether it evens out the loudness
// between songs, from the setup page. librespot takes them as it starts, so it starts again with them
// (settle), as for the switches.
func (f *Feature) SetSpotifyChoices(kbps int, normalize bool) error {
	if err := config.Set().Streaming().SpotifyBitrate(kbps); err != nil {
		return err
	}
	if err := config.Set().Streaming().SpotifyNormalize(normalize); err != nil {
		return err
	}
	slog.Info("setting changed", "setting", "spotify", "bitrate", kbps, "normalize", normalize)
	select {
	case f.wake <- struct{}{}:
	default:
	}
	return nil
}

func (f *Feature) set(s *esphome.Switch, on bool, save func(bool) error) {
	if err := save(on); err != nil {
		slog.Error("saving a setting failed", "setting", s.ObjectID, "err", err)
		s.Set(!on)
		return
	}
	s.Set(on)
	slog.Info("setting changed", "setting", s.ObjectID, "using", on)
	f.Changed.Emit(struct{}{})
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// Installed reports the receivers supplied by the image: AirPlay and librespot.
func Installed() (airplay, spotify bool) {
	have := func(p string) bool { _, err := os.Stat(p); return err == nil }
	return have(avahiPath) && (have(shairportPath) || have(shairport2Path) && have(nqptpPath)),
		have(avahiPath) && have(librespotPath)
}

// Run keeps what runs matching the switches.
func (f *Feature) Run(ctx context.Context) error {
	// A daemon that stopped with AirPlay 2's senders let in (airplay2_door.go) left them so: they are let
	// in again only while its receiver runs.
	airplay2Door(false)
	if SoloistSupported() {
		f.soloistOp.Lock()
		clearSoloistFirewall()
		if rootonly.Dir(runDir) {
			_ = os.Remove("/" + seccheck.SoloistPortRecord)
		}
		clearSoloistRunDirs()
		if err := sweepSoloistStaging(soloistDir()); err != nil {
			slog.Warn("streaming: Soloist staging cleanup failed", "err", err)
		}
		f.soloistOp.Unlock()
	}
	defer func() {
		f.soloistOp.Lock()
		defer f.soloistOp.Unlock()
		f.stop()
	}()
	for {
		f.settle(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-f.wake:
		}
	}
}

// wanted is what settle last started the receivers for. Spotify's quality and normalization are in it:
// librespot takes them as it starts, so a change starts it again, as a switch does.
type wanted struct {
	airplay, spotify, airplayClassic, airplaySetsVolume bool
	spotifyKbps                                         int
	spotifyNormalize                                    bool
	spotifyBackend                                      string
}

func (w wanted) soloist() bool { return w.spotify && w.spotifyBackend == config.SpotifySoloist }

func (w wanted) librespot() bool { return w.spotify && !w.soloist() }

// settle starts or stops the receivers, and avahi with them, to match the switches. Any change stops
// everything and starts again what is wanted: the switches are seldom touched, and one start keeps the
// order (avahi first) simple.
func (f *Feature) settle(parent context.Context) {
	f.soloistOp.Lock()
	defer f.soloistOp.Unlock()
	c := config.Get().Streaming
	want := wanted{c.AirPlay, c.Spotify, c.AirPlayClassic, c.AirPlaySetsVolume, c.SpotifyKbps(), c.SpotifyNormalize, c.Backend()}
	f.mu.Lock()
	same := want == f.wanted && (f.running != nil || (!want.airplay && !want.spotify))
	f.mu.Unlock()
	if same {
		return
	}
	f.stop()
	if !want.spotify {
		forgetSpotify()
	}
	if !want.airplay && !want.spotify {
		f.mu.Lock()
		f.wanted = want
		f.mu.Unlock()
		slog.Info("streaming: off")
		return
	}
	haveAirPlay, haveSpotify := Installed()
	if want.airplay && !haveAirPlay {
		slog.Error("streaming: AirPlay is on, but this image does not carry shairport-sync and avahi")
	}
	soloist := want.soloist()
	if want.librespot() && !haveSpotify {
		slog.Error("streaming: Spotify Connect is on, but this image does not carry librespot and avahi")
	}
	runAirPlay := want.airplay && haveAirPlay
	runSpotify := want.librespot() && haveSpotify
	ctx, cancel := context.WithCancel(parent)
	f.mu.Lock()
	f.running, f.wanted = cancel, want
	f.mu.Unlock()
	if !runAirPlay && !runSpotify && !soloist {
		return
	}
	// The receivers' configuration and the pipes their events come back on, which the daemon reads and
	// writes as root: the folder has to be root's own, not a link or a folder another user made at the
	// name while /run was writable by anyone (an older initramfs mounted it so).
	if !rootonly.MkdirAll(runDir, 0o755) {
		slog.Error("streaming: its run folder is missing, or is not root's; the receivers are not started", "dir", runDir)
		return
	}
	name := config.Get().Device.Name
	done := make(chan struct{})
	f.mu.Lock()
	f.done = done
	f.mu.Unlock()
	safe.Go("streaming", func() {
		defer close(done)
		var receivers sync.WaitGroup
		if soloist {
			// A previous daemon can have left librespot running after a crash.
			// Clear it before starting Soloist, even without an avahi group.
			leftovers()
			receivers.Go(func() { runSoloist(ctx, name) })
		}
		if runAirPlay || runSpotify {
			runGroup(ctx, name, runAirPlay, runSpotify)
		}
		receivers.Wait()
	})
	slog.Info("streaming: on", "airplay", runAirPlay, "spotify", runSpotify || soloist, "spotify_backend", want.spotifyBackend, "name", name)
}

// stop ends whatever runs and waits for it to be gone, so a new avahi never starts beside one still
// on its way out.
func (f *Feature) stop() {
	f.mu.Lock()
	cancel, done := f.running, f.done
	f.running, f.done = nil, nil
	f.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}
