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

	"github.com/klauspost/compress/zstd"
)

const maxBody = 32 << 20

// Keep the inventory acceptable to the Connector before publishing any route.
var modelID = regexp.MustCompile(`^[\w./:-]{1,128}$`)

type gateway struct {
	models []route
	keys   []string
	stats  *ledger
	client *http.Client
}

func jsonOut(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func authorized(req *http.Request, keys []string) bool {
	for _, k := range keys {
		if k != "" && subtle.ConstantTimeCompare([]byte(req.Header.Get("Authorization")), []byte("Bearer "+k)) == 1 {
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
	w.Header().Set("Cache-Control", "no-store")
	// OpenCode's one-shot generation runs outside the session retry hook.
	w.Header().Set("X-Should-Retry", "false")
	if !authorized(req, g.keys) {
		http.Error(w, "unauthorized", 401)
		return
	}
	path := req.URL.Path
	if req.Method == "GET" {
		switch path {
		case "/v1/models":
			w.Header().Set("Accept-Encoding", "zstd, gzip")
			jsonOut(w, map[string]any{"data": g.models})
		case "/v1/quota":
			jsonOut(w, g.quotas(req.Context()))
		case "/v1/usage":
			jsonOut(w, g.stats.snapshot())
		case "/health":
			jsonOut(w, map[string]bool{"ok": true})
		default:
			http.NotFound(w, req)
		}
		return
	}
	if req.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	req.Body = http.MaxBytesReader(w, req.Body, maxBody)
	b, err := readBody(req)
	var obj map[string]json.RawMessage
	if err != nil || json.Unmarshal(b, &obj) != nil {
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
			http.Error(w, "invalid plan request", 400)
			return
		}
		usage := counts{Calls: 1, Bytes: int64(len(b)), Failures: 1}
		defer func() { g.stats.record(r.Vendor, usage) }()
		res, err := g.client.Do(upstream)
		if err != nil {
			if req.Context().Err() != nil || errors.Is(err, context.DeadlineExceeded) {
				usage.Interrupted = 1
			}
			http.Error(w, "upstream unavailable", 502)
			return
		}
		defer res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			http.Error(w, "upstream rejected request", res.StatusCode)
			return
		}
		w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
		w.WriteHeader(res.StatusCode)
		if !forward(w, res.Body, strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream"), &usage, r.adapter.observe) {
			usage.Interrupted = 1
			panic(http.ErrAbortHandler)
		}
		return
	}
	http.Error(w, "unknown model or protocol", 404)
}

// New constructs one routing table and ledger for both ingress paths.
func New(env func(string) string) (*gateway, error) {
	keys := strings.Split(env("GATEWAY_KEYS"), ",")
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
		if access[r.adapter.credential] {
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
	return &gateway{models, keys, stats, &http.Client{Timeout: 15 * time.Minute, CheckRedirect: noRedirect}}, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
