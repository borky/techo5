//go:build !dot && !spot && !panel

package display

import (
	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/ytapp"
	"github.com/HuskerMinion/techo5/echod/internal/lib/safe"
)

// On-device Settings rows for the standalone YouTube app (under Settings -> Connections, right
// after Cast). Off by default; turning it on adds the YouTube tab to the right-edge Drawer.
// All YouTube-specific options (accounts, Cast behavior, AdBlock, SponsorBlock, DeArrow) live
// inside the YouTube app's modular Options menu (ytapp_options_fork.go).

func ytappSettingsRows() []settingRow {
	on := ytapp.Enabled()
	sub := tr("ui_off")
	if on {
		if !config.Get().Video.On {
			sub = tr("ytapp_needs_video")
		} else {
			sub = tr("ytapp_on_sub")
		}
	}
	rows := []settingRow{{
		id:    "ytapp",
		label: tr("ytapp_title"),
		sub:   sub,
		kind:  ctlToggle,
		on:    on,
	}}
	if !on {
		return rows
	}
	return append(rows, settingRow{
		id:     "ytapp_open",
		label:  tr("ytapp_open"),
		sub:    tr("ytapp_open_sub"),
		kind:   ctlButton,
		button: tr("ytapp_btn_open"),
	})
}

func (d *Display) ytappRowTap(id string) {
	switch id {
	case "ytapp":
		next := !ytapp.Enabled()
		safe.Go("youtube app toggle", func() {
			_ = ytapp.Get().SetEnabled(next)
			if !next {
				d.closeYouTube()
			}
			d.wake()
		})
	case "ytapp_open":
		d.closeSheet()
		d.openYouTube()
	}
}

func ytappDrawerTabEnabled() bool {
	return ytapp.Enabled()
}
