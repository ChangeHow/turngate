package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/ChangeHow/turngate/host/internal/diagnostics"
)

type generation interface {
	http.Handler
	Reload() error
	Warm(context.Context) error
	Checkpoint() (json.RawMessage, error)
}

type host interface {
	generation
	ConnState(net.Conn, http.ConnState)
	Authorized(*http.Request) bool
	BufferUpload(http.ResponseWriter, *http.Request) bool
	ServeRequest(http.ResponseWriter, *http.Request, bool)
	StartDiagnostics() func()
	Wait(context.Context) error
	Adopt(json.RawMessage) error
}

// Keep the LaunchAgent PID, both listeners, yamux registration and every
// authenticated TLS connection. Choose the generation per HTTP request.
type ingress struct {
	host
	mu      sync.Mutex
	current generation
	busy    int
	ready   chan struct{}
	idle    chan struct{}
	attempt uint64
	result  string
}

func (s *ingress) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	buffer := r.Method == http.MethodPost
	for s.ready != nil {
		ready := s.ready
		s.mu.Unlock()
		if buffer && !s.BufferUpload(w, r) {
			return
		}
		buffer = false
		select {
		case <-r.Context().Done():
			return
		case <-ready:
		}
		s.mu.Lock()
	}
	s.busy++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.busy--
		if s.busy == 0 {
			s.notify()
		}
		s.mu.Unlock()
	}()
	if r.Context().Err() == nil {
		// Keep the capability probe and last completed attempt local. The
		// CLI must never send SIGUSR1 to an older Host or a launcher.
		if r.TLS == nil && r.Method == http.MethodGet && r.URL.Path == "/v1/models" &&
			r.URL.Query().Get("configured") == "1" && s.Authorized(r) {
			s.mu.Lock()
			w.Header().Set("Turngate-Upgrade", fmt.Sprintf("%s %d %s", workerArg, s.attempt, s.result))
			s.mu.Unlock()
		}
		s.current.ServeHTTP(w, r)
	}
}

func (s *ingress) completed(result string) {
	s.mu.Lock()
	s.attempt++
	s.result = result
	s.mu.Unlock()
}

func (s *ingress) notify() {
	select {
	case s.idle <- struct{}{}:
	default:
	}
}

// Keep arrivals on the live generation while a long response is
// streaming. Only the final state transfer briefly queues new requests.
func (s *ingress) pauseIfIdle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy != 0 {
		return false
	}
	s.ready = make(chan struct{})
	return true
}

func (s *ingress) switchTo(next *worker) error {
	defer func() {
		s.mu.Lock()
		close(s.ready)
		s.ready = nil
		s.mu.Unlock()
	}()
	data, err := s.current.Checkpoint()
	if err != nil {
		return err
	}
	if _, err := next.call("adopt", data); err != nil {
		if old, ok := s.current.(*worker); ok {
			if _, err := old.call("resume", nil); err != nil {
				old.session.Close()
			}
		}
		return err
	}
	s.current = next
	s.completed(next.checksum)
	return nil
}

func Run(ctx context.Context, env func(string) string, h host) error {
	if IsWorker() {
		return serveWorker(ctx, h)
	}
	defer h.StartDiagnostics()()
	defer h.Wait(context.Background())
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	changes := make(chan os.Signal, 2)
	signal.Notify(changes, syscall.SIGUSR1, syscall.SIGUSR2)
	defer signal.Stop(changes)
	path, pathErr := os.Executable()
	s := &ingress{host: h, current: h, idle: make(chan struct{}, 1), result: "initial"}
	done := make(chan error, 1)
	go func() { done <- serve(ctx, env, s) }()

	var active, next *worker
	var lost, failed <-chan struct{}
	var expires <-chan time.Time
	reject := func() {
		if next != nil {
			next.close(false)
			next, failed, expires = nil, nil, nil
		}
		s.completed("rejected")
		diagnostics.Log.Print("host upgrade rejected")
	}
	defer func() {
		if next != nil {
			next.close(false)
		}
		if active != nil {
			active.close(true)
		}
	}()
	for {
		select {
		case err := <-done:
			return err
		case <-lost:
			// Never resume a retired ledger or replay an ambiguous POST.
			// Let the service manager restart from the durable state.
			cancel()
			<-done
			return errors.New("active Host worker stopped")
		case <-failed:
			reject()
		case <-expires:
			reject()
		case sig := <-changes:
			if sig == syscall.SIGUSR2 {
				if next != nil {
					reject()
				}
				start := time.Now()
				result := "applied"
				if s.current.Reload() != nil {
					result = "rejected"
				}
				diagnostics.Log.Printf("provider reload %s elapsed_ms=%d", result, time.Since(start).Milliseconds())
				continue
			}
			if next != nil {
				continue
			}
			if pathErr == nil {
				next = startWorker(ctx, path+".next")
			}
			if next == nil || s.current.Warm(ctx) != nil {
				reject()
				continue
			}
			failed, expires = next.session.CloseChan(), time.After(16*time.Minute)
			diagnostics.Log.Print("host upgrade draining")
			s.notify()
		case <-s.idle:
			if next == nil || !s.pauseIfIdle() {
				continue
			}
			err := s.switchTo(next)
			if err != nil {
				reject()
				continue
			}
			old := active
			active, lost = next, next.session.CloseChan()
			next, failed, expires = nil, nil, nil
			diagnostics.Log.Printf("host upgrade applied worker_pid=%d", active.cmd.Process.Pid)
			if old != nil {
				old.close(true)
			}
		}
	}
}
