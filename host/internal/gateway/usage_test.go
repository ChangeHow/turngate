package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

func TestForwardUsageStreams(t *testing.T) {
	tests := []struct {
		name, stream string
		delivered    bool
		want         counts
	}{
		{
			name: "GPT Responses multiline tool call",
			stream: "\ufeff: keep-alive\r\n\r\n" +
				"event: response.function_call_arguments.delta\r\n" +
				`data: {"type":"response.function_call_arguments.delta","delta":"private tool args","usage":{"input_tokens":99,"output_tokens":99}}` + "\r\n\r\n" +
				"event: response.completed\r\n" +
				"data: {\"response\":\r\n" +
				"data: {\"usage\":{\"input_tokens\":19,\"output_tokens\":4,\"input_tokens_details\":{\"cached_tokens\":12}}}}\r\n\r\n",
			delivered: true,
			want:      counts{Measured: 1, Input: 19, Output: 4, Cached: 12},
		},
		{
			name: "DeepSeek repeated usage and heartbeat",
			stream: "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"private reasoning\"}}],\"usage\":null}\n\n" +
				"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":5,\"prompt_cache_hit_tokens\":3}}\n\n" +
				"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":5,\"prompt_cache_hit_tokens\":3}}\n\n" +
				": keep-alive\n\ndata: [DONE]\n\n",
			delivered: true,
			want:      counts{Measured: 1, Input: 7, Output: 5, Cached: 3},
		},
		{
			name: "GLM final tool call with known zero output",
			stream: `data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"private arguments"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"completion_tokens":0,"prompt_tokens_details":{"cached_tokens":2}}}` +
				"\r\rdata: [DONE]\r\r",
			delivered: true,
			want:      counts{Measured: 1, Input: 7, Cached: 2},
		},
		{
			name: "DeepSeek resource interruption before final usage",
			stream: `data: {"choices":[{"finish_reason":"insufficient_system_resource"}]}` + "\n\n" +
				`data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2}}` + "\n\ndata: [DONE]\n\n",
			delivered: true,
			want:      counts{Failures: 1, Interrupted: 1, Measured: 1, Input: 7, Output: 2},
		},
		{
			name:      "GLM network error with inline usage",
			stream:    `data: {"choices":[{"finish_reason":"network_error"}],"usage":{"prompt_tokens":6,"completion_tokens":1}}` + "\n\ndata: [DONE]\n\n",
			delivered: true,
			want:      counts{Failures: 1, Interrupted: 1, Measured: 1, Input: 6, Output: 1},
		},
		{
			name:      "GLM content rejection is not a transport interruption",
			stream:    `data: {"choices":[{"finish_reason":"sensitive"}]}` + "\n\ndata: [DONE]\n\n",
			delivered: true,
			want:      counts{Failures: 1},
		},
		{
			name:      "complete with missing usage",
			stream:    "data: {\"choices\":[],\"usage\":{\"total_tokens\":13}}\n\ndata: [DONE]\n\n",
			delivered: true,
		},
		{
			name:   "interrupted before usage frame was dispatched",
			stream: "data: {\"choices\":[{\"delta\":{\"content\":\"private\"}}]}\n\ndata: {\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3}}\n",
			want:   counts{Failures: 1},
		},
		{
			name:   "interrupted after usage was reported",
			stream: "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3}}\n\n",
			want:   counts{Failures: 1, Measured: 1, Input: 5, Output: 3},
		},
		{
			name:      "vendor-declared failure is forwarded",
			stream:    "event: error\ndata: {\"error\":{\"message\":\"private upstream error\"}}\n\n",
			delivered: true,
			want:      counts{Failures: 1},
		},
		{
			name:      "vendor-declared incomplete response with billed usage",
			stream:    "data: {\"type\":\"response.incomplete\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":6}}}\n\n",
			delivered: true,
			want:      counts{Failures: 1, Measured: 1, Input: 1, Output: 6},
		},
		{
			name:      "vendor-declared cancellation with billed usage",
			stream:    "event: response.cancelled\ndata: {\"response\":{\"usage\":{\"input_tokens\":4,\"output_tokens\":1}}}\n\n",
			delivered: true,
			want:      counts{Failures: 1, Interrupted: 1, Measured: 1, Input: 4, Output: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dst := httptest.NewRecorder()
			c := counts{Calls: 1, Bytes: 89}
			delivered := new(transfer).forward(dst, iotest.OneByteReader(strings.NewReader(tt.stream)), true, &c, nil)
			tt.want.Calls, tt.want.Bytes = 1, 89
			if delivered != tt.delivered || c != tt.want {
				t.Fatalf("delivery and usage = %t, %+v; want %t, %+v", delivered, c, tt.delivered, tt.want)
			}
			if !dst.Flushed || dst.Body.String() != tt.stream {
				t.Fatal("stream was not flushed and forwarded unchanged")
			}
		})
	}
}

func TestReadErrorAroundTerminalEvent(t *testing.T) {
	for _, tt := range []struct {
		name, stream string
		err          error
		delivered    bool
		stage        string
	}{
		{"unterminated event", "event: response.completed\ndata: {\"type\":\"response.completed\"}\n", io.ErrUnexpectedEOF, false, "read"},
		{"delivered failure", "event: response.failed\ndata: {\"type\":\"response.failed\"}\n\n", io.ErrUnexpectedEOF, true, "terminal_unexpected_eof"},
		{"cancel after usage only", "data: {\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1}}\n\n", context.Canceled, false, "read"},
		{"cancel after vendor failure", "data: {\"type\":\"response.failed\"}\n\n", context.Canceled, true, "terminal_canceled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src := io.MultiReader(strings.NewReader(tt.stream), iotest.ErrReader(tt.err))
			dst := httptest.NewRecorder()
			var x transfer
			var c counts
			delivered := x.forward(dst, src, true, &c, nil)
			if delivered != tt.delivered || x.stage != tt.stage || c.Failures != 1 || dst.Body.String() != tt.stream {
				t.Fatalf("delivered=%t stage=%s failures=%d unchanged=%t", delivered, x.stage, c.Failures, dst.Body.String() == tt.stream)
			}
		})
	}
}

func TestForwardNonStreamingUsage(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		want       counts
	}{
		{
			name: "success",
			body: `{"status":"completed","usage":{"input_tokens":5,"output_tokens":2,"input_tokens_details":{"cached_tokens":1}}}`,
			want: counts{Measured: 1, Input: 5, Output: 2, Cached: 1},
		},
		{
			name: "known zero",
			body: `{"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}`,
			want: counts{Measured: 1},
		},
		{
			name: "invalid counts",
			body: `{"usage":{"input_tokens":-1,"output_tokens":2}}`,
		},
		{
			name: "vendor-declared failure",
			body: `{"status":"failed","error":{"message":"private upstream error"}}`,
			want: counts{Failures: 1},
		},
		{
			name: "DeepSeek aborted choice",
			body: `{"choices":[{"finish_reason":"aborted"}],"usage":{"prompt_tokens":9,"completion_tokens":0}}`,
			want: counts{Failures: 1, Interrupted: 1, Measured: 1, Input: 9},
		},
		{
			name: "output limit reached",
			body: `{"choices":[{"finish_reason":"length"}],"usage":{"prompt_tokens":9,"completion_tokens":1}}`,
			want: counts{Measured: 1, Input: 9, Output: 1},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dst := httptest.NewRecorder()
			var c counts
			if !new(transfer).forward(dst, strings.NewReader(tt.body), false, &c, nil) || c != tt.want || dst.Body.String() != tt.body {
				t.Fatalf("usage = %+v (want %+v); response unchanged = %t", c, tt.want, dst.Body.String() == tt.body)
			}
		})
	}
}

func TestForwardWithUsageObserver(t *testing.T) {
	stream := "event: vendor.end\ndata: {\"tokens\":4}\n\n"
	dst := httptest.NewRecorder()
	var c counts
	observe := func(data []byte, event string, c *counts) responseState {
		if event != "vendor.end" || string(bytes.TrimSpace(data)) != `{"tokens":4}` {
			t.Fatalf("unexpected observation: %q %q", event, data)
		}
		c.Measured, c.Input = 1, 4
		return responseComplete
	}
	if !new(transfer).forward(dst, strings.NewReader(stream), true, &c, observe) || c != (counts{Measured: 1, Input: 4}) || dst.Body.String() != stream {
		t.Fatalf("unexpected forward result: %+v, %q", c, dst.Body.String())
	}
}

type usageTestWriter struct {
	bytes int
	err   error
}

func (w *usageTestWriter) Header() http.Header { return nil }
func (w *usageTestWriter) WriteHeader(int)     {}
func (w *usageTestWriter) Write(b []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	w.bytes += len(b)
	return len(b), nil
}

func TestForwardLargeUsageStream(t *testing.T) {
	prefix := `data: {"type":"response.output_text.delta","delta":"`
	payload := strings.Repeat("x", maxObservedBody)
	suffix := "\"}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n"
	src := io.MultiReader(strings.NewReader(prefix), strings.NewReader(payload), strings.NewReader(suffix))
	dst := &usageTestWriter{}
	g := benchGateway(t, "")
	key := usageKey{Vendor: "gpt", Provider: "openai-api", Model: "gpt-test", Tier: "standard"}
	o := observation{group: billing{usageKey: key}, stream: &transfer{}, tools: &responsesTools{}}
	c := counts{Calls: 1}
	if !o.stream.forward(dst, src, true, &c, o.Observe) || c != (counts{Calls: 1, Measured: 1, Input: 3, Output: 1}) || dst.bytes != len(prefix)+len(payload)+len(suffix) {
		t.Fatalf("unexpected forward result: %+v, %d bytes", c, dst.bytes)
	}
	if g.stats.submit(o.Finish(time.Now(), c)) != "" || g.Wait(t.Context()) != nil {
		t.Fatal("could not persist large-stream observations")
	}
	toolReport(t, g, UsageOptions{}, "Requests: 1; complete: 0; partial: 1;")
}

func TestForwardDeliveryFailurePreservesReportedUsage(t *testing.T) {
	stream := "data: {\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n"
	var c counts
	if new(transfer).forward(&usageTestWriter{err: errors.New("synthetic downstream failure")}, strings.NewReader(stream), true, &c, nil) ||
		c != (counts{Failures: 1, Measured: 1, Input: 4, Output: 3}) {
		t.Fatalf("unexpected usage after delivery failure: %+v", c)
	}
}

// Tests that inspect files or inject write failures need the writer's result.
func (l *ledger) submit(s settlement) string {
	r := l.enqueue(submission{settlement: s})
	if r == nil {
		return "usage_dropped"
	}
	<-r.done
	return r.failure
}

// Exercise the same submission and shutdown boundary as the serving Host.
func (l *ledger) record(at time.Time, key usageKey, c counts, stream ...*transfer) string {
	x := &transfer{}
	if len(stream) != 0 {
		x = stream[0]
	}
	o := observation{group: billing{usageKey: key}, stream: x}
	failure := l.submit(o.Finish(at, c))
	if err := l.drain(context.Background()); err != nil && failure == "" {
		return "activity drain failed"
	}
	return failure
}

func TestLedgerWriteRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	l, err := openLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	key := usageKey{Vendor: "glm", Provider: "glm-coding", Model: "glm-5.4", Tier: "standard"}
	l.record(time.Now(), key, counts{Calls: 1, Failures: 1, Interrupted: 1})
	if !bytes.Contains(l.snapshot(false), []byte(`"unsaved":true`)) {
		t.Fatal("failed write hidden")
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	l.record(time.Now(), key, counts{Calls: 1})
	if !bytes.Contains(l.snapshot(false), []byte(`"unsaved":false`)) {
		t.Fatal("recovery not reported")
	}
	reopened, err := openLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	if c := reopened.days[today()]["glm"]; c.Calls != 2 || c.Interrupted != 1 || c.Failures != 1 {
		t.Fatalf("lost counts on recovery: %+v", c)
	}
}

func TestLedgerRefusesCorruptOrIncompatibleState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	for _, raw := range []string{
		`null`, `{"2026-10-02":`, `{} {}`, `{"invalid-date":{"glm":{"Calls":1}}}`,
		`{"2026-10-02":{"glm":{"Calls":1,"Measured":2}}}`,
		`{"2026-10-02":{"glm":{"Calls":1,"Failures":0,"Interrupted":1}}}`,
		`{"2026-10-02":{"glm":{"Calls":1,"Input":2,"Cached":3}}}`,
		`{"2026-10-02":{"glm":{"Calls":1,"Output":-1}}}`,
		`{"2026-10-02":{"glm":{"Calls":1,"UnrecognizedField":1}}}`,
	} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := openLedger(path); err == nil {
			t.Errorf("accepted invalid ledger: %s", raw)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != raw {
			t.Fatal("invalid ledger changed")
		}
	}
}

func TestLedgerConcurrentPersistenceAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	// Seed the original JSON format, including a previous day's counts.
	if err := os.WriteFile(path, []byte(`{"2025-01-01":{"gpt":{"Calls":2,"Failures":1,"Measured":1,"Input":6,"Output":3,"Cached":1,"Bytes":125}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	l, err := openLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	// An already completed response is measured without persisting its text.
	stream := "data: {\"type\":\"response.completed\",\"response\":{\"output\":\"private model output\",\"usage\":{\"input_tokens\":5,\"output_tokens\":2,\"input_tokens_details\":{\"cached_tokens\":1}}}}\n\n"
	c := counts{Calls: 1, Bytes: 41}
	if !new(transfer).forward(httptest.NewRecorder(), strings.NewReader(stream), true, &c, nil) {
		t.Fatal("synthetic response did not complete")
	}
	const requests = 16
	var wg sync.WaitGroup
	for i := 0; i < requests; i++ {
		wg.Go(func() {
			l.record(time.Now(), usageKey{Vendor: "gpt", Provider: "codex", Plan: "prolite", Model: "gpt-6.1-terra", Tier: "fast"}, c)
			b, err := os.ReadFile(path)
			if err != nil || !json.Valid(b) {
				t.Errorf("ledger reader saw an incomplete file: %v", err)
			}
			if err := (UsageOptions{By: "model"}).Print(path, io.Discard); err != nil {
				t.Errorf("report could not reconcile concurrent writes: %v", err)
			}
		})
	}
	wg.Wait()

	reopened, err := openLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Today string
		Days  map[string]map[string]counts
	}
	raw := reopened.snapshot(false)
	if json.Unmarshal(raw, &state) != nil || state.Today == "" {
		t.Fatal("snapshot no longer has the expected JSON shape")
	}
	oldDay := state.Days["2025-01-01"]["gpt"]
	if oldDay != (counts{Calls: 2, Failures: 1, Measured: 1, Input: 6, Output: 3, Cached: 1, Bytes: 125}) {
		t.Fatalf("historical usage changed: %+v", oldDay)
	}
	remaining := requests
	for day, vendors := range state.Days {
		if day == "2025-01-01" {
			continue
		}
		v := vendors["gpt"]
		n := v.Calls
		if v != (counts{Calls: n, Measured: n, Input: n * 5, Output: n * 2, Cached: n, Bytes: n * 41}) {
			t.Fatalf("unexpected daily totals: %+v", v)
		}
		remaining -= int(n)
	}
	if remaining != 0 || bytes.Contains(raw, []byte("private model output")) {
		t.Fatalf("unexpected persisted counts or content; %d calls missing", remaining)
	}
	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(files) != 2 || files[0].Name() != "usage.json" || files[1].Name() != "usage.json.d" {
		t.Fatalf("unexpected persistence files: %v (%v)", files, err)
	}
	rows, left, err := readDay(path+".d", state.Today, state.Days[state.Today])
	if err != nil || len(rows) == 0 || left["gpt"] != (counts{}) {
		t.Fatalf("concurrent model totals did not match the saved ledger: %v %v", left, err)
	}
	info, err := files[0].Info()
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("usage file should be private: %v (%v)", info, err)
	}
}
