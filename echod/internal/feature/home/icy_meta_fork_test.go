package home

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/config"
	"github.com/HuskerMinion/techo5/echod/internal/feature/media"
	"github.com/HuskerMinion/techo5/echod/internal/lib/radiobrowser"
	"github.com/HuskerMinion/techo5/echod/internal/lib/radiometa"
)

func TestRefreshMetaUsesInlineICYMetadata(t *testing.T) {
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	wasLive, wasMeta := mediaLive, mediaStreamMeta
	t.Cleanup(func() { mediaLive, mediaStreamMeta = wasLive, wasMeta })

	mediaLive = func() bool { return true }
	curICY := media.StreamMeta{Artist: "Boards of Canada", Title: "Roygbiv"}
	mediaStreamMeta = func() media.StreamMeta { return curICY }

	f := &Feature{metaPoke: make(chan struct{}, 1)}
	f.buildRadioSensors()
	// Pre-populate station as already resolved with no external service ID so refreshMeta does not
	// hit the network, and verify ICY metadata populates and updates Now Playing.
	f.urlName = "Custom Synth Radio"
	f.meta = meta{station: "Custom Synth Radio"}

	f.refreshMeta(context.Background())
	if f.meta.now.Artist != "Boards of Canada" || f.meta.now.Title != "Roygbiv" || !f.meta.st.Music || !f.meta.fromICY {
		t.Fatalf("after first ICY update: meta = %+v", f.meta)
	}

	curICY = media.StreamMeta{Artist: "Tycho", Title: "Awake"}
	f.refreshMeta(context.Background())
	if f.meta.now.Artist != "Tycho" || f.meta.now.Title != "Awake" {
		t.Fatalf("after second ICY update: meta = %+v", f.meta)
	}

	curICY = media.StreamMeta{}
	f.refreshMeta(context.Background())
	if f.meta.now.Title != "" || f.meta.now.Artist != "" || f.meta.fromICY {
		t.Fatalf("after cleared ICY update: meta = %+v", f.meta)
	}
}

// When a station is known to radiometa (st.ID != "") and radiometa.Playing fails or was polled
// recently, ICY titles must continue to update rather than sticking on the first ICY title.
func TestRefreshMetaICYUpdatesWhenServiceFailsOrSkipsPoll(t *testing.T) {
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	wasLive, wasMeta := mediaLive, mediaStreamMeta
	t.Cleanup(func() { mediaLive, mediaStreamMeta = wasLive, wasMeta })

	mediaLive = func() bool { return true }
	curICY := media.StreamMeta{Artist: "Band 1", Title: "One"}
	mediaStreamMeta = func() media.StreamMeta { return curICY }

	f := &Feature{metaPoke: make(chan struct{}, 1)}
	f.buildRadioSensors()
	f.urlName = "Known Station"
	// Unknown service returns an error from radiometa.Playing immediately without hitting the network.
	f.meta = meta{
		station: "Known Station",
		st:      radiometa.Station{Service: "unknown-test-service", ID: "123", Name: "Known Station", Music: true},
	}

	f.refreshMeta(context.Background())
	if f.meta.now.Title != "One" || !f.meta.fromICY {
		t.Fatalf("first ICY title with failing service: %+v", f.meta)
	}

	// ICY changes within metaEvery: must update immediately without re-polling service.
	curICY = media.StreamMeta{Artist: "Band 2", Title: "Two"}
	f.refreshMeta(context.Background())
	if f.meta.now.Title != "Two" || f.meta.now.Artist != "Band 2" || !f.meta.fromICY {
		t.Fatalf("second ICY title within metaEvery stuck: %+v", f.meta)
	}

	// Force next poll just under metaEvery (e.g. 14s, simulating a 15s tick after a 1s HTTP poll):
	// must still re-poll (not wait 30s) and update ICY title to "Three".
	f.meta.polledAt = time.Now().Add(-(metaEvery - time.Second))
	prevPolledAt := f.meta.polledAt
	curICY = media.StreamMeta{Artist: "Band 3", Title: "Three"}
	f.refreshMeta(context.Background())
	if !f.meta.polledAt.After(prevPolledAt) {
		t.Fatalf("expected service re-poll at metaEvery-1s, but polledAt did not advance")
	}
	if f.meta.now.Title != "Three" || f.meta.now.Artist != "Band 3" || !f.meta.fromICY {
		t.Fatalf("third ICY title after failing service poll stuck: %+v", f.meta)
	}
}

// When the external metadata service returned a song earlier and then begins failing (outage),
// fresh inline ICY titles must replace the stale service song both on the failing poll and on
// subsequent ICY pokes between polls.
func TestRefreshMetaICYOverridesStaleServiceTitleOnOutage(t *testing.T) {
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	wasLive, wasMeta := mediaLive, mediaStreamMeta
	t.Cleanup(func() { mediaLive, mediaStreamMeta = wasLive, wasMeta })

	mediaLive = func() bool { return true }
	curICY := media.StreamMeta{Artist: "Live Band", Title: "Fresh ICY"}
	mediaStreamMeta = func() media.StreamMeta { return curICY }

	f := &Feature{metaPoke: make(chan struct{}, 1)}
	f.buildRadioSensors()
	f.urlName = "Outage Station"
	// Simulate an earlier successful service poll (fromICY == false) whose cache is now due for a
	// re-poll; "unknown-test-service" makes radiometa.Playing return an error immediately.
	f.meta = meta{
		station:  "Outage Station",
		st:       radiometa.Station{Service: "unknown-test-service", ID: "456", Name: "Outage Station", Music: true},
		now:      radiometa.Now{Title: "Old Service Song", Artist: "Old Artist", Art: "https://example.invalid/old.jpg"},
		polledAt: time.Now().Add(-metaEvery),
	}

	f.refreshMeta(context.Background())
	if f.meta.now.Title != "Fresh ICY" || f.meta.now.Artist != "Live Band" || f.meta.now.Art != "" || !f.meta.fromICY || !f.meta.pollFailed {
		t.Fatalf("stale service title hid ICY during outage: %+v", f.meta)
	}

	// ICY poke between polls must continue updating without waiting for the next service poll.
	curICY = media.StreamMeta{Artist: "Live Band 2", Title: "Next ICY"}
	f.refreshMeta(context.Background())
	if f.meta.now.Title != "Next ICY" || f.meta.now.Artist != "Live Band 2" || !f.meta.fromICY {
		t.Fatalf("ICY poke during outage did not update: %+v", f.meta)
	}

	// Also verify the case where the service fails while ICY is empty, and an ICY title arrives
	// shortly afterward (between polls).
	curICY = media.StreamMeta{}
	f.meta = meta{
		station:  "Outage Station",
		st:       radiometa.Station{Service: "unknown-test-service", ID: "456", Name: "Outage Station", Music: true},
		now:      radiometa.Now{Title: "Old Service Song", Artist: "Old Artist"},
		polledAt: time.Now().Add(-metaEvery),
	}
	f.refreshMeta(context.Background())
	if f.meta.now.Title != "Old Service Song" || !f.meta.pollFailed || f.meta.fromICY {
		t.Fatalf("failing poll with empty ICY should keep previous song and record pollFailed: %+v", f.meta)
	}
	curICY = media.StreamMeta{Artist: "Arrived Later", Title: "Late ICY"}
	f.refreshMeta(context.Background())
	if f.meta.now.Title != "Late ICY" || f.meta.now.Artist != "Arrived Later" || !f.meta.fromICY {
		t.Fatalf("late ICY poke after failed service poll stayed hidden behind stale song: %+v", f.meta)
	}
}

func TestDirectStationsAcceptsNativeOggOpusFLACWithoutExternalDecoder(t *testing.T) {
	config.Use(filepath.Join(t.TempDir(), "state.json"))
	prevExt := media.SetExternalDecoder(nil)
	t.Cleanup(func() { media.SetExternalDecoder(prevExt) })

	wasSearch := searchStations
	searchStations = func(_ context.Context, _ radiobrowser.Query) ([]radiobrowser.Station, error) {
		return []radiobrowser.Station{
			{Name: "MP3 FM", URL: "https://203.0.113.1/a.mp3", Codec: "MP3"},
			{Name: "Ogg Radio", URL: "https://203.0.113.2/b.ogg", Codec: "OGG"},
			{Name: "Opus Live", URL: "https://203.0.113.3/c.opus", Codec: "OPUS"},
			{Name: "FLAC HiFi", URL: "https://203.0.113.4/d.flac", Codec: "FLAC"},
			{Name: "AAC Pop", URL: "https://203.0.113.5/e.aac", Codec: "AAC"},
		}, nil
	}
	t.Cleanup(func() { searchStations = wasSearch })

	got, err := directStations(config.RadioPopular, config.Place{Name: "Test", Lat: 40, Lon: -96, Country: "US"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d stations (%+v), want 4 (MP3, OGG, OPUS, FLAC; excluding AAC)", len(got), got)
	}
	for _, s := range got {
		if s.Name == "AAC Pop" {
			t.Errorf("AAC station was included without external decoder or library")
		}
	}
}
