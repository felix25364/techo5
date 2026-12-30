package setup

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/HuskerMinion/techo5/echod/internal/feature/streaming"
)

type fakeSoloistSetup struct {
	key    string
	forget bool
}

func (f *fakeSoloistSetup) InstallSoloist(context.Context) error { return nil }

func (f *fakeSoloistSetup) SetSoloistAPIKey(_ context.Context, key string) error {
	f.key = key
	return errors.New("the child accidentally repeated " + key)
}

func (f *fakeSoloistSetup) ForgetSoloist(confirmed bool) error {
	f.forget = confirmed
	return nil
}

func TestSoloistWebKeyRequiresSecureTransportAndNeverEchoes(t *testing.T) {
	secret := "test-key-not-a-spotify-credential"
	for _, secure := range []bool{false, true} {
		body := url.Values{"api_key": {secret}}.Encode()
		r := httptest.NewRequest(http.MethodPost, "/setup/soloist", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if secure {
			r.TLS = &tls.ConnectionState{}
		}
		fake := new(fakeSoloistSetup)
		w := httptest.NewRecorder()
		finishSoloist(w, r, "key", fake)
		if !secure {
			if w.Code != http.StatusForbidden || fake.key != "" {
				t.Fatalf("plain HTTP provisioned a key, status %d", w.Code)
			}
		} else if w.Code != http.StatusSeeOther || fake.key != secret {
			t.Fatalf("secure POST did not provision, status %d", w.Code)
		}
		if strings.Contains(w.Body.String(), secret) || strings.Contains(w.Header().Get("Location"), secret) {
			t.Fatal("API key was echoed in the web response")
		}
	}
}

func TestSoloistSetupFieldsFollowStatusAndProtectedTransport(t *testing.T) {
	w := httptest.NewRecorder()
	soloistSettings(t.Context(), w, "token", streaming.SoloistStatus{SupportAvailable: true})
	if !strings.Contains(w.Body.String(), `value="install"`) || strings.Contains(w.Body.String(), `name="api_key"`) {
		t.Fatal("first-time setup displayed the wrong forms")
	}
	w = httptest.NewRecorder()
	ctx := context.WithValue(t.Context(), keyPasteKey{}, true)
	soloistSettings(ctx, w, "token", streaming.SoloistStatus{Installed: true, Version: "2.1.1.22", KeySaved: true, HasState: true})
	body := w.Body.String()
	for _, want := range []string{`value="update"`, `name="api_key" type="password"`, `name="understood"`, "2.1.1.22"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
}
