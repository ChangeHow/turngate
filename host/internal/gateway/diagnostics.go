package gateway

import (
	"crypto/tls"
	"fmt"
	"log"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ChangeHow/turngate/host/internal/diagnostics"
)

type event struct {
	kind, vendor       string
	status             int
	group              billing
	via, format, stage string
}

type timing struct {
	sum, peak time.Duration
	n         int64
}

func (t *timing) add(elapsed time.Duration) {
	t.n++
	t.sum += elapsed
	t.peak = max(t.peak, elapsed)
}

func (t timing) appendTo(s *strings.Builder, name string) {
	if t.n > 0 {
		fmt.Fprintf(s, " %s_count=%d %s_avg_ms=%d %s_max_ms=%d", name, t.n, name, t.sum.Milliseconds()/t.n, name, t.peak.Milliseconds())
	}
}

// Timings stop at the Host's writes. A successful flush does not imply the
// device has received, parsed or displayed the response.
type transfer struct {
	cacheReported, cacheKey, codexSession bool
	skipped                               bool
	start                                 time.Time
	via, format, stage                    string
	upload, headers, first, firstEvent    time.Duration
	firstText                             time.Duration
	write, maxWrite, maxRead, persist     time.Duration
	received, sent                        int64
}

type total struct {
	cacheReported, cacheKey, codexSession                       int
	elapsed, upload, headers, first, firstEvent, write, persist timing
	maxWrite, maxRead                                           time.Duration
	received, sent                                              int64
	usage                                                       counts
}

type events struct {
	mu      sync.Mutex
	window  map[event]*total
	pending sync.Map
}

// Keep private deployment names out of diagnostics even when the name has
// a familiar prefix. The private ledger groups by the actual published ID.
var publicModel = regexp.MustCompile(`^(?:` +
	`(?:gpt-\d{1,2}(?:\.\d{1,2}|o)?|o\d{1,2})(?:-(?:astra|terra|luna|sol|mini|nano|pro|codex|spark|max|chat|latest|preview|turbo)){0,3}(?:-\d{4}-\d{2}-\d{2})?|` +
	`glm-\d{1,2}(?:\.\d{1,2})?(?:-(?:flash|air|plus|x|lite)){0,2}|` +
	`deepseek-(?:v\d{1,2}(?:\.\d{1,2})?(?:-(?:flash|pro))?|flash|chat|reasoner|coder|pro)(?:-\d{4})?)$`)

func (e *events) add(kind, vendor string, status int, elapsed time.Duration) {
	e.record(event{kind: kind, vendor: vendor, status: status}, elapsed, counts{}, nil)
}

func (e *events) model(kind string, status int, group billing, elapsed time.Duration, c counts, x *transfer) {
	if !publicModel.MatchString(group.Model) {
		group.Model = "custom"
	}
	key := event{kind: kind, vendor: group.Vendor, status: status, group: group, via: x.via, format: x.format, stage: x.stage}
	e.record(key, elapsed, c, x)
}

func (e *events) record(key event, elapsed time.Duration, c counts, x *transfer) {
	switch key.vendor {
	case "gpt", "glm", "deepseek":
	default:
		key.vendor = "-"
		key.group = billing{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.window == nil {
		e.window = make(map[event]*total)
	}
	t := e.window[key]
	if t == nil {
		t = &total{}
		e.window[key] = t
	}
	t.elapsed.add(elapsed)
	if x != nil {
		t.usage = t.usage.plus(c)
		if x.cacheReported {
			t.cacheReported++
		}
		if x.cacheKey {
			t.cacheKey++
		}
		if x.codexSession {
			t.codexSession++
		}
		t.received += x.received
		t.sent += x.sent
		t.upload.add(x.upload)
		if key.group.Provider != "" {
			t.persist.add(x.persist)
		}
		if x.headers > 0 {
			t.headers.add(x.headers)
		}
		if x.first > 0 {
			t.first.add(x.first)
		}
		if x.firstEvent > 0 {
			t.firstEvent.add(x.firstEvent)
		}
		if x.write > 0 {
			t.write.add(x.write)
		}
		t.maxWrite = max(t.maxWrite, x.maxWrite)
		t.maxRead = max(t.maxRead, x.maxRead)
	}
}

func (e *events) flush(out *log.Logger) {
	e.mu.Lock()
	window := e.window
	e.window = nil
	e.mu.Unlock()
	for k, t := range window {
		var s strings.Builder
		fmt.Fprintf(&s, "event=%s vendor=%s status=%d count=%d avg_ms=%d max_ms=%d",
			k.kind, k.vendor, k.status, t.elapsed.n, t.elapsed.sum.Milliseconds()/t.elapsed.n, t.elapsed.peak.Milliseconds())
		if k.stage == "upload" {
			fmt.Fprintf(&s, " via=%s stage=upload upload_bytes=%d", k.via, t.received)
			t.upload.appendTo(&s, "upload")
		} else if k.group.Provider != "" {
			fmt.Fprintf(&s, " via=%s provider=%s model=%s tier=%s format=%s stage=%s", k.via, k.group.Provider, k.group.Model, k.group.Tier, k.format, k.stage)
			if k.group.Plan != "" {
				fmt.Fprintf(&s, " plan=%s plan_source=%s plan_conflict=%t", k.group.Plan, k.group.source, k.group.conflict)
			}
			t.upload.appendTo(&s, "upload")
			t.headers.appendTo(&s, "headers")
			t.first.appendTo(&s, "first_write")
			t.firstEvent.appendTo(&s, "first_event")
			t.write.appendTo(&s, "write")
			t.persist.appendTo(&s, "persist")
			fmt.Fprintf(&s, " slowest_write_ms=%d slowest_read_ms=%d upload_bytes=%d decoded_bytes=%d response_bytes=%d measured=%d input=%d output=%d cached=%d",
				t.maxWrite.Milliseconds(), t.maxRead.Milliseconds(), t.received, t.usage.Bytes, t.sent, t.usage.Measured, t.usage.Input, t.usage.Output, t.usage.Cached)
			fmt.Fprintf(&s, " cache_reported=%d cache_key_present=%d", t.cacheReported, t.cacheKey)
			if k.group.Provider == "codex" {
				fmt.Fprintf(&s, " codex_session=%d", t.codexSession)
			}
		}
		out.Print(s.String())
	}
}

// ConnState observes the first HTTP activity on each new tunnel. This
// interval includes the inner TLS handshake and the initial header read.
func (g *gateway) ConnState(conn net.Conn, state http.ConnState) {
	c, ok := conn.(*tls.Conn)
	if !ok {
		return
	}
	switch state {
	case http.StateNew:
		g.events.pending.Store(c, time.Now())
	case http.StateActive, http.StateClosed:
		at, ok := g.events.pending.LoadAndDelete(c)
		if !ok {
			return
		}
		kind := "relay_first_http"
		if state == http.StateClosed {
			kind = "relay_no_http"
			if !c.ConnectionState().HandshakeComplete {
				kind = "relay_tls_failed"
			}
		}
		g.events.add(kind, "", 0, time.Since(at.(time.Time)))
	}
}

// StartDiagnostics returns a shutdown function that drains the last window.
func (g *gateway) StartDiagnostics() func() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(15 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				g.events.flush(diagnostics.Log)
			case <-stop:
				g.events.flush(diagnostics.Log)
				return
			}
		}
	}()
	return func() { close(stop); <-done }
}

func (g *gateway) writeQuotas(w http.ResponseWriter, quotas map[string]allowance, start time.Time) {
	for vendor, q := range quotas {
		if q.Status == "unavailable" {
			g.events.add("quota_unavailable", vendor, 200, time.Since(start))
		}
	}
	jsonOut(w, quotas)
}
