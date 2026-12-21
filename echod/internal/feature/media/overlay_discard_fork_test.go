package media

import "testing"

// DiscardOverNext removes an abandoned local-only ask immediately so a fast Home Assistant URL
// arriving for a renewed ask right behind it is never consumed and dropped by the old slot.
func TestDiscardOverNextDoesNotSwallowFastFallbackURL(t *testing.T) {
	p := &Player{}
	old := p.OverNext()
	fresh := p.OverNext()
	p.DiscardOverNext(old)

	p.overMu.Lock()
	if len(p.overAsks) != 1 || p.overAsks[0].token != fresh || p.overAsks[0].dropped {
		p.overMu.Unlock()
		t.Fatalf("overAsks after DiscardOverNext = %+v, want only active token %d", p.overAsks, fresh)
	}
	p.overMu.Unlock()
}
