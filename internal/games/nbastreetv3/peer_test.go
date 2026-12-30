package nbastreetv3

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/rei-nation/internal/service"
	"github.com/dead-game-entrepreneurs/rei-nation/internal/title"
)

func udpSocket(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func startRelay(t *testing.T) (*peerRelay, *net.UDPConn, string) {
	t.Helper()
	socket := udpSocket(t)
	r := newPeerRelay(netip.MustParseAddr("127.0.0.1"), socket, "auto", slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- service.ServeUDP(ctx, socket, r.receive) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	web := httptest.NewServer(r)
	t.Cleanup(web.Close)
	return r, socket, web.URL
}

// askPeer sends the same request from either player: both emulators report 192.0.2.100:3658.
func askPeer(t *testing.T, base, session, port string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+"/getPeerAddress?myIP=192.0.2.100&myPort="+port+"&version=1.0", nil)
	req.Header.Set("Cookie", "sessionID="+session)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

func readPacket(t *testing.T, c *net.UDPConn) string {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 2048)
	n, _, err := c.ReadFromUDPAddrPort(buf)
	if err != nil {
		t.Fatal(err)
	}
	return string(buf[:n])
}

func TestPeersBehindOneAddress(t *testing.T) {
	r, socket, base := startRelay(t)
	server := socket.LocalAddr().(*net.UDPAddr).AddrPort()
	local := netip.MustParseAddr("127.0.0.1")
	if got := askPeer(t, base, "#Hoster&Visitor", "3658"); !strings.Contains(got, "status=failure") {
		t.Fatalf("an unknown pair got %q", got)
	}
	r.admit("Hoster", "Visitor", [2]netip.Addr{local, local})

	for _, link := range []struct{ session, port string }{{"#Hoster&Visitor", "3658"}, {"%Hoster&Visitor", "6000"}} {
		host, guest := udpSocket(t), udpSocket(t)
		for _, player := range []*net.UDPConn{host, guest} {
			reply := askPeer(t, base, link.session, link.port)
			_, rest, ok := strings.Cut(reply, "tag-0=")
			if !ok || !strings.Contains(reply, "status=probe") || !strings.Contains(reply, "sourcePort-0="+link.port) {
				t.Fatalf("first request got %q", reply)
			}
			tag, _, _ := strings.Cut(rest, "\n")
			// The game repeats each probe.
			for range 4 {
				player.WriteToUDPAddrPort([]byte("sourceIP=192.0.2.100\nsourcePort="+link.port+"\ntag="+tag+"\n"), server)
			}
		}
		deadline := time.Now().Add(3 * time.Second)
		for !strings.Contains(askPeer(t, base, link.session, link.port), "status=success\npeerIP=127.0.0.1\npeerPort=21002") {
			if time.Now().After(deadline) {
				t.Fatal("the players were never introduced")
			}
			time.Sleep(10 * time.Millisecond)
		}
		host.WriteToUDPAddrPort([]byte("from host"), server)
		if got := readPacket(t, guest); got != "from host" {
			t.Fatalf("guest got %q", got)
		}
		guest.WriteToUDPAddrPort([]byte("from guest"), server)
		if got := readPacket(t, host); got != "from guest" {
			t.Fatalf("host got %q", got)
		}
	}
}

func TestPeerRelayIgnoresStrangers(t *testing.T) {
	r, _, base := startRelay(t)
	far := netip.MustParseAddr("203.0.113.9")
	r.admit("Hoster", "Visitor", [2]netip.Addr{far, far})
	if got := askPeer(t, base, "#Hoster&Visitor", "3658"); !strings.Contains(got, "status=failure") {
		t.Fatalf("a stranger got %q", got)
	}
	r.mu.Lock()
	tag := r.links["#hoster&visitor"].tag
	r.mu.Unlock()
	r.receive(netip.MustParseAddrPort("198.51.100.4:5000"), []byte("tag="+tag))
	r.receive(netip.MustParseAddrPort("198.51.100.4:5000"), []byte("game data"))
	if len(r.ends) != 0 {
		t.Fatal("a stranger was registered")
	}
	// A rematch starts from fresh links.
	r.receive(netip.AddrPortFrom(far, 5000), []byte("tag="+tag))
	r.admit("hoster", "visitor", [2]netip.Addr{far, far})
	if len(r.ends) != 0 || len(r.links) != 2 || r.links["#hoster&visitor"].tag == tag {
		t.Fatal("the old link survived a rematch")
	}
}

func TestSettingsNameThePeerService(t *testing.T) {
	l := &lobby{env: title.Env{PublicIP: netip.MustParseAddr("192.0.2.1")}}
	if _, ok := l.configSettings()["MANG"]; ok {
		t.Fatal("the peer service was announced without its port")
	}
	l.peers = &peerRelay{}
	if s := l.configSettings(); s["MANG"] != "192.0.2.1" || s["MANGP"] != "21002" {
		t.Fatalf("settings: %v", s)
	}
}
