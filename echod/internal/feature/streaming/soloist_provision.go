package streaming

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	esphome "github.com/ygelfand/go-esphome-device"
	"golang.org/x/sys/unix"

	"github.com/HuskerMinion/techo5/echod/internal/feature/security"
	"github.com/HuskerMinion/techo5/echod/internal/lib/rootonly"
)

const soloistKeyMost = 4096
const soloistKeyMarker = ".techo5-key-saved"

var soloistSignedIn atomic.Bool

func (f *Feature) Actions() []*esphome.Action {
	if !SoloistSupported() {
		return nil
	}
	return []*esphome.Action{{
		Name:    "soloist_set_api_key",
		Answers: true,
		Args:    []esphome.Arg{{Name: "api_key", Type: esphome.ArgString}},
		Run: func(c esphome.Call) (any, error) {
			if !security.Encrypted() {
				return nil, errors.New("set a device API encryption key before sending a Spotify API key")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			if err := f.SetSoloistAPIKey(ctx, c.String("api_key")); err != nil {
				return nil, err
			}
			return map[string]bool{"saved": true}, nil
		},
	}}
}

// The owner operations and settle share a lock. Account files can only be
// copied or replaced after the old receiver has closed them.
func (f *Feature) withSoloistStopped(operation func() error) error {
	if !SoloistSupported() {
		return errors.New("Soloist requires Linux ARMv7")
	}
	if !f.soloistOp.TryLock() {
		return errors.New("another Soloist operation is in progress; try again shortly")
	}
	defer f.soloistOp.Unlock()
	f.mu.Lock()
	running := f.wanted.soloist() && f.running != nil
	f.mu.Unlock()
	if running {
		f.stop()
		defer func() {
			select {
			case f.wake <- struct{}{}:
			default:
			}
		}()
	}
	return operation()
}

func validateSoloistAPIKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	if len(key) == 0 || len(key) > soloistKeyMost || strings.ContainsFunc(key, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return "", errors.New("enter one Spotify Soloist API key")
	}
	return key, nil
}

func (f *Feature) SetSoloistAPIKey(ctx context.Context, key string) error {
	key, err := validateSoloistAPIKey(key)
	if err != nil {
		return err
	}
	return f.withSoloistStopped(func() error {
		base := soloistDir()
		if err := checkSoloistRuntime(base); err != nil {
			return err
		}
		cred := receiverCred()
		if cred == nil || !rootonly.MkdirAll(runDir, 0o755) {
			return errors.New("the private Soloist setup directories are unavailable")
		}
		dir, err := os.MkdirTemp(runDir, "soloist-")
		if err != nil {
			return errors.New("could not prepare Soloist setup in RAM")
		}
		defer os.RemoveAll(dir)
		rt, err := unpackSoloist(ctx, filepath.Join(base, "runtime.tar.gz"), dir, cred)
		if err != nil {
			return err
		}
		return provisionSoloist(base, cred, func(stage string) error {
			rt.state = stage
			return runSoloistKeySetup(ctx, rt.program("soloist", "setup-api-key", "--data-dir", stage), key)
		})
	})
}

func runSoloistKeySetup(ctx context.Context, p program, key string) error {
	p.stdin = strings.NewReader(key + "\n")
	// The official setup command may include a key in its output.
	p.privateOutput = io.Discard
	if err := runProgram(ctx, p); err != nil {
		if ctx.Err() != nil {
			return errors.New("Soloist API key setup timed out or was canceled")
		}
		return errors.New("Soloist rejected the API key or could not save it")
	}
	return nil
}

// provisionSoloist prepares a complete replacement on the same filesystem.
// The original login and key stay intact if setup fails or is interrupted.
func provisionSoloist(base string, cred *syscall.Credential, setup func(string) error) error {
	state := filepath.Join(base, "state")
	stage, err := os.MkdirTemp(base, ".state-")
	if err != nil {
		return errors.New("could not stage private Soloist credentials")
	}
	defer os.RemoveAll(stage)
	existing := false
	if st, err := os.Lstat(state); err == nil {
		if !st.IsDir() || st.Mode().Perm() != 0o700 {
			return errors.New("Soloist account state is not a private directory")
		}
		existing = true
		if err := copySoloistState(state, stage); err != nil {
			return errors.New("could not preserve the current Spotify account state")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("could not check existing Spotify credentials")
	}
	if err := os.WriteFile(filepath.Join(stage, soloistKeyMarker), nil, 0o600); err != nil {
		return errors.New("could not stage Soloist authorization")
	}
	if err := secureSoloistState(stage, cred); err != nil {
		return errors.New("could not protect the staged Soloist credentials")
	}
	if err := setup(stage); err != nil {
		return err
	}
	if err := secureSoloistState(stage, nil); err != nil {
		return errors.New("could not protect the new Soloist credentials")
	}

	if existing {
		err = unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, state, unix.RENAME_EXCHANGE)
	} else {
		err = unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, state, unix.RENAME_NOREPLACE)
	}
	if err != nil {
		return errors.New("could not replace Soloist credentials; the previous state was preserved")
	}
	return nil
}

// Use file descriptors inside the staged directory. Setup runs as the
// streaming user, so a link in its output must never direct a root chmod
// or chown outside the staged credentials.
func secureSoloistState(path string, cred *syscall.Credential) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && !d.Type().IsRegular() {
			return errors.New("unexpected file in Soloist state")
		}
		file, err := root.OpenFile(name, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		defer file.Close()
		st, err := file.Stat()
		if err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if st.IsDir() {
			mode = 0o700
		} else if !st.Mode().IsRegular() {
			return errors.New("unexpected file in Soloist state")
		}
		if err := file.Chmod(mode); err != nil {
			return err
		}
		if cred != nil {
			return file.Chown(int(cred.Uid), int(cred.Gid))
		}
		return nil
	})
}

func copySoloistState(src, dst string) error {
	root, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer root.Close()
	var remaining int64 = 8 << 20
	return fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if name == "cache" && d.IsDir() {
			return fs.SkipDir
		}
		target := filepath.Join(dst, name)
		if d.IsDir() {
			return os.Mkdir(target, 0o700)
		}
		switch name {
		case "ws.port", "ws.addr", "soloist.pid":
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("unexpected file in Soloist state")
		}
		file, err := root.OpenFile(name, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		defer file.Close()
		st, err := file.Stat()
		if err != nil || !st.Mode().IsRegular() || st.Size() > remaining {
			return errors.New("cannot copy Soloist account file")
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		n, copyErr := io.Copy(out, io.LimitReader(file, remaining+1))
		remaining -= n
		closeErr := out.Close()
		if remaining < 0 {
			return errors.New("Soloist account state is too large")
		}
		return errors.Join(copyErr, closeErr)
	})
}

func (f *Feature) ForgetSoloist(confirmed bool) error {
	if !confirmed {
		return errors.New("confirm that you want to forget the Spotify account")
	}
	return f.withSoloistStopped(func() error { return removeSoloistState(soloistDir()) })
}

func removeSoloistState(base string) error {
	if !rootonly.Dir(base) {
		return errors.New("the private Soloist directory is unavailable")
	}
	if err := sweepSoloistStaging(base); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(base, "state")); err != nil {
		return errors.New("could not forget the Spotify account")
	}
	return nil
}

// Remove staging copies left by a daemon or power failure. Called only with
// the supervisor's operation lock held, or before it first starts.
func sweepSoloistStaging(base string) error {
	if !rootonly.Dir(base) {
		return nil
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return errors.New("could not check for staged Soloist state")
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".state-") || strings.HasPrefix(entry.Name(), ".runtime-") {
			if err := os.RemoveAll(filepath.Join(base, entry.Name())); err != nil {
				return errors.New("could not remove staged Soloist state")
			}
		}
	}
	return nil
}

type SoloistStatus struct {
	Installed, SupportAvailable, KeySaved, HasState, SignedIn bool
	Version                                                   string
}

func GetSoloistStatus() SoloistStatus {
	base := soloistDir()
	status := SoloistStatus{
		Installed:        checkSoloistRuntime(base) == nil,
		SupportAvailable: len(soloistSupportArchive) > 0 || rootonly.File(soloistSupportPath),
		SignedIn:         soloistSignedIn.Load(),
	}
	if rootonly.Dir(base) {
		state := filepath.Join(base, "state")
		if st, err := os.Lstat(state); err == nil && st.IsDir() && st.Mode().Perm() == 0o700 {
			files, _ := os.ReadDir(state)
			for _, entry := range files {
				switch entry.Name() {
				case "ws.port", "ws.addr", "soloist.pid":
				default:
					status.HasState = true
				}
			}
			if mark, err := os.Lstat(filepath.Join(state, soloistKeyMarker)); err == nil && mark.Mode().IsRegular() {
				status.KeySaved = true
			}
		}
		status.Version = installedSoloistVersion(base)
	}
	return status
}
