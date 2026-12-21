//go:build !dot && !spot && !panel

package setup

import (
	"fmt"
	"html"
	"log/slog"
	"net/http"

	"github.com/HuskerMinion/techo5/echod/internal/feature/ytapp"
)

// Web setup controls for the standalone YouTube app (rendered inside the YouTube card on the
// Screen tab): toggle, signed-in profile list with Remove, and optional custom Google TV OAuth
// credentials fallback. Fork-only (FORK.md).

func init() {
	saves["ytapp"] = saveYTApp
	saves["ytapp-remove"] = removeYTAppProfile
	saves["ytapp-oauth"] = saveYTAppOAuth
	tabFor["ytapp"], tabFor["ytapp-remove"], tabFor["ytapp-oauth"] = "screen", "screen", "screen"
	sectionFor["ytapp"], sectionFor["ytapp-remove"], sectionFor["ytapp-oauth"] = "ytcast", "ytcast", "ytcast"
	stashSecret["client_secret"] = true
}

func ytappSetupBlock(w http.ResponseWriter, token string) {
	on := ytapp.Enabled()
	checked := ""
	if on {
		checked = " checked"
	}
	fmt.Fprint(w, `<hr style="margin:1.2em 0;opacity:.25">`)
	fmt.Fprintf(w, `<h4 style="margin:.4em 0">%s</h4>`, tr("web_ytapp_heading"))
	fmt.Fprintf(w, `<p class="note">%s</p>`, tr("web_ytapp_note"))
	fmt.Fprint(w, `<form method="post" action="/setup/save">`)
	hidden(w, token, "ytapp")
	fmt.Fprintf(w, `<p><label><input type="checkbox" name="ytapp_on" value="yes" style="width:auto"%s> %s</label></p>`, checked, tr("web_ytapp_on"))
	fmt.Fprintf(w, `<p><button type="submit">%s</button></p></form>`, tr("web_save"))

	profiles := ytapp.Get().Profiles()
	if len(profiles) > 0 {
		fmt.Fprintf(w, `<p class="note">%s</p>`, tr("web_ytapp_profiles"))
		for _, p := range profiles {
			tag := ""
			if p.Active {
				tag = " (" + tr("ytapp_active") + ")"
			}
			fmt.Fprint(w, `<form method="post" action="/setup/save" style="display:flex;align-items:center;gap:.6em;margin:.35em 0">`)
			hidden(w, token, "ytapp-remove")
			fmt.Fprintf(w, `<input type="hidden" name="id" value="%s">`, html.EscapeString(p.ID))
			fmt.Fprintf(w, `<span>%s%s</span>`, html.EscapeString(p.Name), html.EscapeString(tag))
			fmt.Fprintf(w, `<button type="submit">%s</button></form>`, tr("ytapp_remove"))
		}
	}

	customNote := tr("web_ytapp_oauth_auto")
	if ytapp.Get().HasCustomOAuth() {
		customNote = tr("web_ytapp_oauth_custom")
	}
	fmt.Fprintf(w, `<details style="margin-top:.8em"><summary>%s (%s)</summary>`, tr("web_ytapp_oauth_summary"), customNote)
	fmt.Fprint(w, `<form method="post" action="/setup/save">`)
	hidden(w, token, "ytapp-oauth")
	fmt.Fprintf(w, `<p class="note">%s</p>`, tr("web_ytapp_oauth_note"))
	fmt.Fprintf(w, `<p><label>%s<input type="text" name="client_id" autocomplete="off" placeholder="...apps.googleusercontent.com"></label></p>`, tr("web_ytapp_client_id"))
	fmt.Fprint(w, secretField("ytapp_client_secret", tr("web_ytapp_client_secret"), "client_secret", ytapp.Get().HasCustomOAuth(), ""))
	fmt.Fprintf(w, `<p><button type="submit">%s</button></p></form></details>`, tr("web_save"))
}

func saveYTApp(r *http.Request) string {
	on := r.PostFormValue("ytapp_on") == "yes"
	if err := ytapp.Get().SetEnabled(on); err != nil {
		return tr("web_ytapp_save_failed")
	}
	slog.Info("setup page: youtube app set", "on", on)
	return ""
}

func removeYTAppProfile(r *http.Request) string {
	id := r.PostFormValue("id")
	if err := ytapp.Get().RemoveProfile(id); err != nil {
		return tr("web_ytapp_save_failed")
	}
	return ""
}

func saveYTAppOAuth(r *http.Request) string {
	cid := r.PostFormValue("client_id")
	csec := r.PostFormValue("client_secret")
	if err := ytapp.Get().SetCustomOAuth(cid, csec); err != nil {
		return tr("web_ytapp_save_failed")
	}
	slog.Info("setup page: youtube app custom oauth updated", "custom", cid != "" && csec != "")
	return ""
}
