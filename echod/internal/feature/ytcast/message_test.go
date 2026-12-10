//go:build !dot && !panel

package ytcast

import (
	"strings"
	"testing"
)

// A bind's answer: chunks, each its length then an array of messages, as YouTube sends them; the
// session's ids, and a phone's message with its fields as strings.
func TestParseChunks(t *testing.T) {
	body := "73\n[[0,[\"c\",\"SID-1\",\"\",8]]\n,[1,[\"S\",\"GSESSION-1\"]]\n,[2,[\"noop\"]]\n]\n" +
		"90\n[[3,[\"setPlaylist\",{\"videoId\":\"abcdefghijk\",\"currentTime\":\"12\",\"index\":3,\"videoIds\":\"x,y\"}]]]\n"
	msgs, err := parse(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("parsed %d messages: %+v", len(msgs), msgs)
	}
	s := &session{}
	s.take(msgs)
	if s.sid != "SID-1" || s.gsid != "GSESSION-1" || s.aid != 3 {
		t.Fatalf("session ids %q %q aid %d", s.sid, s.gsid, s.aid)
	}
	f := msgs[3].fields()
	if msgs[3].name != "setPlaylist" || f["videoId"] != "abcdefghijk" || f["currentTime"] != "12" || f["index"] != "3" {
		t.Fatalf("setPlaylist = %q %v", msgs[3].name, f)
	}
}

// A message that is not one is passed over, not the end of the poll.
func TestParseSkipsWhatIsNotAMessage(t *testing.T) {
	msgs, err := parse(strings.NewReader("10\n[[\"x\"],[4,[\"pause\"]],[5,[]]]\n"))
	if err != nil || len(msgs) != 1 || msgs[0].name != "pause" || msgs[0].aid != 4 {
		t.Fatalf("parse = %+v, %v", msgs, err)
	}
}

func TestSearch(t *testing.T) {
	st, ok := search([]byte("M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: urn:dial-multiscreen-org:service:dial:1\r\n\r\n"))
	if !ok || st != dialST {
		t.Fatalf("search = %q, %v", st, ok)
	}
	if _, ok := search([]byte("NOTIFY * HTTP/1.1\r\nNT: x\r\n\r\n")); ok {
		t.Fatal("a NOTIFY taken for a search")
	}
}
