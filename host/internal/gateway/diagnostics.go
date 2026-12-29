package gateway

import (
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/ChangeHow/turngate/host/internal/diagnostics"
)

type event struct {
	kind, vendor string
	status       int
}

type total struct {
	count        int64
	elapsed, max time.Duration
}

type events struct {
	mu     sync.Mutex
	window map[event]total
}

// Bucket only by internal classifications, registered vendor and HTTP status.
// No request-derived strings, device identifiers or raw errors enter the log.
func (e *events) add(kind, vendor string, status int, elapsed time.Duration) {
	switch vendor {
	case "gpt", "glm", "deepseek":
	default:
		vendor = "-"
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.window == nil {
		e.window = make(map[event]total)
	}
	key := event{kind, vendor, status}
	t := e.window[key]
	t.count++
	t.elapsed += elapsed
	t.max = max(t.max, elapsed)
	e.window[key] = t
}

func (e *events) flush(out *log.Logger) {
	e.mu.Lock()
	window := e.window
	e.window = nil
	e.mu.Unlock()
	for k, t := range window {
		out.Printf("event=%s vendor=%s status=%d count=%d avg_ms=%d max_ms=%d",
			k.kind, k.vendor, k.status, t.count, t.elapsed.Milliseconds()/t.count, t.max.Milliseconds())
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
