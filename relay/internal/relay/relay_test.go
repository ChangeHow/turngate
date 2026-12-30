package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

const fixtureKey = "temporary-relay-only-key-for-loopback"

type fixture struct {
	*Relay
	control, data string
	trust         *tls.Config
	stop          func()
}

func startRelay(t *testing.T) *fixture {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"relay.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	listen := func() net.Listener {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	control, data := listen(), listen()
	r, err := New(fixtureKey)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- r.Serve(ctx, control, data, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv})
	}()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, net.ErrClosed) {
				t.Errorf("unexpected shutdown: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("relay did not release connections")
		}
	})
	t.Cleanup(stop)
	return &fixture{r, control.Addr().String(), data.Addr().String(),
		&tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: "relay.test"}, stop}
}

func (f *fixture) register(t *testing.T, key string) *yamux.Session {
	t.Helper()
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", f.control, f.trust)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(3 * time.Second))
	digest := sha256.Sum256([]byte(key))
	if _, err := c.Write(digest[:]); err != nil {
		t.Fatal(err)
	}
	if key != fixtureKey {
		requireClosed(t, c)
		return nil
	}
	var ack [1]byte
	if _, err := io.ReadFull(c, ack[:]); err != nil || ack[0] != 1 {
		t.Fatalf("registration: %x, %v", ack, err)
	}
	c.SetDeadline(time.Time{})
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	s, err := yamux.Server(c, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func dial(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(3 * time.Second))
	return c.(*net.TCPConn)
}

func requireClosed(t *testing.T, c net.Conn) {
	t.Helper()
	n, err := c.Read(make([]byte, 1))
	var ne net.Error
	if n != 0 || err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("expected closed connection: %d, %v", n, err)
	}
}

func pair(t *testing.T, addr string, s *yamux.Session) (*net.TCPConn, net.Conn) {
	t.Helper()
	client := dial(t, addr)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stream, err := s.AcceptStreamWithContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stream.SetDeadline(time.Now().Add(3 * time.Second))
	t.Cleanup(func() { stream.Close() })
	return client, stream
}

func transfer(t *testing.T, from, to net.Conn, payload []byte) {
	t.Helper()
	if _, err := from.Write(payload); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(to, got); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("opaque bytes not delivered intact: %v", err)
	}
}

func (f *fixture) expect(t *testing.T, active, disconnected, up, down uint64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		s := f.Stats()
		if s.Active == active && s.Disconnected == disconnected && s.UpBytes == up && s.DownBytes == down && s.RTT > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("unexpected counters: %+v", s)
		}
		time.Sleep(time.Millisecond)
	}
}

func (f *fixture) diagnostics(t *testing.T, expected ...string) string {
	t.Helper()
	var out bytes.Buffer
	f.FlushDiagnostics(log.New(&out, "", 0))
	text := out.String()
	for _, want := range expected {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
	return text
}

func TestRelayConnections(t *testing.T) {
	f := startRelay(t)
	requireClosed(t, dial(t, f.data))
	home := f.register(t, fixtureKey)
	a, aHost := pair(t, f.data, home)
	b, bHost := pair(t, f.data, home)
	f.register(t, "incorrect credential")
	transfer(t, a, aHost, []byte{0, 1, 255})
	transfer(t, bHost, b, []byte("0123456789"))
	f.expect(t, 2, 0, 3, 10)

	if err := a.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	requireClosed(t, aHost)
	transfer(t, aHost, a, []byte("last response"))
	aHost.Close()
	requireClosed(t, a)
	f.expect(t, 1, 1, 3, 23)

	replacement := f.register(t, fixtureKey)
	requireClosed(t, b)
	f.expect(t, 0, 2, 3, 23)
	c, cHost := pair(t, f.data, replacement)
	transfer(t, c, cHost, []byte("new"))
	f.expect(t, 1, 2, 6, 23)
	replacement.Close()
	requireClosed(t, c)
	deadline := time.Now().Add(3 * time.Second)
	for {
		s := f.Stats()
		if s.Active == 0 && s.Disconnected == 3 && s.RTT == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stale host state: %+v", s)
		}
		time.Sleep(time.Millisecond)
	}
	requireClosed(t, dial(t, f.data))
	f.stop()
	f.diagnostics(t, "event=control_rejected reason=registration count=1 ",
		"event=control_disconnected reason=replaced count=1 ",
		"event=control_disconnected reason=eof count=1 ",
		"event=data_closed reason=session_closed count=2 ")
}

func TestDisconnectDiagnostics(t *testing.T) {
	f := startRelay(t)
	requireClosed(t, dial(t, f.data))
	home := f.register(t, fixtureKey)
	private := []byte("opaque-device-bytes")
	for range 2 {
		client, host := pair(t, f.data, home)
		transfer(t, client, host, private)
		client.CloseWrite()
		requireClosed(t, host)
		transfer(t, host, client, private)
		host.Close()
		requireClosed(t, client)
	}
	client, host := pair(t, f.data, home)
	transfer(t, host, client, private)
	host.Close()
	requireClosed(t, client)
	client, host = pair(t, f.data, home)
	transfer(t, client, host, private)
	if err := client.SetLinger(0); err != nil {
		t.Fatal(err)
	}
	client.Close()
	requireClosed(t, host)
	n := uint64(3 * len(private))
	f.expect(t, 0, 4, n, n)
	if err := home.GoAway(); err != nil {
		t.Fatal(err)
	}
	if _, err := home.Ping(); err != nil {
		t.Fatal(err)
	}
	requireClosed(t, dial(t, f.data))
	text := f.diagnostics(t,
		"event=data_rejected reason=no_host count=1",
		"event=stream_open reason=go_away count=1",
		"event=device_read reason=eof count=2",
		"event=host_read reason=eof count=1",
		"event=device_read reason=reset count=1",
		"max_ms=", "idle_max_ms=",
	)
	for _, value := range []string{fixtureKey, string(private), "127.0.0.1", f.control, f.data} {
		if strings.Contains(text, value) {
			t.Fatal("diagnostics included connection details or contents")
		}
	}
	if f.diagnostics(t) != "" {
		t.Fatal("empty window repeated previous diagnostics")
	}
}

func TestRegistrationBound(t *testing.T) {
	f := startRelay(t)
	for range controlLimit {
		dial(t, f.control) // TCP open, TLS handshake not started.
	}
	requireClosed(t, dial(t, f.control))
	f.diagnostics(t, "event=control_rejected reason=capacity count=1 ")
	if got := f.Stats(); got != (Stats{}) {
		t.Fatalf("unpaired traffic affected counters: %+v", got)
	}
}

func TestDataBoundAndSlotReuse(t *testing.T) {
	f := startRelay(t)
	home := f.register(t, fixtureKey)
	var hostStream net.Conn
	for range dataLimit {
		_, hostStream = pair(t, f.data, home)
	}
	f.expect(t, dataLimit, 0, 0, 0)
	requireClosed(t, dial(t, f.data))
	f.diagnostics(t, "event=data_rejected reason=capacity count=1 ")
	hostStream.Close()
	f.expect(t, dataLimit-1, 1, 0, 0)
	_, _ = pair(t, f.data, home)
	f.expect(t, dataLimit, 1, 0, 0)
}

func TestRejectWeakConfiguration(t *testing.T) {
	for _, key := range []string{"", "short", strings.Repeat(" ", 32)} {
		if _, err := New(key); err == nil {
			t.Fatal("invalid key accepted")
		}
	}
}
