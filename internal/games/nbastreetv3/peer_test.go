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

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/rei-nation/internal/service"
	"github.com/dead-game-entrepreneurs/rei-nation/internal/title"
)

func udpSocket(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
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
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

func readPacket(t *testing.T, c *net.UDPConn) string {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 2048)
	n, _, err := c.ReadFromUDPAddrPort(buf)
	require.NoError(t, err)
	return string(buf[:n])
}

func TestPeersBehindOneAddress(t *testing.T) {
	r, socket, base := startRelay(t)
	server := socket.LocalAddr().(*net.UDPAddr).AddrPort()
	local := netip.MustParseAddr("127.0.0.1")
	require.Contains(t, askPeer(t, base, "#Hoster&Visitor", "3658"), "status=failure", "an unknown pair")
	r.admit("Hoster", "Visitor", [2]netip.Addr{local, local})

	for _, link := range []struct{ session, port string }{{"#Hoster&Visitor", "3658"}, {"%Hoster&Visitor", "6000"}} {
		host, guest := udpSocket(t), udpSocket(t)
		for _, player := range []*net.UDPConn{host, guest} {
			reply := askPeer(t, base, link.session, link.port)
			_, rest, ok := strings.Cut(reply, "tag-0=")
			require.True(t, ok, reply)
			require.Contains(t, reply, "status=probe")
			require.Contains(t, reply, "sourcePort-0="+link.port)
			tag, _, _ := strings.Cut(rest, "\n")
			// The game repeats each probe.
			for range 4 {
				player.WriteToUDPAddrPort([]byte("sourceIP=192.0.2.100\nsourcePort="+link.port+"\ntag="+tag+"\n"), server)
			}
		}
		deadline := time.Now().Add(3 * time.Second)
		for !strings.Contains(askPeer(t, base, link.session, link.port), "status=success\npeerIP=127.0.0.1\npeerPort=21002") {
			require.False(t, time.Now().After(deadline), "the players were never introduced")
			time.Sleep(10 * time.Millisecond)
		}
		host.WriteToUDPAddrPort([]byte("from host"), server)
		require.Equal(t, "from host", readPacket(t, guest), "guest")
		guest.WriteToUDPAddrPort([]byte("from guest"), server)
		require.Equal(t, "from guest", readPacket(t, host), "host")
	}
}

func TestPeerRelayIgnoresStrangers(t *testing.T) {
	r, _, base := startRelay(t)
	far := netip.MustParseAddr("203.0.113.9")
	r.admit("Hoster", "Visitor", [2]netip.Addr{far, far})
	require.Contains(t, askPeer(t, base, "#Hoster&Visitor", "3658"), "status=failure", "a stranger")
	r.mu.Lock()
	tag := r.links["#hoster&visitor"].tag
	r.mu.Unlock()
	r.receive(netip.MustParseAddrPort("198.51.100.4:5000"), []byte("tag="+tag))
	r.receive(netip.MustParseAddrPort("198.51.100.4:5000"), []byte("game data"))
	require.Empty(t, r.ends, "a stranger was registered")
	// A rematch starts from fresh links.
	r.receive(netip.AddrPortFrom(far, 5000), []byte("tag="+tag))
	r.admit("hoster", "visitor", [2]netip.Addr{far, far})
	require.Empty(t, r.ends, "the old link survived a rematch")
	require.Len(t, r.links, 2)
	require.NotEqual(t, tag, r.links["#hoster&visitor"].tag)
}

// The probe tag is shared, so anyone at a player's address could otherwise take the match over.
func TestActiveRelayEndpointIsKept(t *testing.T) {
	r, _, _ := startRelay(t)
	home, far := netip.MustParseAddr("203.0.113.9"), netip.MustParseAddr("198.51.100.4")
	r.admit("Hoster", "Visitor", [2]netip.Addr{home, far})
	link := r.links["#hoster&visitor"]
	probe := []byte("tag=" + link.tag)
	player, other := netip.AddrPortFrom(home, 5000), netip.AddrPortFrom(home, 6000)
	r.receive(player, probe)
	r.receive(other, probe)
	require.Equal(t, player, link.end[0])
	require.NotContains(t, r.ends, other)

	link.seen[0] = time.Now().Add(-peerQuiet)
	r.receive(other, probe)
	require.Equal(t, other, link.end[0], "a silent endpoint can be replaced")
	require.NotContains(t, r.ends, player)
}

func TestSettingsNameThePeerService(t *testing.T) {
	l := &lobby{env: title.Env{PublicIP: netip.MustParseAddr("192.0.2.1")}}
	require.NotContains(t, l.configSettings(), "MANG", "the peer service was announced without its port")
	l.peers = &peerRelay{}
	s := l.configSettings()
	require.Equal(t, "192.0.2.1", s["MANG"])
	require.Equal(t, "21002", s["MANGP"])
}
