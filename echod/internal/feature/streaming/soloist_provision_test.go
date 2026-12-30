package streaming

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/lib/rootonly"
)

func TestSoloistKeyUsesOnlyStdinAndSuppressesCommandOutput(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	key := "test-key-not-a-spotify-credential"
	for _, fail := range []bool{false, true} {
		script := `test "$#" -eq 0 || exit 2
IFS= read -r received || exit 3
printf '%s\n' "$received"
printf '%s\n' "$received" >&2
test "${#received}" -eq 33`
		if fail {
			script += "\nexit 1"
		}
		err := runSoloistKeySetup(t.Context(), program{path: "/bin/sh", args: []string{"-c", script}}, key)
		if (err != nil) != fail || err != nil && strings.Contains(err.Error(), key) {
			t.Fatalf("unexpected setup result (failure requested %t)", fail)
		}
	}
	if strings.Contains(logs.String(), key) {
		t.Fatal("Soloist setup output reached the daemon log")
	}
}

func TestSoloistAPIKeyValidation(t *testing.T) {
	for _, key := range []string{"", " ", "two keys", "key\nanother", "key\x00", strings.Repeat("x", soloistKeyMost+1)} {
		if _, err := validateSoloistAPIKey(key); err == nil {
			t.Fatal("invalid key was accepted")
		}
	}
	if key, err := validateSoloistAPIKey(" valid-token \r\n"); key != "valid-token" || err != nil {
		t.Fatal("single pasted key was not accepted")
	}
}

func TestSoloistProvisionReplaceAndForget(t *testing.T) {
	base := t.TempDir()
	oldOwner := rootonly.Owner
	rootonly.Owner = os.Getuid()
	t.Cleanup(func() { rootonly.Owner = oldOwner })
	state := filepath.Join(base, "state")
	keyFile := func(dir string) string { return filepath.Join(dir, "test-key") }
	loginFile := func(dir string) string { return filepath.Join(dir, "account") }
	check := func(path, want string) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("unexpected credentials at %s: %v", filepath.Base(path), err)
		}
	}
	if err := provisionSoloist(base, nil, func(stage string) error {
		if err := os.WriteFile(keyFile(stage), []byte("first"), 0o644); err != nil {
			return err
		}
		return os.WriteFile(loginFile(stage), []byte("existing login"), 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(keyFile(state))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatal("the key file was not protected")
	}
	if err := provisionSoloist(base, nil, func(stage string) error {
		_ = os.WriteFile(keyFile(stage), []byte("invalid"), 0o600)
		return errors.New("rejected by Soloist")
	}); err == nil {
		t.Fatal("failed setup reported success")
	}
	check(keyFile(state), "first")
	if err := provisionSoloist(base, nil, func(stage string) error {
		check(loginFile(stage), "existing login")
		return os.WriteFile(keyFile(stage), []byte("replacement"), 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	check(keyFile(state), "replacement")
	check(loginFile(state), "existing login")

	if err := new(Feature).ForgetSoloist(false); err == nil {
		t.Fatal("forget accepted without confirmation")
	}
	check(keyFile(state), "replacement")
	staged, err := os.MkdirTemp(base, ".state-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile(staged), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeSoloistState(base); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{state, staged} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("credentials remained after forgetting: %v", err)
		}
	}
}

func TestSoloistCredentialsSurviveBackendChangeAndDisable(t *testing.T) {
	config.Use(filepath.Join(t.TempDir(), "config.json"))
	dir := t.TempDir()
	oldDir := soloistDir
	soloistDir = func() string { return dir }
	t.Cleanup(func() { soloistDir = oldDir })
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(state, "account-placeholder")
	if err := os.WriteFile(saved, []byte("local fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := build()
	f.wanted = wanted{spotify: true, spotifyBackend: config.SpotifySoloist}
	if err := config.Set().Streaming().SpotifyBackend(config.SpotifyLibrespot); err != nil {
		t.Fatal(err)
	}
	if err := config.Set().Streaming().Spotify(true); err != nil {
		t.Fatal(err)
	}
	f.settle(t.Context())
	t.Cleanup(f.stop)
	if !f.wanted.librespot() {
		t.Fatal("backend did not switch to librespot")
	}
	if err := config.Set().Streaming().Spotify(false); err != nil {
		t.Fatal(err)
	}
	f.settle(t.Context())
	if _, err := os.Stat(saved); err != nil {
		t.Fatal("saved Soloist account did not survive the switch and disable")
	}
}
