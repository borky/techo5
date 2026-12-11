//go:build !dot && !panel

package setup

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/ytcast"
)

// The YouTube cast card, on the Screen tab after Video: the receiver's two switches and its Forget
// phones, the same as Home Assistant's, so the receiver is set up without Home Assistant. Fork-only
// (FORK.md): it registers itself here, and page.go only draws it.

func init() {
	saves["ytcast"] = saveYTCast
	saves["ytcast-forget"] = forgetYTCast
	tabFor["ytcast"], tabFor["ytcast-forget"] = "screen", "screen"
	sectionFor["ytcast-forget"] = "ytcast"
	findKeywords["ytcast"] = []string{"youtube", "cast", "chromecast", "video"}
}

func ytcastSection(w http.ResponseWriter, token string) {
	on, stops := ytcast.On(), ytcast.StopsWithPhone()
	videos := config.Get().Video.On
	sectionOpen(w, "ytcast", tr("web_ytcast_title"), ytcastSummary(on, stops, videos)...)
	checked := func(b bool) string {
		if b {
			return " checked"
		}
		return ""
	}
	fmt.Fprint(w, `<form method="post" action="/setup/save">`)
	hidden(w, token, "ytcast")
	fmt.Fprintf(w, `<p class="note" style="margin-top:0">%s</p>`, tr("web_ytcast_note"))
	if on && !videos {
		fmt.Fprintf(w, `<p class="bad">%s</p>`, tr("web_ytcast_needs_video"))
	}
	fmt.Fprintf(w, `
	 <p><label><input type="checkbox" name="on" value="yes" style="width:auto"%s> %s</label></p>
	 <p><label><input type="checkbox" name="stops" value="yes" style="width:auto"%s> %s</label></p>
	 <p><button type="submit">%s</button></p></form>`,
		checked(on), tr("web_ytcast_on"), checked(stops), tr("web_ytcast_stops"), tr("web_save"))
	fmt.Fprint(w, `<form method="post" action="/setup/save">`)
	hidden(w, token, "ytcast-forget")
	fmt.Fprintf(w, `<p class="note">%s</p><p><button type="submit">%s</button></p></form>`,
		tr("web_ytcast_forget_note"), tr("web_ytcast_forget"))
	sectionClose(w)
}

// ytcastSummary is the line on the shut card: off, or on and whether the video stops with the phone,
// and that videos have to be on for it to play anything.
func ytcastSummary(on, stops, videos bool) []string {
	if !on {
		return []string{tr("web_off")}
	}
	out := []string{tr("web_on")}
	if stops {
		out = append(out, tr("web_ytcast_stops_on"))
	}
	if !videos {
		out = append(out, tr("web_ytcast_needs_video_short"))
	}
	return out
}

func saveYTCast(r *http.Request) string {
	on, stops := r.PostFormValue("on") == "yes", r.PostFormValue("stops") == "yes"
	f := ytcast.Get()
	if on != ytcast.On() {
		f.Set(on)
	}
	if stops != ytcast.StopsWithPhone() {
		f.SetStopsWithPhone(stops)
	}
	if ytcast.On() != on || ytcast.StopsWithPhone() != stops {
		return tr("web_ytcast_save_failed")
	}
	slog.Info("setup page: youtube cast set", "on", on, "stops_with_phone", stops)
	return ""
}

func forgetYTCast(*http.Request) string {
	ytcast.Get().Forget()
	slog.Info("setup page: youtube cast phones forgotten")
	return ""
}
