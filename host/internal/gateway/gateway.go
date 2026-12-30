package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ChangeHow/turngate/host/internal/accounts"
	"github.com/ChangeHow/turngate/host/internal/devicekey"
	"github.com/klauspost/compress/zstd"
)

const maxBody = 32 << 20

// Keep the inventory acceptable to the Connector before publishing any route.
var modelID = regexp.MustCompile(`^[\w./:-]{1,128}$`)

// A request keeps one routing generation. The two listeners, device checks,
// HTTP client, diagnostics and ledger live across account changes.
type routing struct {
	models    []route
	discovery *modelDiscovery
	profile   accounts.Profile
	legacy    *accounts.LegacySource
	quota     atomic.Pointer[codexSnapshot]
}

type gateway struct {
	active     atomic.Pointer[routing]
	reload     sync.Mutex
	reloads    atomic.Uint64
	pid        int // PID of the listener process signaled by the local CLI.
	env        func(string) string
	keys       []string
	devices    devicekey.Dir
	events     events
	stats      *ledger
	client     *http.Client
	quotaReads sync.WaitGroup
}

func jsonOut(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (g *gateway) Authorized(req *http.Request) bool {
	values := req.Header.Values("Authorization")
	if len(values) != 1 {
		return false
	}
	token, ok := strings.CutPrefix(values[0], "Bearer ")
	if !ok {
		return false
	}
	if g.devices != "" {
		ok, err := g.devices.Check(token)
		if err != nil {
			g.events.add("key_store_error", "", 0, 0)
		}
		return ok
	}
	for _, k := range g.keys {
		if k != "" && subtle.ConstantTimeCompare([]byte(token), []byte(k)) == 1 {
			return true
		}
	}
	return false
}

func readBody(req *http.Request) ([]byte, error) {
	var in io.Reader = req.Body
	switch req.Header.Get("Content-Encoding") {
	case "gzip":
		gz, err := gzip.NewReader(in)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		in = gz
	case "zstd":
		z, err := zstd.NewReader(in, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxBody), zstd.WithDecoderMaxWindow(maxBody))
		if err != nil {
			return nil, err
		}
		defer z.Close()
		in = z
	case "", "identity":
	default:
		return nil, errors.New("unsupported encoding")
	}
	b, err := io.ReadAll(io.LimitReader(in, maxBody+1))
	if len(b) > maxBody {
		return nil, errors.New("too large")
	}
	return b, err
}

type uploadReader struct {
	io.ReadCloser
	n   int64
	err error
}

func (u *uploadReader) Read(p []byte) (int, error) {
	n, err := u.ReadCloser.Read(p)
	u.n += int64(n)
	if err != nil && err != io.EOF {
		u.err = err
	}
	return n, err
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	g.ServeRequest(w, req, req.TLS != nil)
}

func responseHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	// OpenCode's one-shot generation runs outside the session retry hook.
	w.Header().Set("X-Should-Retry", "false")
}

func (g *gateway) unauthorized(w http.ResponseWriter, start time.Time) {
	responseHeaders(w)
	g.events.add("unauthorized", "", 401, time.Since(start))
	http.Error(w, "unauthorized", 401)
}

// net/http only watches for a disconnect after reading the body. While
// admission is paused, read the bounded wire bytes so a canceled upload
// cannot wait unnoticed and be submitted after the handoff. The serving
// generation still checks the device again and enforces the decoded limit.
func (g *gateway) BufferUpload(w http.ResponseWriter, req *http.Request) bool {
	start := time.Now()
	if !g.Authorized(req) {
		g.unauthorized(w, start)
		return false
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxBody))
	if err != nil {
		responseHeaders(w)
		http.Error(w, "invalid body", 400)
		return false
	}
	req.Body = io.NopCloser(bytes.NewReader(b))
	return true
}

// The listener process determines the ingress, including after an upgrade.
func (g *gateway) ServeRequest(w http.ResponseWriter, req *http.Request, relay bool) {
	start := time.Now()
	if !g.Authorized(req) {
		g.unauthorized(w, start)
		return
	}
	responseHeaders(w)
	path := req.URL.Path
	if req.Method == "GET" {
		switch path {
		case "/v1/models":
			attempt := g.reloads.Load()
			r := g.active.Load()
			list := modelList{Data: r.models}
			if r.discovery != nil {
				if !relay && req.URL.Query().Get("configured") == "1" {
					// Only the loopback CLI needs the activation receipt.
					list.Revision, list.Reloads, list.PID = &r.profile.Revision, attempt, g.pid
				} else {
					_, list = g.discover(req.Context(), r)
				}
			}
			g.events.add("models", "", 200, time.Since(start))
			w.Header().Set("Accept-Encoding", "zstd, gzip")
			jsonOut(w, list)
		case "/v1/quota":
			g.writeQuotas(w, g.quotas(req.Context()), start)
		case "/v1/usage":
			w.Header().Set("Turngate-Usage-Delta", "today")
			jsonOut(w, g.stats.snapshot())
		case "/v1/usage/today":
			jsonOut(w, g.stats.currentDay())
		case "/v1/week", "/v1/week/today":
			jsonOut(w, g.stats.week(time.Now(), path == "/v1/week/today"))
		case "/health":
			jsonOut(w, map[string]bool{"ok": true})
		default:
			g.events.add("unknown_path", "", 404, time.Since(start))
			http.NotFound(w, req)
		}
		return
	}
	if req.Method != "POST" {
		g.events.add("invalid_method", "", 405, time.Since(start))
		w.WriteHeader(405)
		return
	}
	upload := &uploadReader{ReadCloser: req.Body}
	req.Body = http.MaxBytesReader(w, upload, maxBody)
	uploadStart := time.Now()
	b, err := readBody(req)
	x := transfer{start: start, upload: time.Since(uploadStart), received: upload.n, via: "local", format: "none", stage: "dispatch"}
	if relay {
		x.via = "relay"
	}
	var obj map[string]json.RawMessage
	if err != nil || json.Unmarshal(b, &obj) != nil {
		kind := "invalid_body"
		if upload.err != nil || req.Context().Err() != nil {
			kind = "upload_interrupted"
		}
		g.events.record(event{kind: kind, status: 400, via: x.via, stage: "upload"}, time.Since(start), counts{}, &x)
		http.Error(w, "invalid body", 400)
		return
	}
	var model string
	json.Unmarshal(obj["model"], &model)
	current, r, status := g.resolve(req.Context(), path, model)
	if req.Context().Err() != nil {
		return
	}
	switch status {
	case http.StatusServiceUnavailable:
		g.events.add("catalog_unavailable", "", status, time.Since(start))
		http.Error(w, "model catalog unavailable", status)
	case http.StatusNotFound:
		g.events.add("unknown_model", "", status, time.Since(start))
		http.Error(w, "unknown model or protocol", status)
	case http.StatusOK:
		// Identify the matched route even for a rejected request. Connector
		// can attribute timings without inspecting an opaque model payload.
		w.Header().Set("Turngate-Model", r.ID)
		tier := "standard"
		if r.Vendor == "gpt" {
			tier = requestedTier(obj)
			switch tier {
			case "fast":
				w.Header().Set("Turngate-Service-Tier", "priority")
			case "ultrafast":
				w.Header().Set("Turngate-Service-Tier", "ultrafast")
			}
		}
		upstream, err := r.adapter.request(req.Context(), obj, b)
		if errors.Is(err, errAuthorization) {
			g.events.add("upstream_auth_unavailable", r.Vendor, 503, time.Since(start))
			http.Error(w, "upstream authorization unavailable", 503)
			return
		}
		if err != nil {
			g.events.add("invalid_plan", r.Vendor, 400, time.Since(start))
			http.Error(w, "invalid plan request", 400)
			return
		}
		// A large upload can outlive a revocation. Re-check before dispatch.
		if g.devices != "" && !g.Authorized(req) {
			g.unauthorized(w, start)
			return
		}
		if req.Context().Err() != nil {
			return
		}
		group := current.billingFor(r, tier, upstream)
		if key := obj["prompt_cache_key"]; len(key) > 2 && key[0] == '"' {
			x.cacheKey = true
		}
		x.codexSession = group.Provider == "codex" && upstream.Header.Get("Session-Id") != ""
		usage := counts{Calls: 1, Bytes: int64(len(b)), Failures: 1}
		outcome, status := "upstream_transport", 502
		defer func() {
			end := time.Now()
			failure := g.stats.record(end, group.usageKey, usage, &x)
			x.persist = time.Since(end)
			if failure != "" {
				g.events.add(failure, r.Vendor, 0, x.persist)
			}
			g.events.model(outcome, status, group, end.Sub(start), usage, &x)
		}()
		dispatch := time.Now()
		res, err := g.client.Do(upstream)
		if err != nil {
			if req.Context().Err() != nil {
				outcome = "canceled"
				usage.Interrupted = 1
			} else if errors.Is(err, context.DeadlineExceeded) {
				outcome = "timeout"
				usage.Interrupted = 1
			}
			http.Error(w, "upstream unavailable", 502)
			return
		}
		x.headers = time.Since(dispatch)
		defer res.Body.Close()
		group.reportedPlan(res.Header.Get("X-Codex-Plan-Type"), "header")
		status = res.StatusCode
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			x.stage = "rejected"
			outcome = "upstream_rejected"
			http.Error(w, "upstream rejected request", res.StatusCode)
			return
		}
		contentType := res.Header.Get("Content-Type")
		mediaType, _, _ := strings.Cut(contentType, ";")
		sse := strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream")
		// Codex sometimes omits Content-Type on a successful SSE response.
		// Fall back to the format requested by the plan, not the client's headers.
		switch {
		case sse:
			x.format = "sse"
		case strings.TrimSpace(contentType) == "" && upstream.Header.Get("Accept") == "text/event-stream":
			contentType, sse, x.format = "text/event-stream", true, "sse_fallback"
		default:
			x.format = "body"
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(res.StatusCode)
		observe := r.adapter.observe
		if observe == nil {
			observe = x.observeModelUsage
		}
		if !x.forward(w, res.Body, sse, &usage, group.observer(observe)) {
			outcome = "interrupted"
			if req.Context().Err() != nil {
				outcome = "canceled"
			} else if x.stage == "read_timeout" {
				outcome = "timeout"
			}
			usage.Interrupted = 1
			panic(http.ErrAbortHandler)
		}
		switch {
		case usage.Interrupted > 0:
			outcome = "interrupted"
		case x.stage == "invalid_response":
			outcome = "invalid_response"
		case usage.Failures > 0:
			outcome = "model_failed"
		case usage.Measured == 0:
			outcome = "missing_usage"
		default:
			outcome = "completed"
		}
	}
}

// New constructs one routing table and ledger for both ingress paths.
func New(env func(string) string) (*gateway, error) {
	return NewWithCodex(env, nil)
}

// NewWithCodex binds a single renewable grant to the subscription routes.
func NewWithCodex(env func(string) string, source codexToken) (*gateway, error) {
	devices := devicekey.Dir(env("GATEWAY_KEY_DIR"))
	var keys []string
	if devices != "" {
		if env("GATEWAY_KEYS") != "" || devicekey.Reserved(env("RELAY_KEY")) {
			return nil, errors.New("GATEWAY_KEY_DIR requires separate relay credentials and no GATEWAY_KEYS")
		}
		if _, err := devices.List(); err != nil {
			return nil, err
		}
	} else {
		keys = strings.Split(env("GATEWAY_KEYS"), ",")
	}
	access := map[string]bool{env("RELAY_KEY"): true}
	for _, k := range keys {
		if len(k) < 32 || strings.IndexFunc(k, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
			return nil, errors.New("require GATEWAY_KEYS with at least 32 printable ASCII characters per key")
		}
		if access[k] {
			return nil, errors.New("RELAY_KEY and all gateway keys must be distinct")
		}
		access[k] = true
	}
	g := &gateway{keys: keys, devices: devices, env: env, pid: os.Getpid(),
		client: &http.Client{Timeout: 15 * time.Minute, CheckRedirect: noRedirect}}
	if env("GATEWAY_KEYCHAIN_SERVICE") != "" {
		if err := g.Reload(); err != nil {
			return nil, err
		}
	} else {
		models, err := g.configure(env, source)
		if err != nil {
			return nil, err
		}
		g.active.Store(&routing{models: models})
	}
	stats, err := openLedger(env("USAGE_FILE"))
	if err != nil {
		return nil, err
	}
	g.stats = stats
	return g, nil
}

func (g *gateway) configure(env func(string) string, source codexToken) ([]route, error) {
	switch env("GLM_PLAN") {
	case "", "coding", "api":
	default:
		return nil, errors.New("GLM_PLAN must be coding or api")
	}
	registry := providers
	if source != nil {
		registry = maps.Clone(providers)
		registry["gpt"] = func(env func(string) string) plan { return openAIPlan(env, source) }
	}
	models := catalog(env, registry)
	if len(models) == 0 {
		return nil, errors.New("configure model IDs and credentials")
	}
	seen := map[string]bool{}
	access := map[string]bool{env("RELAY_KEY"): true}
	for _, k := range g.keys {
		access[k] = true
	}
	for _, r := range models {
		if r.adapter.credential != "" && (access[r.adapter.credential] || g.devices != "" && devicekey.Reserved(r.adapter.credential)) {
			return nil, errors.New("vendor credentials must differ from relay and gateway keys")
		}
		if !modelID.MatchString(r.ID) {
			return nil, errors.New("invalid model ID")
		}
		if seen[r.ID] {
			return nil, errors.New("duplicate model ID")
		}
		seen[r.ID] = true
	}
	return models, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
