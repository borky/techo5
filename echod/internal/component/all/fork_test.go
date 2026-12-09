package all

import "github.com/HuskerMinion/techo5/echod/internal/feature/video"

// The fork-only features' entities (fork.go), added here so that upstream's lists merge untouched.
func init() {
	if video.Here {
		registered = append(registered, "youtube_cast")
	}
}
