package relay

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	controlLimit = 16
	dataLimit    = 256
	ioTimeout    = 10 * time.Second
)

type home struct {
	session *yamux.Session
	ctx     context.Context
	rtt     atomic.Int64
}

type Relay struct {
	key  [sha256.Size]byte
	mu   sync.Mutex
	home *home

	active, disconnected uint64 // paired data connections only; protected by mu
	up, down             atomic.Uint64
	events               diagnostics
}

type Stats struct {
	Active, UpBytes, DownBytes, Disconnected uint64
	RTT                                      time.Duration
}

func New(key string) (*Relay, error) {
	if len(key) < 32 || strings.TrimSpace(key) != key {
		return nil, errors.New("RELAY_KEY requires at least 32 bytes without surrounding whitespace")
	}
	return &Relay{key: sha256.Sum256([]byte(key))}, nil
}

func (r *Relay) Stats() Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := Stats{Active: r.active, Disconnected: r.disconnected, UpBytes: r.up.Load(), DownBytes: r.down.Load()}
	if r.home != nil {
		s.RTT = time.Duration(r.home.rtt.Load())
	}
	return s
}

// Serve owns both TCP listeners and closes all connections before returning.
func (r *Relay) Serve(ctx context.Context, control, data net.Listener, cert tls.Certificate) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	control = tls.NewListener(control, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})
	stop := context.AfterFunc(ctx, func() {
		control.Close()
		data.Close()
	})
	defer stop()
	var handlers sync.WaitGroup
	serve := func(l net.Listener, limit int, rejected string, handle func(context.Context, net.Conn)) error {
		slots := make(chan struct{}, limit)
		for {
			c, err := l.Accept()
			if err != nil {
				return err
			}
			select {
			case slots <- struct{}{}:
				handlers.Go(func() {
					defer func() { <-slots }()
					defer c.Close()
					stop := context.AfterFunc(ctx, func() { c.Close() })
					defer stop()
					handle(ctx, c)
				})
			default:
				r.events.add(rejected, "capacity", 0, 0)
				c.Close()
			}
		}
	}
	errs := make(chan error, 2)
	go func() { errs <- serve(control, controlLimit, "control_rejected", r.register) }()
	go func() { errs <- serve(data, dataLimit, "data_rejected", r.forward) }()
	err := <-errs
	cancel()
	<-errs
	handlers.Wait()
	return err
}

func (r *Relay) register(parent context.Context, c net.Conn) {
	start := time.Now()
	c.SetDeadline(time.Now().Add(ioTimeout))
	var presented [sha256.Size]byte
	if _, err := io.ReadFull(c, presented[:]); err != nil || subtle.ConstantTimeCompare(r.key[:], presented[:]) != 1 {
		r.events.add("control_rejected", "registration", time.Since(start), 0)
		return
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.StreamOpenTimeout = ioTimeout
	cfg.StreamCloseTimeout = ioTimeout
	// Serialize ACK and publication, so an immediately following data dial
	// cannot observe the previous host after receiving an ACK.
	r.mu.Lock()
	if _, err := c.Write([]byte{1}); err != nil {
		r.mu.Unlock()
		r.events.add("control_rejected", "ack", time.Since(start), 0)
		return
	}
	c.SetDeadline(time.Time{})
	session, err := yamux.Client(c, cfg)
	if err != nil {
		r.mu.Unlock()
		r.events.add("control_rejected", "session", time.Since(start), 0)
		return
	}
	ctx, cancel := context.WithCancel(parent)
	h := &home{session: session, ctx: ctx}
	old := r.home
	r.home = h
	r.mu.Unlock()
	if old != nil {
		old.session.Close()
	}
	r.events.add("control_connected", "registered", time.Since(start), 0)
	reason := "session_closed"
	defer func() {
		cancel()
		session.Close()
		r.mu.Lock()
		if r.home == h {
			r.home = nil
		} else {
			reason = "replaced"
		}
		r.mu.Unlock()
		if parent.Err() != nil {
			reason = "relay_shutdown"
		} else if reason == "session_closed" {
			// CloseChan only signals shutdown. On a closed session Accept
			// returns the underlying error; only Relay opens streams here.
			if _, err := session.AcceptStream(); err != nil {
				reason = failure(err)
			}
		}
		r.events.add("control_disconnected", reason, time.Since(start), 0)
	}()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		rtt, err := session.Ping()
		if err != nil {
			reason = failure(err)
			return
		}
		h.rtt.Store(int64(rtt))
		select {
		case <-session.CloseChan():
			return
		case <-ticker.C:
		}
	}
}

type countedWriter struct {
	dst     io.Writer
	total   *atomic.Uint64
	traffic *activity
	failed  bool
}

func (w *countedWriter) Write(b []byte) (int, error) {
	n, err := w.dst.Write(b)
	w.total.Add(uint64(n))
	if n > 0 {
		w.traffic.mark()
	}
	w.failed = err != nil || n != len(b)
	return n, err
}

func (r *Relay) forward(ctx context.Context, c net.Conn) {
	start := time.Now()
	r.mu.Lock()
	h := r.home
	r.mu.Unlock()
	if h == nil {
		r.events.add("data_rejected", "no_host", 0, 0)
		return
	}
	stream, err := h.session.OpenStream()
	if err != nil {
		r.events.add("stream_open", failure(err), time.Since(start), 0)
		return
	}
	r.mu.Lock()
	r.active++
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.active--
		r.disconnected++
		r.mu.Unlock()
	}()
	stop := context.AfterFunc(h.ctx, func() { c.Close() })
	defer stop()
	// Record only the first end observed. Closing the other direction during
	// cleanup would otherwise look like a second, unrelated network error.
	var first sync.Once
	traffic := &activity{start: start, last: start}
	copySide := func(dst io.Writer, src io.Reader, total *atomic.Uint64, read, write string) error {
		w := &countedWriter{dst: dst, total: total, traffic: traffic}
		_, err := io.Copy(w, src)
		first.Do(func() {
			event, reason := read, failure(err)
			if w.failed {
				event = write
			}
			if ctx.Err() != nil {
				event, reason = "data_closed", "relay_shutdown"
			} else if h.session.IsClosed() || h.ctx.Err() != nil {
				event, reason = "data_closed", "session_closed"
			}
			age, idle := traffic.mark()
			r.events.add(event, reason, age, idle)
		})
		return err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		err := copySide(stream, c, &r.up, "device_read", "host_write")
		stream.Close() // Forward TCP EOF, allowing a final response from Host.
		if err != nil {
			stream.SetReadDeadline(time.Now())
		}
	}()
	copySide(c, stream, &r.down, "host_read", "device_write")
	c.Close()
	stream.SetWriteDeadline(time.Now())
	stream.Close()
	<-done
}
