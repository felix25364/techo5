package streaming

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/sys/unix"

	"github.com/HuskerMinion/techo5/echod/internal/feature/home"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
)

func soloistPercent(step int) int { return (100*step + media.VolumeSteps/2) / media.VolumeSteps }
func soloistStep(percent int) int { return (percent*media.VolumeSteps + 50) / 100 }

func soloistEndpoint(state *os.Root) string {
	file, err := state.OpenFile("ws.port", os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ""
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(file, 16))
	port, parseErr := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 16)
	if err != nil || parseErr != nil || port < 1024 {
		return ""
	}
	return "ws://127.0.0.1:" + strconv.FormatUint(port, 10)
}

type soloistCommand struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Volume  *int   `json:"volume,omitempty"`
}

type soloistEvent struct {
	Type     string       `json:"type"`
	Status   string       `json:"status"`
	Active   *bool        `json:"is_active"`
	LoggedIn *bool        `json:"logged_in"`
	Volume   *int         `json:"volume"`
	Item     *soloistItem `json:"item"`
}

type soloistItem struct {
	Decorations struct {
		Identity struct {
			Name string `json:"name"`
		} `json:"identity"`
		Parent struct {
			Entity *soloistItem `json:"entity"`
		} `json:"parent"`
		Creators []struct {
			Entity *soloistItem `json:"entity"`
		} `json:"creators"`
		Visual struct {
			Cover []struct {
				Size string `json:"size"`
				URL  string `json:"url"`
			} `json:"cover"`
		} `json:"visual_identity"`
	} `json:"decorations"`
}

func (item *soloistItem) name() string {
	if item == nil {
		return ""
	}
	return item.Decorations.Identity.Name
}

func (item *soloistItem) track() (title, artist, album, cover string) {
	if item == nil {
		return
	}
	d := item.Decorations
	var names []string
	for _, creator := range d.Creators {
		if name := creator.Entity.name(); name != "" {
			names = append(names, name)
		}
	}
	ranks := map[string]int{"small": 1, "medium": 2, "large": 3, "extra_large": 4}
	best := -1
	for _, c := range d.Visual.Cover {
		if rank := ranks[c.Size]; rank > best && strings.HasPrefix(c.URL, "https://i.scdn.co/") {
			best, cover = rank, c.URL
		}
	}
	return item.name(), strings.Join(names, ", "), d.Parent.Entity.name(), cover
}

// Playback events describe the account's session. Only an active Connect
// endpoint may take the speaker, and only a transition to playing starts it.
type soloistControl struct {
	starts          startCount
	playing, active atomic.Bool
	mu              sync.Mutex
	conn            *websocket.Conn
	volume          soloistVolume
	track           func(string, string, string, string)
	pause           func(bool)
	end             func()
	metadata        atomic.Pointer[soloistTrack]
}

type soloistTrack struct{ title, artist, album, cover string }

func (s *soloistControl) publishTrack() {
	track := s.metadata.Load()
	if track == nil {
		return
	}
	media.Get().SetReceivedTrack(home.SpotifyName, track.title, track.artist, track.album)
	home.ReceivedArt(home.SpotifyName, track.cover)
}

type soloistVolume struct {
	device   func() int
	set      func(int)
	capRaise func(int) int
	send     func(int) bool
	sent     map[int]time.Time
	readyAt  time.Time
	shown    int // last device step represented by the remote slider
}

func (v *soloistVolume) tell(step int, now time.Time) {
	for percent, at := range v.sent {
		if now.Sub(at) > echoWait {
			delete(v.sent, percent)
		}
	}
	p := soloistPercent(step)
	if v.send(p) {
		v.sent[p] = now
		v.shown = step
	}
}

func (v *soloistVolume) heard(percent int, now time.Time) {
	if percent < 0 || percent > 100 || !v.readyAt.IsZero() {
		return
	}
	if at, ok := v.sent[percent]; ok && now.Sub(at) <= echoWait {
		delete(v.sent, percent)
		return
	}
	from, to := v.device(), soloistStep(percent)
	v.shown = to
	if to > from {
		to = v.capRaise(to)
	}
	if to != from {
		v.set(to)
	}
	if actual := v.device(); actual != soloistStep(percent) {
		v.tell(actual, now)
	}
}

func newSoloistControl() *soloistControl {
	player := media.Get()
	s := &soloistControl{
		pause: func(paused bool) { player.ReceiverPaused(home.SpotifyName, paused) },
		end:   func() { player.EndReceived(home.SpotifyName) },
	}
	s.track = func(title, artist, album, cover string) {
		s.metadata.Store(&soloistTrack{title, artist, album, cover})
		// Metadata follows the receiver that took the speaker. If another
		// source is playing, the pump publishes this only when it takes over.
		if player.Receiving() == home.SpotifyName {
			s.publishTrack()
		}
	}
	s.volume = soloistVolume{
		device: player.Volume, set: player.Set, capRaise: player.CapRaise,
		sent: make(map[int]time.Time),
		send: func(p int) bool { return s.send("set_volume", &p) },
	}
	return s
}

func (s *soloistControl) send(command string, volume *int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return false
	}
	s.conn.SetWriteDeadline(time.Now().Add(time.Second))
	if err := s.conn.WriteJSON(soloistCommand{Type: "command", Command: command, Volume: volume}); err != nil {
		s.conn.Close()
		return false
	}
	return true
}

func (s *soloistControl) transport(t media.Transport) func() bool {
	return func() bool {
		if !s.active.Load() {
			return false
		}
		switch t {
		case media.TransportPlay:
			return s.send("play", nil)
		case media.TransportPause, media.TransportStop:
			return s.send("pause", nil)
		case media.TransportNext:
			return s.send("skip_next", nil)
		case media.TransportPrevious:
			return s.send("skip_prev", nil)
		}
		return false
	}
}

func (s *soloistControl) inactive() {
	if !s.active.Swap(false) {
		return
	}
	s.playing.Store(false)
	s.end()
	s.track("", "", "", "")
	clear(s.volume.sent)
}

func (s *soloistControl) event(e soloistEvent, now time.Time) {
	switch e.Type {
	case "auth_state", "device_changed":
		if e.LoggedIn != nil {
			soloistSignedIn.Store(*e.LoggedIn)
		}
		if e.LoggedIn != nil && !*e.LoggedIn || e.Active != nil && !*e.Active {
			s.inactive()
			return
		}
		if e.Active != nil && *e.Active && !s.active.Swap(true) {
			// A restored Spotify slider may still hold its value from another
			// speaker. Start with the device's level and ignore startup events.
			s.volume.readyAt = now.Add(connectQuiet)
			s.volume.tell(s.volume.device(), now)
			s.send("get_state", nil)
		}
	case "playback_state", "track_changed", "playback_changed":
		if !s.active.Load() {
			return
		}
		if e.Item != nil {
			s.track(e.Item.track())
		}
		switch e.Status {
		case "playing":
			if !s.playing.Swap(true) {
				s.starts.start()
				s.pause(false)
			}
		case "paused":
			s.playing.Store(false)
			s.pause(true)
		case "stopped", "idle":
			s.playing.Store(false)
			s.end()
			s.track("", "", "", "")
		}
	case "volume_changed":
		if s.active.Load() && e.Volume != nil {
			s.volume.heard(*e.Volume, now)
		}
	}
}

func (s *soloistControl) run(ctx context.Context, dataDir string) error {
	state, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer state.Close()
	dialer := websocket.Dialer{HandshakeTimeout: time.Second}
	var conn *websocket.Conn
	err = waitSoloist(ctx, func(ctx context.Context) bool {
		endpoint := soloistEndpoint(state)
		if endpoint == "" {
			return false
		}
		var response *http.Response
		conn, response, _ = dialer.DialContext(ctx, endpoint, nil)
		if response != nil {
			response.Body.Close()
		}
		return conn != nil
	})
	if err != nil {
		return errors.New("Soloist's loopback WebSocket did not become ready")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetReadLimit(1 << 20)
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()
	defer func() {
		soloistSignedIn.Store(false)
		s.inactive()
		s.mu.Lock()
		s.conn = nil
		s.mu.Unlock()
	}()
	media.ReceiverControl(home.SpotifyName, s.transport)
	defer media.ReceiverControl(home.SpotifyName, nil)

	levels := make(chan struct{}, 1)
	defer media.Get().OnLevel.Listen(func(int) {
		select {
		case levels <- struct{}{}:
		default:
		}
	})()
	events := make(chan soloistEvent)
	readDone := make(chan struct{})
	readCtx, cancel := context.WithCancel(ctx)
	go func() {
		defer close(readDone)
		defer close(events)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var event soloistEvent
			if json.Unmarshal(data, &event) == nil {
				select {
				case events <- event:
				case <-readCtx.Done():
					return
				}
			}
		}
	}()
	defer func() { cancel(); conn.Close(); <-readDone }()
	s.send("get_state", nil)
	settle := time.NewTicker(250 * time.Millisecond)
	defer settle.Stop()
	for {
		select {
		case e, ok := <-events:
			if !ok {
				return errors.New("Soloist's loopback WebSocket closed")
			}
			s.event(e, time.Now())
		case <-levels:
			if step := s.volume.device(); s.active.Load() && step != s.volume.shown {
				s.volume.tell(step, time.Now())
			}
		case <-settle.C:
			if s.active.Load() && !s.volume.readyAt.IsZero() && !time.Now().Before(s.volume.readyAt) {
				s.volume.readyAt = time.Time{}
				s.volume.tell(s.volume.device(), time.Now())
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
