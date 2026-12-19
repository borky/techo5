//go:build !dot && !panel

package ytcast

import (
	"context"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/HuskerMinion/techo5/echod/internal/feature/web"
)

// DIAL: how the YouTube app finds a screen. It asks the network for DIAL devices (an SSDP search),
// fetches the description each answer points to, and reads the YouTube app's state there; choosing the
// screen POSTs a launch with a pairing code, which the session registers with YouTube (lounge.go).
// Only searches are answered: the app searches each time its Cast list opens, so nothing is announced.

const (
	ssdpAddr = "239.255.255.250:1900"
	dialST   = "urn:dial-multiscreen-org:service:dial:1"
	// appPath is the YouTube app on the DIAL side; Application-URL names its folder.
	appPath = pathPrefix + "apps/YouTube"
)

// announce answers DIAL searches until ctx ends. The port is DLNA's too (feature/dlna): Go's multicast
// listener shares it, and each hears every search.
func (f *Feature) announce(ctx context.Context) {
	group, err := net.ResolveUDPAddr("udp4", ssdpAddr)
	if err != nil {
		return
	}
	var conn *net.UDPConn
	for wait := 2 * time.Second; ; wait = min(wait*2, time.Minute) {
		if conn, err = net.ListenMulticastUDP("udp4", nil, group); err == nil {
			break
		}
		slog.Warn("ytcast: listening for searches failed", "err", err, "again in", wait)
		if !after(ctx, wait) {
			return
		}
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	slog.Info("ytcast: receiver on")
	_, _, device := f.ids()
	buf := make([]byte, 2048)
	last := map[string]time.Time{}
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("ytcast: reading searches failed", "err", err)
			}
			return
		}
		st, ok := search(buf[:n])
		if !ok || !(strings.EqualFold(st, dialST) || strings.EqualFold(st, "ssdp:all")) || !local(from.IP) {
			continue
		}
		// One answer a second to each asker: a phone sends a few searches together, and a flood of
		// them claiming another address must not become a flood of answers sent there.
		if t, seen := last[from.IP.String()]; seen && time.Since(t) < time.Second {
			continue
		}
		last[from.IP.String()] = time.Now()
		if len(last) > 256 {
			clear(last)
		}
		reply(from, device)
	}
}

// search is the ST of an M-SEARCH, and whether the packet is one.
func search(b []byte) (st string, ok bool) {
	lines := strings.Split(string(b), "\r\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "M-SEARCH ") {
		return "", false
	}
	for _, l := range lines[1:] {
		k, v, found := strings.Cut(l, ":")
		if found && strings.EqualFold(strings.TrimSpace(k), "ST") {
			return strings.TrimSpace(v), true
		}
	}
	return "", false
}

// local is whether ip is on a network of the device's own: a search from further away is not one a
// phone in the house sent.
func local(ip net.IP) bool {
	return ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// reply answers one search, from the address the device reaches the asker by.
func reply(to *net.UDPAddr, device string) {
	conn, err := net.DialUDP("udp4", nil, to)
	if err != nil {
		return
	}
	defer conn.Close()
	own := conn.LocalAddr().(*net.UDPAddr).IP.String()
	msg := "HTTP/1.1 200 OK\r\n" +
		"CACHE-CONTROL: max-age=1800\r\n" +
		"EXT:\r\n" +
		"LOCATION: " + base(own) + "dd.xml\r\n" +
		"SERVER: Linux UPnP/1.0 TECHO5/1.0\r\n" +
		"ST: " + dialST + "\r\n" +
		"USN: uuid:" + device + "::" + dialST + "\r\n" +
		"BOOTID.UPNP.ORG: 1\r\n\r\n"
	_, _ = conn.Write([]byte(msg))
}

// base is the receiver's folder on the web port, at the address host.
func base(host string) string {
	return "http://" + net.JoinHostPort(host, strconv.Itoa(web.Port)) + pathPrefix
}

// serve is the DIAL side over HTTP: the device's description, and the YouTube app's state and launch.
func (f *Feature) serve(w http.ResponseWriter, r *http.Request) {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	switch path := strings.TrimSuffix(r.URL.Path, "/"); {
	case path == pathPrefix+"dd.xml" && r.Method == http.MethodGet:
		_, _, device := f.ids()
		w.Header().Set("Application-URL", base(host)+"apps/")
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = io.WriteString(w, `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <specVersion><major>1</major><minor>0</minor></specVersion>
  <device>
    <deviceType>urn:dial-multiscreen-org:device:dial:1</deviceType>
    <friendlyName>`+html.EscapeString(friendlyName())+`</friendlyName>
    <manufacturer>TECHO5</manufacturer>
    <modelName>TECHO5</modelName>
    <UDN>uuid:`+device+`</UDN>
  </device>
</root>`)
	case path == appPath && r.Method == http.MethodGet:
		screen, _, _ := f.ids()
		f.mu.Lock()
		state := "stopped"
		link := ""
		if f.running {
			state = "running"
			link = "\n  <link rel=\"run\" href=\"run\"/>"
		}
		f.mu.Unlock()
		extra := ""
		if screen != "" {
			extra = "\n  <additionalData>\n    <screenId>" + html.EscapeString(screen) + "</screenId>\n  </additionalData>"
		}
		slog.Debug("ytcast: dial status", "state", state, "hasScreen", screen != "")
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<service xmlns="urn:dial-multiscreen-org:schemas:dial" dialVer="1.7">
  <name>YouTube</name>
  <options allowStop="false"/>
  <state>`+state+`</state>`+link+extra+`
</service>`)
	case path == appPath && r.Method == http.MethodPost:
		if !fromApp(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		f.mu.Lock()
		gen := f.generation
		f.mu.Unlock()
		body, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
		q, _ := url.ParseQuery(string(body))
		code := q.Get("pairingCode")
		f.mu.Lock()
		if !f.state.On || f.generation != gen || f.restart {
			f.mu.Unlock()
			http.Error(w, "receiver changed", http.StatusConflict)
			return
		}
		wasRunning := f.running
		slog.Info("ytcast: launched from a phone")
		f.running = true
		if code != "" {
			select {
			case f.launched <- code:
			default:
				// Old codes can expire during an outage. Keep the latest launch.
				select {
				case <-f.launched:
				default:
				}
				select {
				case f.launched <- code:
				default:
				}
			}
		}
		if f.sess == nil {
			select {
			case f.retry <- struct{}{}:
			default:
			}
		}
		f.mu.Unlock()
		w.Header().Set("Location", base(host)+"apps/YouTube/run")
		if wasRunning {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusCreated)
		}
	case path == appPath+"/run" && r.Method == http.MethodDelete:
		if !fromApp(r) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		slog.Debug("ytcast: dial stop requested")
		f.mu.Lock()
		f.running = false
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

// fromApp is whether a launch or a stop comes from an app rather than a web page. A page can send a
// form here with no question asked of the browser first, and a launch registers a pairing code for
// good: a page opened anywhere in the house could pair a phone of its own with the Show. The YouTube
// apps send their package as the Origin (package:com.google.android.youtube) or none; a browser sends
// the page's (http:, https:, file:, or null). As DIAL asks of a server, only YouTube's own site is let
// through of those.
func fromApp(r *http.Request) bool {
	o := strings.ToLower(strings.TrimSpace(r.Header.Get("Origin")))
	switch {
	case o == "", strings.HasPrefix(o, "package:"):
		return true
	case o == "https://www.youtube.com", o == "https://m.youtube.com", o == "https://music.youtube.com":
		return true
	}
	return false
}
