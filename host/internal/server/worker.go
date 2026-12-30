package server

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/ChangeHow/turngate/host/internal/diagnostics"
	"github.com/hashicorp/yamux"
)

// Older binaries must reject the extra argument, never start a second Host.
const workerArg = "worker-v1"

func IsWorker() bool {
	return len(os.Args) > 1 && os.Args[len(os.Args)-1] == workerArg
}

type worker struct {
	*httputil.ReverseProxy
	cmd      *exec.Cmd
	checksum string
	exited   chan struct{}
	session  *yamux.Session
	control  net.Conn
}

func private(path string, dir bool) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return false
	}
	if dir {
		return info.IsDir()
	}
	return info.Mode().IsRegular() && info.Mode().Perm()&0500 == 0500
}

func workerConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.StreamOpenTimeout = 10 * time.Second
	cfg.StreamCloseTimeout = 10 * time.Second
	return cfg
}

// No worker listener or management socket is exposed on the machine. Only
// the parent can open streams, and stream one is reserved for lifecycle RPC.
func startWorker(ctx context.Context, path string) *worker {
	if !private(filepath.Dir(path), true) || !private(path, false) {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	sum := sha256.New()
	_, err = io.Copy(sum, file)
	file.Close()
	if err != nil {
		return nil
	}
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil
	}
	local := os.NewFile(uintptr(fds[0]), "parent")
	remote := os.NewFile(uintptr(fds[1]), "worker")
	conn, err := net.FileConn(local)
	local.Close()
	if err != nil {
		remote.Close()
		return nil
	}
	session, err := yamux.Client(conn, workerConfig())
	if err != nil {
		remote.Close()
		conn.Close()
		return nil
	}
	// Forward only the dedicated aggregate logger. Child stdout and stderr
	// cannot reach the private log; only the parent rotates that log.
	reader, writer, err := os.Pipe()
	if err != nil {
		remote.Close()
		session.Close()
		return nil
	}
	cmd := exec.Command(path, append(os.Args[1:], workerArg)...)
	cmd.ExtraFiles = []*os.File{remote, writer}
	err = cmd.Start()
	remote.Close()
	writer.Close()
	if err != nil {
		reader.Close()
		session.Close()
		return nil
	}
	w := &worker{cmd: cmd, checksum: hex.EncodeToString(sum.Sum(nil)), session: session, exited: make(chan struct{})}
	go func() {
		defer reader.Close()
		lines := bufio.NewScanner(reader)
		for lines.Scan() {
			diagnostics.Log.Print(lines.Text())
		}
	}()
	go func() {
		cmd.Wait()
		close(w.exited)
		session.Close()
	}()
	stop := context.AfterFunc(ctx, func() { session.Close() })
	defer stop()
	w.control, err = session.Open()
	if err == nil {
		_, err = w.call(workerArg, nil)
	}
	if err != nil {
		w.close(false)
		return nil
	}
	w.ReverseProxy = workerProxy(session)
	return w
}

func (w *worker) close(served bool) {
	w.session.Close()
	if !served {
		// Preflight only reads state. A stalled candidate has no requests
		// or grant writes to finish before we can report a rejection.
		w.cmd.Process.Kill()
		<-w.exited
		return
	}
	// An interrupted request may have left a 15 s grant rotation
	// running. Give it time to finish and write the new token.
	select {
	case <-w.exited:
	case <-time.After(30 * time.Second):
		w.cmd.Process.Kill()
		<-w.exited
	}
}

// A fresh stream for each request prevents HTTP transport retries. Copy
// only gateway inputs. In particular clients cannot supply the ingress name,
// idempotency keys, forwarding headers or an upgrade request.
func workerProxy(session *yamux.Session) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: &http.Transport{
			DisableCompression: true, DisableKeepAlives: true,
			DialContext: func(context.Context, string, string) (net.Conn, error) { return session.Open() },
		},
		Rewrite: func(p *httputil.ProxyRequest) {
			in, out := p.In, p.Out
			out.Host = "local"
			if in.TLS != nil {
				out.Host = "relay"
			}
			out.URL = &url.URL{Scheme: "http", Host: out.Host, Path: in.URL.Path, RawQuery: in.URL.RawQuery}
			out.Header = http.Header{
				"Authorization":    in.Header.Values("Authorization"),
				"Content-Encoding": in.Header.Values("Content-Encoding"),
			}
			if in.Method == "GET" && in.URL.Path == "/v1/usage" && in.Header.Get("Accept-Encoding") == "gzip" {
				out.Header.Set("Accept-Encoding", "gzip")
			}
			out.GetBody, out.Trailer = nil, nil
		},
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Should-Retry", "false")
			http.Error(w, "gateway unavailable", http.StatusBadGateway)
		},
	}
}

type command struct {
	Op   string
	Data json.RawMessage
}

type reply struct {
	OK   bool
	Data json.RawMessage
}

var errWorker = errors.New("Host worker not ready")

// Only the supervisor event loop uses the control stream.
func (w *worker) call(op string, data json.RawMessage) (json.RawMessage, error) {
	timeout := 10 * time.Second
	switch op {
	case "adopt":
		// Admission is paused only for the final read. Leave room in the
		// Connector's 8 s GET deadline for a 6 s quota lookup on rollback.
		timeout = 1500 * time.Millisecond
	case "checkpoint", "reload":
		timeout = 30 * time.Second
	}
	w.control.SetDeadline(time.Now().Add(timeout))
	defer w.control.SetDeadline(time.Time{})
	var result reply
	if json.NewEncoder(w.control).Encode(command{op, data}) != nil ||
		json.NewDecoder(w.control).Decode(&result) != nil {
		// A late reply must never be consumed as the next command's ACK.
		w.session.Close()
		return nil, errWorker
	}
	if !result.OK {
		return nil, errWorker
	}
	return result.Data, nil
}

func (w *worker) Warm(context.Context) error {
	_, err := w.call("warm", nil)
	return err
}

func (w *worker) Reload() error {
	_, err := w.call("reload", nil)
	return err
}

func (w *worker) Checkpoint() (json.RawMessage, error) {
	return w.call("checkpoint", nil)
}

func serveWorker(parent context.Context, h host) error {
	socket := os.NewFile(3, "worker")
	out := os.NewFile(4, "diagnostics")
	if socket == nil || out == nil {
		return errWorker
	}
	defer out.Close()
	diagnostics.Log.SetOutput(out)
	diagnostics.Log.SetFlags(0)
	conn, err := net.FileConn(socket)
	socket.Close()
	if err != nil {
		return errWorker
	}
	session, err := yamux.Server(conn, workerConfig())
	if err != nil {
		conn.Close()
		return errWorker
	}
	defer session.Close()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { session.Close() })
	defer stop()
	control, err := session.Accept()
	if err != nil {
		return errWorker
	}
	defer h.StartDiagnostics()()
	defer h.Wait(context.Background())
	var mu sync.RWMutex
	live := false
	srv := httpServer(ctx, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.RLock()
		defer mu.RUnlock()
		if !live {
			panic(http.ErrAbortHandler)
		}
		h.ServeRequest(w, r, r.Host != "local")
	}))
	go srv.Serve(streamListener{session})
	defer func() { cancel(); shutdown(srv) }()
	in, send := json.NewDecoder(control), json.NewEncoder(control)
	var c command
	if in.Decode(&c) != nil || c.Op != workerArg || send.Encode(reply{OK: true}) != nil {
		return errWorker
	}
	for in.Decode(&c) == nil {
		var result reply
		switch c.Op {
		case "adopt":
			mu.Lock()
			live = h.Adopt(c.Data) == nil
			result.OK = live
			mu.Unlock()
		case "warm":
			result.OK = h.Warm(ctx) == nil
		case "reload":
			result.OK = h.Reload() == nil
		case "checkpoint":
			// A canceled client may already have left the parent while its
			// worker is still accounting for the interrupted model call.
			mu.Lock()
			result.Data, err = h.Checkpoint()
			result.OK, live = err == nil, err != nil
			mu.Unlock()
		case "resume":
			mu.Lock()
			result.OK, live = true, true
			mu.Unlock()
		default:
			return errWorker
		}
		if send.Encode(result) != nil {
			return errWorker
		}
	}
	return nil
}
