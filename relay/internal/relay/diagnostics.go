package relay

import (
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"
)

// Only fixed transport categories enter the window. In particular neither
// addresses nor error strings (which can contain addresses) are log fields.
type category struct{ event, reason string }
type totals struct {
	count               int64
	sum, peak, idlePeak time.Duration
}
type diagnostics struct {
	mu     sync.Mutex
	window map[category]totals
}

func failure(err error) string {
	var ne net.Error
	switch {
	case err == nil, errors.Is(err, io.EOF):
		return "eof"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, yamux.ErrConnectionReset):
		return "reset"
	case errors.Is(err, syscall.EPIPE), errors.Is(err, io.ErrClosedPipe):
		return "broken_pipe"
	case errors.Is(err, yamux.ErrSessionShutdown):
		return "session_closed"
	case errors.Is(err, yamux.ErrRemoteGoAway):
		return "go_away"
	case errors.Is(err, net.ErrClosed), errors.Is(err, yamux.ErrStreamClosed):
		return "closed"
	case errors.As(err, &ne) && ne.Timeout(), errors.Is(err, yamux.ErrConnectionWriteTimeout), errors.Is(err, yamux.ErrKeepAliveTimeout):
		return "timeout"
	default:
		return "error"
	}
}

// Measure gaps in opaque traffic in both directions. The last TLS record
// can arrive immediately before EOF, well after the last application data.
type activity struct {
	mu          sync.Mutex
	start, last time.Time
	peak        time.Duration
}

func (a *activity) mark() (age, idle time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	a.peak = max(a.peak, now.Sub(a.last))
	a.last = now
	return now.Sub(a.start), a.peak
}

func (d *diagnostics) add(event, reason string, age, idle time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.window == nil {
		d.window = make(map[category]totals)
	}
	key := category{event, reason}
	v := d.window[key]
	v.count++
	v.sum += age
	v.peak = max(v.peak, age)
	v.idlePeak = max(v.idlePeak, idle)
	d.window[key] = v
}

func (r *Relay) FlushDiagnostics(out *log.Logger) {
	d := &r.events
	d.mu.Lock()
	window := d.window
	d.window = nil
	d.mu.Unlock()
	for k, v := range window {
		out.Printf("event=%s reason=%s count=%d avg_ms=%d max_ms=%d idle_max_ms=%d",
			k.event, k.reason, v.count, v.sum.Milliseconds()/v.count, v.peak.Milliseconds(), v.idlePeak.Milliseconds())
	}
}
