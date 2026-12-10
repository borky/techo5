//go:build !dot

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
	slog.Info("ytcast: receiver on", "name", friendlyName())
	_, device := f.ids()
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
		go reply(from, device)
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
		_, device := f.ids()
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
		f.mu.Lock()
		state := "stopped"
		if f.running {
			state = "running"
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<service xmlns="urn:dial-multiscreen-org:schemas:dial" dialVer="1.7">
  <name>YouTube</name>
  <options allowStop="false"/>
  <state>`+state+`</state>
</service>`)
	case path == appPath && r.Method == http.MethodPost:
		body, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
		q, _ := url.ParseQuery(string(body))
		code := q.Get("pairingCode")
		slog.Info("ytcast: launched from a phone", "from", r.RemoteAddr, "origin", r.Header.Get("Origin"),
			"launch", q.Get("dialLaunch"), "code", code != "")
		f.mu.Lock()
		f.running = true
		f.mu.Unlock()
		if code != "" {
			select {
			case f.launched <- code:
			default:
			}
		}
		w.Header().Set("Location", base(host)+"apps/YouTube/run")
		w.WriteHeader(http.StatusCreated)
	case path == appPath+"/run" && r.Method == http.MethodDelete:
		f.mu.Lock()
		f.running = false
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}
