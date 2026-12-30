// Package server serves one Host handler over loopback and an optional
// outbound, authenticated control connection to a Relay.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ChangeHow/turngate/host/internal/diagnostics"
	"github.com/hashicorp/yamux"
)

type link struct {
	addr             string
	digest           [32]byte
	control, gateway *tls.Config
}

func loadLink(env func(string) string) (*link, error) {
	addr := env("RELAY_HOST")
	if addr == "" {
		return nil, nil
	}
	host, port, err := net.SplitHostPort(addr)
	n, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || host == "" || portErr != nil || n == 0 {
		return nil, errors.New("RELAY_HOST must be host:port")
	}
	key := env("RELAY_KEY")
	if len(key) < 32 || strings.TrimSpace(key) != key {
		return nil, errors.New("invalid RELAY_KEY")
	}
	if name := env("RELAY_SERVER_NAME"); name != "" {
		host = name
	}
	outer := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: host}
	if path := env("RELAY_CA"); path != "" {
		pem, err := os.ReadFile(path)
		outer.RootCAs = x509.NewCertPool()
		if err != nil || !outer.RootCAs.AppendCertsFromPEM(pem) {
			return nil, errors.New("invalid RELAY_CA")
		}
	}
	cert, err := tls.LoadX509KeyPair(env("GATEWAY_CERT"), env("GATEWAY_KEY_FILE"))
	if err != nil {
		return nil, errors.New("invalid GATEWAY_CERT or GATEWAY_KEY_FILE")
	}
	inner := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	return &link{addr: addr, digest: sha256.Sum256([]byte(key)), control: outer, gateway: inner}, nil
}

func httpServer(ctx context.Context, h http.Handler) *http.Server {
	return &http.Server{
		Handler: h, BaseContext: func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 2 * time.Minute, IdleTimeout: 90 * time.Second,
		ErrorLog: log.New(io.Discard, "", 0),
	}
}

func shutdown(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if srv.Shutdown(ctx) != nil {
		srv.Close()
	}
}

// net/http interrupts the pending read after each response with a short
// deadline. yamux v0.1.2 reports this timeout as non-temporary, which causes
// crypto/tls to cache it as a permanent failure and close the idle connection.
type streamListener struct{ net.Listener }
type streamConn struct{ net.Conn }

func (l streamListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return streamConn{conn}, nil
}

func (c streamConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err == yamux.ErrTimeout {
		err = os.ErrDeadlineExceeded
	}
	return n, err
}

func (l *link) connect(ctx context.Context, h http.Handler) string {
	dial := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}, Config: l.control}
	conn, err := dial.DialContext(ctx, "tcp", l.addr)
	if err != nil {
		return "control TLS connection failed"
	}
	defer conn.Close()
	closeOnCancel := context.AfterFunc(ctx, func() { conn.Close() })
	defer closeOnCancel()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write(l.digest[:]); err != nil {
		return "control write failed"
	}
	var ack [1]byte
	if _, err := io.ReadFull(conn, ack[:]); err != nil || ack[0] != 1 {
		return "control registration rejected"
	}
	conn.SetDeadline(time.Time{})
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.StreamOpenTimeout = 10 * time.Second
	cfg.StreamCloseTimeout = 10 * time.Second
	session, err := yamux.Server(conn, cfg)
	if err != nil {
		return "control session failed"
	}
	defer session.Close()
	diagnostics.Log.Print("relay connected")
	streams, cancel := context.WithCancel(ctx)
	srv := httpServer(streams, h)
	if observer, ok := h.(interface {
		ConnState(net.Conn, http.ConnState)
	}); ok {
		srv.ConnState = observer.ConnState
	}
	// The outer TLS channel authenticates Relay. The inner certificate belongs
	// only to Host and protects every device session from the relay itself.
	srv.Serve(tls.NewListener(streamListener{session}, l.gateway))
	// Allow handlers to account for interrupted calls before Host exits.
	cancel()
	shutdown(srv)
	return "relay disconnected"
}

func (l *link) maintain(ctx context.Context, h http.Handler) {
	var last string
	for ctx.Err() == nil {
		reason := l.connect(ctx, h)
		if ctx.Err() != nil {
			return
		}
		if reason != last || reason == "relay disconnected" {
			diagnostics.Log.Print(reason)
			last = reason
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && net.ParseIP(host).IsLoopback()
}

func serve(ctx context.Context, env func(string) string, h http.Handler) error {
	tunnel, err := loadLink(env)
	if err != nil {
		return err
	}
	addr := env("GATEWAY_ADDR")
	if addr == "" {
		addr = "127.0.0.1:9173"
	}
	if !loopback(addr) {
		return errors.New("GATEWAY_ADDR requires a loopback IP")
	}
	local, err := net.Listen("tcp", addr)
	if err != nil {
		return errors.New("host loopback listener unavailable")
	}
	defer local.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if tunnel != nil {
		done := make(chan struct{})
		go func() { defer close(done); tunnel.maintain(ctx, h) }()
		defer func() { cancel(); <-done }()
	}
	srv := httpServer(ctx, h)
	diagnostics.Log.Print("host listening on ", local.Addr())
	finished := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(finished)
		shutdown(srv)
	})
	err = srv.Serve(local)
	if !stop() {
		<-finished
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return errors.New("host listener stopped")
}
