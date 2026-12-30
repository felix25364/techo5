package setup

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/streaming"
)

func init() { routes["/setup/soloist"] = (*Feature).saveSoloist }

func soloistSettings(ctx context.Context, w http.ResponseWriter, token string, status streaming.SoloistStatus) {
	switch {
	case status.Installed && status.Version != "":
		fmt.Fprintf(w, `<p class="note">%s</p>`, trf("web_soloist_version_s", html.EscapeString(status.Version)))
	case status.Installed:
		fmt.Fprintf(w, `<p class="note">%s</p>`, tr("web_soloist_installed"))
	default:
		fmt.Fprintf(w, `<p class="note">%s</p>`, tr("web_soloist_missing"))
	}
	form := func(what string) {
		fmt.Fprint(w, `<form method="post" action="/setup/soloist">`)
		hidden(w, token, what)
	}
	switch {
	case status.Installed:
		form("update")
		fmt.Fprintf(w, `<p><button type="submit">%s</button></p></form>`, tr("web_soloist_update"))
	case status.SupportAvailable:
		form("install")
		fmt.Fprintf(w, `<p><button type="submit">%s</button></p></form>`, tr("web_soloist_install"))
	default:
		fmt.Fprintf(w, `<p class="note">%s</p>`, tr("web_soloist_support_missing"))
	}

	if status.SignedIn {
		fmt.Fprintf(w, `<p class="note">%s</p>`, tr("web_soloist_signed_in"))
	} else if status.KeySaved {
		fmt.Fprintf(w, `<p class="note">%s</p>`, tr("web_soloist_key_saved"))
	} else if status.HasState {
		fmt.Fprintf(w, `<p class="note">%s</p>`, tr("web_soloist_existing"))
	} else {
		fmt.Fprintf(w, `<p class="note">%s</p>`, tr("web_soloist_no_key"))
	}
	pasteOK, _ := ctx.Value(keyPasteKey{}).(bool)
	if status.Installed && pasteOK {
		form("key")
		fmt.Fprintf(w, `<p><label for="soloist-api-key">%s</label>
	 <input id="soloist-api-key" name="api_key" type="password" maxlength="4096" autocomplete="new-password" required></p>
	 <p><button type="submit">%s</button></p></form>`, tr("web_soloist_api_key"), tr("web_soloist_save_key"))
	} else if status.Installed {
		fmt.Fprintf(w, `<p class="note">%s</p>`, tr("web_soloist_secure_key"))
	}
	if status.HasState {
		form("forget")
		fmt.Fprintf(w, `<p><label><input type="checkbox" name="understood" value="yes" style="width:auto" required> %s</label></p>
	 <p><button type="submit">%s</button></p></form>`, tr("web_soloist_forget_confirm"), tr("web_soloist_forget"))
	}
}

// Unlike regular setup forms, a failed secret submission is never saved for
// redisplay or passed to the multi-device settings copier.
func (f *Feature) saveSoloist(w http.ResponseWriter, r *http.Request) {
	token, in := f.session(r)
	if !in {
		notLetIn(w)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, tr("web_page_post_to_save"), http.StatusMethodNotAllowed)
		return
	}
	if !streaming.SoloistSupported() || config.Get().Streaming.Backend() != config.SpotifySoloist {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseForm(); err != nil {
		http.Error(w, tr("web_page_form_too_big"), http.StatusBadRequest)
		return
	}
	if !sameToken(r.PostFormValue("token"), token) {
		http.Error(w, tr("web_page_form_not_from_page"), http.StatusForbidden)
		return
	}
	if r.PostFormValue("api_key") != "" && !keyPasteOK(r) {
		http.Error(w, tr("web_soloist_secure_key"), http.StatusForbidden)
		return
	}
	finishSoloist(w, r, r.PostFormValue("what"), streaming.Get())
}

type soloistSetup interface {
	InstallSoloist(context.Context) error
	SetSoloistAPIKey(context.Context, string) error
	ForgetSoloist(bool) error
}

func finishSoloist(w http.ResponseWriter, r *http.Request, action string, backend soloistSetup) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	var err error
	done := "1"
	switch action {
	case "install", "update":
		err = backend.InstallSoloist(ctx)
	case "key":
		if !keyPasteOK(r) {
			http.Error(w, tr("web_soloist_secure_key"), http.StatusForbidden)
			return
		}
		key := r.PostFormValue("api_key")
		r.PostForm.Del("api_key")
		r.Form.Del("api_key")
		err = backend.SetSoloistAPIKey(ctx, key)
	case "forget":
		err = backend.ForgetSoloist(r.PostFormValue("understood") == "yes")
		done = "forgotten"
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		// The key action never returns a subordinate error containing process
		// output or the submitted value, even if its implementation changes.
		problem := err.Error()
		if action == "key" {
			problem = tr("web_soloist_key_failed")
		}
		http.Redirect(w, r, back("streaming", "problem", problem), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, back("streaming", "saved", done), http.StatusSeeOther)
}
