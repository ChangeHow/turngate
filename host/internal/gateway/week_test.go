package gateway

import (
	"path/filepath"
	"testing"
	"time"
)

func TestWeeklyTimingAndMinutePeak(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	l, err := openLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 30, 14, 0, 0, 0, time.Local)
	key := usageKey{Vendor: "glm", Provider: "glm-api", Model: "glm-5.4", Tier: "standard"}
	c := counts{Calls: 1, Measured: 1, Output: 40}
	for _, ms := range []int{300, 100, 200, 800} {
		x := &transfer{firstText: time.Duration(ms) * time.Millisecond}
		x.start = at.Add(-time.Second - x.firstText)
		if err := l.record(at, key, c, x); err != "" {
			t.Fatal(err)
		}
	}
	if err := l.record(at.AddDate(0, 0, -1), key, c); err != "" {
		t.Fatal(err)
	}
	l, err = openLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	days := l.week(t.Context(), at, false).(map[string]any)["days"].(map[string]map[string]performance)
	p := days["2026-12-30"]["glm"]
	if len(days) != 7 || p.TTFT == nil || *p.TTFT != 250 || p.TPS == nil || *p.TPS != 40 || p.QPM == nil || *p.QPM != 4 {
		t.Fatalf("weekly metrics: %+v", p)
	}
	old := days["2026-12-29"]["glm"]
	if old.TTFT != nil || old.TPS != nil || old.Output != 40 {
		t.Fatal("legacy calls must not acquire synthetic timing")
	}
}

func TestFirstTextIgnoresNonTextDeltas(t *testing.T) {
	for _, text := range []string{`{"type":"response.output_text.delta","delta":"hello"}`, `{"choices":[{"delta":{"content":"hello"}}]}`} {
		x := transfer{start: time.Now().Add(-time.Second)}
		for _, frame := range []string{`{"type":"response.created"}`, `{"type":"response.function_call_arguments.delta","delta":"foo"}`, `{"choices":[{"delta":{"content":""}}]}`} {
			x.observeModelUsage([]byte(frame), "", &counts{})
		}
		if x.firstText != 0 {
			t.Fatal("timed a non-text frame")
		}
		x.observeModelUsage([]byte(text), "", &counts{})
		if x.firstText < time.Second {
			t.Fatal("missing first text")
		}
	}
}
