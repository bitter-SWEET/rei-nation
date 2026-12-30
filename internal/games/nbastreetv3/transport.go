package nbastreetv3

import (
	"bufio"
	"context"
	"crypto/rsa"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/rei-nation/internal/protocol/aries"
	"github.com/dead-game-entrepreneurs/rei-nation/internal/protocol/ssl2"
)

// sslName is the host the client connects to after stripping the server list's
// "*" secure prefix (0x4d7ddc). ProtoSSL is not known to check it.
const sslName = "ps2nbastreet05.ea.com"

// sniffTimeout bounds how long an accepted socket may stay silent before it is
// classified. Retail clients speak first on both transports.
const sniffTimeout = 15 * time.Second

// serveLobby accepts plaintext Aries and SSL 2.0 on the same listener. The secure
// server entry connects to port+1, and the follow-up after @dir is not traced yet.
func serveLobby(ctx context.Context, ln net.Listener, h aries.Handler, listener string, cert []byte, key *rsa.PrivateKey, log *slog.Logger) error {
	s := newSniffer(ln, log)
	parent := ctx
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	transport := aries.HeartbeatTransport("~png")
	transport.Log, transport.Listener = log, listener
	errs := make(chan error, 3)
	go func() { errs <- s.run(ctx) }()
	go func() { errs <- aries.ServeTransport(ctx, s.plain, h, transport) }()
	go func() { errs <- aries.ServeTransport(ctx, ssl2.NewListener(s.secure, cert, key, log), h, transport) }()
	err := <-errs
	cancel()
	for range 2 {
		if e := <-errs; err == nil {
			err = e
		}
	}
	// On shutdown one server can close the shared queue before the others see the cancel.
	if parent.Err() != nil && errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

type sniffer struct {
	inner  net.Listener
	log    *slog.Logger
	plain  *queueListener
	secure *queueListener
}

func newSniffer(ln net.Listener, log *slog.Logger) *sniffer {
	done := make(chan struct{})
	var once sync.Once
	stop := func() { once.Do(func() { close(done) }) }
	return &sniffer{inner: ln, log: log,
		plain:  &queueListener{conns: make(chan net.Conn), done: done, stop: stop, addr: ln.Addr()},
		secure: &queueListener{conns: make(chan net.Conn), done: done, stop: stop, addr: ln.Addr()}}
}

func (s *sniffer) run(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { s.inner.Close(); s.plain.stop() })
	defer stop()
	for {
		c, err := s.inner.Accept()
		if err != nil {
			s.plain.stop()
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go s.classify(c)
	}
}

// classify routes on the first byte: SSL 2.0 records set the high bit, while Aries
// frames start with a printable command tag.
func (s *sniffer) classify(c net.Conn) {
	r := bufio.NewReader(c)
	c.SetReadDeadline(time.Now().Add(sniffTimeout))
	first, err := r.Peek(1)
	c.SetReadDeadline(time.Time{})
	if err != nil {
		s.log.Info("socket closed before sending data", "remote", c.RemoteAddr().String())
		c.Close()
		return
	}
	target, kind := s.plain, "aries"
	if first[0]&0x80 != 0 {
		target, kind = s.secure, "ssl"
	}
	s.log.Debug("transport detected", "remote", c.RemoteAddr().String(), "transport", kind)
	select {
	case target.conns <- &peekedConn{Conn: c, r: r}:
	case <-target.done:
		c.Close()
	}
}

type peekedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

type queueListener struct {
	conns chan net.Conn
	done  chan struct{}
	stop  func()
	addr  net.Addr
}

func (l *queueListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *queueListener) Close() error   { l.stop(); return nil }
func (l *queueListener) Addr() net.Addr { return l.addr }
