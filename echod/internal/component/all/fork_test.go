package all

import "github.com/HuskerMinion/techo5/echod/internal/feature/ytcast"

// The fork-only features' entities (fork.go), added here so that upstream's lists merge untouched.
func init() {
	if ytcast.Here {
		registered = append(registered, "youtube_cast", "youtube_cast_stops_with_phone", "youtube_cast_forget_phones")
	}
}
