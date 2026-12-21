//go:build !dot && !panel

package ytcast

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestLoungeStatusDeduplicatesUnchanged(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(old) })

	screen := &testScreen{}
	f, s := telling(t, screen)

	empty := message{name: "loungeStatus", args: []json.RawMessage{json.RawMessage(`{"devices":"[{\"type\":\"LOUNGE_SCREEN\"}]"}`)}}
	onePhone := message{name: "loungeStatus", args: []json.RawMessage{json.RawMessage(`{"devices":"[{\"type\":\"REMOTE_CONTROL\"}]"}`)}}
	onePhoneUI := message{name: "loungeStatus", args: []json.RawMessage{json.RawMessage(`{"devices":"[{\"type\":\"REMOTE_CONTROL\"}]","connectionEventDetails":"{\"ui\":\"true\"}"}`)}}

	s.handle(empty)
	s.handle(empty)
	s.handle(empty)
	if n := strings.Count(buf.String(), "ytcast: lounge"); n != 1 {
		t.Fatalf("repeated identical loungeStatus logged %d times, want 1:\n%s", n, buf.String())
	}

	// A new session (rebind) with identical status must still deduplicate.
	s2 := &session{f: f, out: make(chan []outgoing, 8)}
	s2.handle(empty)
	if n := strings.Count(buf.String(), "ytcast: lounge"); n != 1 {
		t.Fatalf("identical loungeStatus after rebind logged %d times, want 1:\n%s", n, buf.String())
	}

	// A real phone-count change logs immediately, and repeats (including across rebind) stay deduplicated.
	s2.handle(onePhone)
	s2.handle(onePhone)
	s3 := &session{f: f, out: make(chan []outgoing, 8)}
	s3.handle(onePhone)
	if n := strings.Count(buf.String(), "ytcast: lounge"); n != 2 {
		t.Fatalf("nonzero-phone change + repeat + rebind logged %d times, want 2:\n%s", n, buf.String())
	}

	// Diagnostic flag / key change with unchanged phone count MUST log immediately.
	s3.handle(onePhoneUI)
	s3.handle(onePhoneUI)
	if n := strings.Count(buf.String(), "ytcast: lounge"); n != 3 {
		t.Fatalf("diagnostic flag change with same phone count logged %d times, want 3:\n%s", n, buf.String())
	}
}
