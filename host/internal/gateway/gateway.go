package gateway

import (
	"compress/gzip"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ChangeHow/turngate/host/internal/devicekey"
	"github.com/klauspost/compress/zstd"
)

const maxBody = 32 << 20

// Keep the inventory acceptable to the Connector before publishing any route.
var modelID = regexp.MustCompile(`^[\w./:-]{1,128}$`)

type gateway struct {
	models  []route
	keys    []string
	devices devicekey.Dir
	events  events
	stats   *ledger
	client  *http.Client
}

func jsonOut(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (g *gateway) authorized(req *http.Request) bool {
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

func (g *gateway) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	start := time.Now()
	w.Header().Set("Cache-Control", "no-store")
	// OpenCode's one-shot generation runs outside the session retry hook.
	w.Header().Set("X-Should-Retry", "false")
	if !g.authorized(req) {
		g.events.add("unauthorized", "", 401, time.Since(start))
		http.Error(w, "unauthorized", 401)
		return
	}
	path := req.URL.Path
	if req.Method == "GET" {
		switch path {
		case "/v1/models":
			g.events.add("models", "", 200, time.Since(start))
			w.Header().Set("Accept-Encoding", "zstd, gzip")
			jsonOut(w, map[string]any{"data": g.models})
		case "/v1/quota":
			g.writeQuotas(w, g.quotas(req.Context()), start)
		case "/v1/usage":
			jsonOut(w, g.stats.snapshot())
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
	req.Body = http.MaxBytesReader(w, req.Body, maxBody)
	b, err := readBody(req)
	var obj map[string]json.RawMessage
	if err != nil || json.Unmarshal(b, &obj) != nil {
		g.events.add("invalid_body", "", 400, time.Since(start))
		http.Error(w, "invalid body", 400)
		return
	}
	var model string
	json.Unmarshal(obj["model"], &model)
	for _, r := range g.models {
		if path != "/v1"+r.Path || model != r.ID {
			continue
		}
		upstream, err := r.adapter.request(req.Context(), obj, b)
		if err != nil {
			g.events.add("invalid_plan", r.Vendor, 400, time.Since(start))
			http.Error(w, "invalid plan request", 400)
			return
		}
		// A large upload can outlive a revocation. Re-check before dispatch.
		if g.devices != "" && !g.authorized(req) {
			g.events.add("unauthorized", "", 401, time.Since(start))
			http.Error(w, "unauthorized", 401)
			return
		}
		usage := counts{Calls: 1, Bytes: int64(len(b)), Failures: 1}
		outcome, status := "upstream_transport", 502
		defer func() {
			g.events.add(outcome, r.Vendor, status, time.Since(start))
			g.stats.record(r.Vendor, usage)
		}()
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
		defer res.Body.Close()
		status = res.StatusCode
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			outcome = "upstream_rejected"
			http.Error(w, "upstream rejected request", res.StatusCode)
			return
		}
		w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
		w.WriteHeader(res.StatusCode)
		if !forward(w, res.Body, strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream"), &usage, r.adapter.observe) {
			outcome = "interrupted"
			if req.Context().Err() != nil {
				outcome = "canceled"
			}
			usage.Interrupted = 1
			panic(http.ErrAbortHandler)
		}
		switch {
		case usage.Interrupted > 0:
			outcome = "interrupted"
		case usage.Failures > 0:
			outcome = "model_failed"
		case usage.Measured == 0:
			outcome = "missing_usage"
		default:
			outcome = "completed"
		}
		return
	}
	g.events.add("unknown_model", "", 404, time.Since(start))
	http.Error(w, "unknown model or protocol", 404)
}

// New constructs one routing table and ledger for both ingress paths.
func New(env func(string) string) (*gateway, error) {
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
	switch env("GLM_PLAN") {
	case "", "coding", "api":
	default:
		return nil, errors.New("GLM_PLAN must be coding or api")
	}
	models := catalog(env, providers)
	if len(models) == 0 {
		return nil, errors.New("configure model IDs and credentials")
	}
	seen := map[string]bool{}
	for _, r := range models {
		if access[r.adapter.credential] || (devices != "" && devicekey.Reserved(r.adapter.credential)) {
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
	stats, err := openLedger(env("USAGE_FILE"))
	if err != nil {
		return nil, errors.New("usage file unavailable")
	}
	return &gateway{models: models, keys: keys, devices: devices, stats: stats,
		client: &http.Client{Timeout: 15 * time.Minute, CheckRedirect: noRedirect}}, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
