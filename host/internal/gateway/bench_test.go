package gateway

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const benchKey = "synthetic-bench-key-not-a-real-key"
const firstEvent = "data: {\"choices\":[{\"delta\":{\"content\":\"stream\"}}]}\n\n"
const lastEvent = "data: {\"usage\":{\"prompt_tokens\":12345,\"completion_tokens\":279,\"prompt_cache_hit_tokens\":9000}}\n\ndata: [DONE]\n\n"

// Payload size follows the user's text estimates. Repeated source is useful for
// timing the parser, but cannot predict the compression ratio of a real session.
func fixture(t testing.TB, size int) []byte {
	t.Helper()
	source, err := os.ReadFile("gateway.go")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(string(source))
	code := b[1 : len(b)-1]
	h := `{"model":"fixture","stream":true,"messages":[{"role":"user","content":"`
	tail := `"}]}`
	var out bytes.Buffer
	out.WriteString(h)
	for out.Len()+len(code)+len(tail) <= size {
		out.Write(code)
	}
	out.WriteString(strings.Repeat("x", size-out.Len()-len(tail)))
	out.WriteString(tail)
	return out.Bytes()
}

func benchGateway(t testing.TB, up string) *gateway {
	return fixtureGatewayForModel(t, up, "fixture")
}

func fixtureCatalog(t testing.TB, env map[string]string, registry map[string]providerFactory) *inventory {
	t.Helper()
	c, err := catalog(func(k string) string { return env[k] }, registry)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func fixtureGatewayForModel(t testing.TB, up, id string) *gateway {
	t.Helper()
	stats, err := openLedger(filepath.Join(t.TempDir(), "usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	g := &gateway{keys: []string{benchKey}, stats: stats, client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: noRedirect}}
	stats.writer.events = &g.events
	t.Cleanup(func() { g.stats.drain(context.Background()) })
	configured := fixtureCatalog(t, map[string]string{"DEEPSEEK_MODELS": id}, map[string]providerFactory{
		"deepseek": func(func(string) string) plan {
			return plan{protocol: "/chat/completions", endpoint: up, credential: "upstream-test-only", prepare: chatUsage}
		},
	})
	g.active.Store(&routing{configured: configured})
	return g
}

func benchRequest(client *http.Client, url string, payload []byte, zip bool, expected string) (time.Duration, time.Duration, error) {
	start := time.Now()
	var buf bytes.Buffer
	if zip {
		z := gzip.NewWriter(&buf)
		z.Write(payload)
		z.Close()
		payload = buf.Bytes()
	}
	req, err := http.NewRequest("POST", url, bytes.NewReader(payload))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+benchKey)
	req.Header.Set("Content-Type", "application/json")
	if zip {
		req.Header.Set("Content-Encoding", "gzip")
	}
	r, err := client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer r.Body.Close()
	reader := bufio.NewReader(r.Body)
	first, err := reader.ReadString('\n')
	blank, sepErr := reader.ReadString('\n')
	if sepErr != nil || blank != "\n" {
		return 0, 0, fmt.Errorf("missing first event separator")
	}
	first += blank
	ttft := time.Since(start)
	rest, e := io.ReadAll(reader)
	if err != nil || e != nil || r.StatusCode != 200 || first+string(rest) != expected {
		return 0, 0, fmt.Errorf("invalid stream (status %d)", r.StatusCode)
	}
	return ttft, time.Since(start), nil
}

func BenchmarkGateway(b *testing.B) {
	stream := strings.Repeat(firstEvent, 64) + lastEvent
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, firstEvent)
		w.(http.Flusher).Flush()
		io.WriteString(w, stream[len(firstEvent):])
	}))
	defer upstream.Close()
	for _, size := range []int{662472, 1477544, 3174568} {
		payload := fixture(b, size)
		for _, workers := range []int{1, 2, 4} {
			for _, mode := range []string{"direct", "gateway", "gzip"} {
				b.Run(fmt.Sprintf("%dB/c%d/%s", size, workers, mode), func(b *testing.B) {
					g := benchGateway(b, upstream.URL)
					proxy := httptest.NewServer(g)
					defer proxy.Close()
					client := &http.Client{Timeout: 20 * time.Second}
					url := proxy.URL + "/v1/chat/completions"
					if mode == "direct" {
						url = upstream.URL
					}
					first, full := make([]time.Duration, b.N), make([]time.Duration, b.N)
					b.SetBytes(int64(size))
					b.ReportAllocs()
					var wg sync.WaitGroup
					b.ResetTimer()
					for worker := range workers {
						wg.Go(func() {
							for i := worker; i < b.N; i += workers {
								a, z, err := benchRequest(client, url, payload, mode == "gzip", stream)
								if err != nil {
									b.Error(err)
									return
								}
								first[i], full[i] = a, z
							}
						})
					}
					wg.Wait()
					b.StopTimer()
					for k, values := range map[string][]time.Duration{"first": first, "full": full} {
						sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
						for _, p := range []int{50, 95, 99} {
							b.ReportMetric(float64(values[(len(values)*p-1)/100])/1e6, fmt.Sprintf("p%d-%s-ms", p, k))
						}
					}
					if mode != "direct" {
						checkLedger(b, g, int64(b.N), int64(size))
					}
				})
			}
		}
	}
}

func checkLedger(t testing.TB, g *gateway, n, size int64) {
	t.Helper()
	if err := g.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	l, err := openLedger(g.stats.path)
	if err != nil {
		t.Fatal(err)
	}
	var sum counts
	for _, day := range l.days {
		c := day["deepseek"]
		sum.Calls += c.Calls
		sum.Measured += c.Measured
		sum.Failures += c.Failures
		sum.Interrupted += c.Interrupted
		sum.Input += c.Input
		sum.Output += c.Output
		sum.Cached += c.Cached
		sum.Bytes += c.Bytes
	}
	want := counts{Calls: n, Measured: n, Input: 12345 * n, Output: 279 * n, Cached: 9000 * n, Bytes: n * size}
	if sum != want {
		t.Fatalf("ledger after reopen: %+v; want %+v", sum, want)
	}
}

func TestFirstEventBeforeUpstreamCompletion(t *testing.T) {
	release := make(chan struct{})
	raw := fixture(t, 662472)
	u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer upstream-test-only" || !bytes.Contains(b, []byte(`"include_usage":true`)) {
			t.Error("bad upstream credentials or usage option")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, firstEvent)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, lastEvent)
	}))
	defer u.Close()
	g := benchGateway(t, u.URL)
	s := httptest.NewServer(g)
	defer s.Close()
	req, _ := http.NewRequest("POST", s.URL+"/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+benchKey)
	res, err := (&http.Client{Timeout: 4 * time.Second}).Do(req)
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	defer res.Body.Close()
	first := make([]byte, len(firstEvent))
	_, err = io.ReadFull(res.Body, first)
	close(release)
	rest, e := io.ReadAll(res.Body)
	if err != nil || e != nil || string(first) != firstEvent || string(rest) != lastEvent {
		t.Fatal("stream reordered or buffered")
	}
	checkLedger(t, g, 1, int64(len(raw)))
}
