//go:build !dot && !spot && !panel

package display

import (
	"bytes"
	"container/list"
	"context"
	"fmt"
	"image"
	_ "image/png"
	"io"
	"net/http"
	"sync"
	"time"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/HuskerMinion/techo5/echod/internal/lib/fastjpeg"
	"github.com/HuskerMinion/techo5/echod/internal/lib/netguard"
	"github.com/HuskerMinion/techo5/echod/internal/lib/picscale"
	"github.com/HuskerMinion/techo5/echod/internal/lib/tlsskip"
)

// Bounded LRU cache for YouTube 16:9 video thumbnails and circular profile avatars.
// Modeled on library_pictures.go so rendering never blocks on network fetches and RAM stays
// strictly bounded on 1–2 GB Echo Show devices.

const (
	ytPicsMost    = 120
	ytPicsBytes   = 16 << 20
	ytPicsAtOnce  = 3
	ytPicsWaiting = 32
	ytPicRetry    = 2 * time.Minute
	ytPicMaxBytes = 24 << 20
)

type ytPictures struct {
	mu      sync.Mutex
	kept    map[string]*list.Element
	order   list.List
	bytes   int64
	asked   map[string]bool
	failed  map[string]time.Time
	slots   chan struct{}
	changed func()
}

type ytPicEntry struct {
	key string
	img *image.RGBA
}

var ytPics = &ytPictures{}

var ytPicClient = &http.Client{
	Timeout: 15 * time.Second,
	Transport: tlsskip.Wrap(&http.Transport{
		DialContext:         netguard.Dialer(10 * time.Second).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConnsPerHost: 3,
		IdleConnTimeout:     30 * time.Second,
	}),
}

func (p *ytPictures) setChanged(fn func()) {
	p.mu.Lock()
	p.changed = fn
	p.mu.Unlock()
}

// has reports whether u at w×h is already decoded in the LRU cache without triggering a fetch.
func (p *ytPictures) has(u string, w, h int, round bool) bool {
	if u == "" || w <= 0 || h <= 0 {
		return false
	}
	key := fmt.Sprintf("%s|%dx%d|%v", u, w, h, round)
	p.mu.Lock()
	_, ok := p.kept[key]
	p.mu.Unlock()
	return ok
}

// thumb returns a cached w×h image for u (center-cropped, circular when round is true), or nil
// while fetching in the background.
func (p *ytPictures) thumb(u string, w, h int, round bool) *image.RGBA {
	if u == "" || w <= 0 || h <= 0 {
		return nil
	}
	key := fmt.Sprintf("%s|%dx%d|%v", u, w, h, round)
	p.mu.Lock()
	if el, ok := p.kept[key]; ok {
		p.order.MoveToFront(el)
		img := el.Value.(*ytPicEntry).img
		p.mu.Unlock()
		return img
	}
	if p.asked[key] || len(p.asked) >= ytPicsWaiting {
		p.mu.Unlock()
		return nil
	}
	if at, ok := p.failed[key]; ok && time.Since(at) < ytPicRetry {
		p.mu.Unlock()
		return nil
	}
	if p.asked == nil {
		p.asked = map[string]bool{}
		p.failed = map[string]time.Time{}
		p.kept = map[string]*list.Element{}
		p.slots = make(chan struct{}, ytPicsAtOnce)
	}
	p.asked[key] = true
	slots := p.slots
	p.mu.Unlock()

	go func() {
		slots <- struct{}{}
		defer func() { <-slots }()
		img := fetchAndFitYTThumb(u, w, h, round)
		p.mu.Lock()
		delete(p.asked, key)
		if img == nil {
			p.failed[key] = time.Now()
			p.mu.Unlock()
			return
		}
		delete(p.failed, key)
		el := p.order.PushFront(&ytPicEntry{key: key, img: img})
		p.kept[key] = el
		p.bytes += int64(len(img.Pix))
		for p.order.Len() > ytPicsMost || p.bytes > ytPicsBytes {
			back := p.order.Back()
			if back == nil {
				break
			}
			ent := back.Value.(*ytPicEntry)
			p.order.Remove(back)
			delete(p.kept, ent.key)
			p.bytes -= int64(len(ent.img.Pix))
		}
		cb := p.changed
		p.mu.Unlock()
		if cb != nil {
			cb()
		}
	}()
	return nil
}

func fetchAndFitYTThumb(u string, w, h int, round bool) *image.RGBA {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil
	}
	resp, err := ytPicClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil || len(b) == 0 {
		return nil
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height)*4 > ytPicMaxBytes {
		return nil
	}
	var src image.Image
	if format == "jpeg" {
		src, err = fastjpeg.DecodeAtLeast(b, w, h)
	} else {
		src, _, err = image.Decode(bytes.NewReader(b))
	}
	if err != nil {
		return nil
	}
	// Center-crop src to target aspect ratio w:h, then scale to w×h.
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw <= 0 || sh <= 0 {
		return nil
	}
	crop := sb
	if sw*h > sh*w {
		nw := max(1, sh*w/h)
		dx := (sw - nw) / 2
		crop = image.Rect(sb.Min.X+dx, sb.Min.Y, sb.Min.X+dx+nw, sb.Max.Y)
	} else if sh*w > sw*h {
		nh := max(1, sw*h/w)
		dy := (sh - nh) / 2
		crop = image.Rect(sb.Min.X, sb.Min.Y+dy, sb.Max.X, sb.Min.Y+dy+nh)
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	picscale.CatmullRom.Scale(dst, dst.Rect, src, crop, xdraw.Src)
	if round {
		roundCorners(dst, min(w, h)/2)
	}
	return dst
}
