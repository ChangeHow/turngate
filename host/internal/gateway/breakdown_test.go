package gateway

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBreakdownSurvivesRestartAndRecoversAcrossMidnight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	const day = "2026-12-01"
	at, _ := time.Parse(time.RFC3339, day+"T23:59:03+08:00")
	file := filepath.Join(path+".d", day+".json")
	key := usageKey{Vendor: "gpt", Provider: "codex", Plan: "prolite", Model: "gpt-6.1-terra", Tier: "fast"}
	count := counts{Calls: 1, Measured: 1, Input: 100, Output: 2, Cached: 10, Bytes: 81}
	legacy := counts{Calls: 2, Failures: 2, Bytes: 71}
	if err := saveJSON(path, map[string]map[string]counts{day: {"gpt": legacy}}); err != nil {
		t.Fatal(err)
	}
	open := func() *ledger {
		t.Helper()
		l, err := openLedger(path)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	open().record(at, key, count)
	original, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := append(bytes.Clone(original), '{')
	if err := os.WriteFile(file, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	l := open()
	l.record(at.Add(time.Second), key, count)
	if raw, err := os.ReadFile(file); err != nil || !bytes.Equal(raw, corrupt) || !l.unsaved {
		t.Fatal("corrupt detail was overwritten or the write failure was hidden")
	}
	if got := open().days[day]["gpt"]; got != legacy.plus(count).plus(count) {
		t.Fatalf("daily totals lost during detail failure: %+v", got)
	}
	var report bytes.Buffer
	if PrintUsage(path, &report) != nil || (UsageOptions{By: "model"}).Print(path, &report) == nil {
		t.Fatal("daily totals should remain available without silently accepting corrupt details")
	}
	if err := os.WriteFile(file, original, 0600); err != nil {
		t.Fatal(err)
	}
	l.record(at.Add(time.Minute), key, count)
	if l.unsaved {
		t.Fatal("pending details were not retried on the next day")
	}
	// A late request can settle in the previous minute even after eviction.
	open().record(at.Add(2*time.Second), key, count)
	reopened := open()
	rows, left, err := readDay(path+".d", day, reopened.days[day])
	if err != nil || len(rows) != 1 || rows[0].counts != count.plus(count).plus(count) || left["gpt"] != legacy {
		t.Fatalf("expected one merged minute and the original daily remainder: %+v %+v %v", rows, left, err)
	}
	if c := reopened.days["2026-12-02"]["gpt"]; c != count {
		t.Fatalf("next day's counts changed: %+v", c)
	}
	for name, mode := range map[string]os.FileMode{path + ".d": 0700, file: 0600} {
		if info, err := os.Stat(name); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("wrong permissions on %s", name)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := openLedger(path); err == nil {
		t.Fatal("missing ledger silently reset while daily details still exist")
	}
	// A partial restore may leave only the analysis store. Starting usage
	// from zero would mix new totals with unrelated historic tool counts.
	for _, f := range []string{file, filepath.Join(path+".d", "2026-12-02.json")} {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := openLedger(path); err == nil {
		t.Fatal("missing ledger silently reset while analysis history still exists")
	}
}

func TestMismatchedBreakdownDoesNotReplaceHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	at := time.Now().Truncate(time.Minute)
	day := at.Format(time.DateOnly)
	key := usageKey{Vendor: "glm", Provider: "glm-api", Model: "glm-5.4", Tier: "standard"}
	l, err := openLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	l.record(at, key, counts{Calls: 1, Measured: 1, Input: 10})
	file := filepath.Join(path+".d", day+".json")
	original, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	// Restoring a ledger that predates an entire day must not silently
	// remove that day from reports or let the Host start it over.
	older := at.AddDate(0, 0, -1).Format(time.DateOnly)
	if err := saveJSON(path, map[string]map[string]counts{older: {"glm": {Calls: 1}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := openLedger(path); err == nil || (UsageOptions{By: "model"}).Print(path, new(bytes.Buffer)) == nil {
		t.Fatal("accepted missing daily totals for an existing breakdown")
	}
	// An older backup restored only the daily totals, with less usage than
	// the detail on disk. A new call must not mask that initial discrepancy.
	if err := saveJSON(path, map[string]map[string]counts{day: {"glm": {Calls: 1, Measured: 1, Input: 9}}}); err != nil {
		t.Fatal(err)
	}
	if err := (UsageOptions{By: "tier"}).Print(path, new(bytes.Buffer)); err == nil {
		t.Fatal("accepted a mismatched backup")
	}
	l, err = openLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	l.record(at, key, counts{Calls: 1, Measured: 1, Input: 4})
	if data, err := os.ReadFile(file); err != nil || !bytes.Equal(data, original) || !l.unsaved {
		t.Fatal("new activity masked or overwrote mismatched history")
	}
}

func TestSubscriptionWindowAndTimeFilters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	now, _ := time.Parse(time.RFC3339, "2026-12-02T00:01:40+08:00")
	at := now.Truncate(time.Minute)
	l, err := openLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	key := usageKey{Vendor: "gpt", Provider: "codex", Plan: "prolite", Model: "gpt-6.1-terra", Tier: "fast"}
	for i := 0; i < 4; i++ {
		l.record(at.Add(-time.Duration(i)*time.Minute), key, counts{Calls: 1, Measured: 1, Input: 10 + int64(i), Output: 1, Cached: 4})
	}
	key.Plan = "unknown"
	l.record(at.Add(-time.Minute), key, counts{Calls: 1, Failures: 1})
	key.Provider, key.Plan = "openai-api", ""
	l.record(at.Add(-time.Minute), key, counts{Calls: 1, Measured: 1, Input: 90})
	// Both the reset and now are mid-minute; include 23:59 and 00:00 only.
	reset := at.Add(-150*time.Second + 7*24*time.Hour)
	q := codexSnapshot{Observed: now.Add(-time.Second), Plan: "prolite", Windows: codexQuota([]byte(fmt.Sprintf(
		`{"rate_limit":{"secondary_window":{"used_percent":37.5,"limit_window_seconds":604800,"reset_at":%d}}}`, reset.Unix())))}
	if err := saveJSON(filepath.Join(path+".d", "codex.json"), q); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	o := UsageOptions{By: "tier", Provider: "codex", Plan: "prolite", QuotaWeek: true}
	if err := o.report(path, &out, now); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(strings.Fields(out.String()), " ")
	for _, want := range []string{
		"[2026-12-01T23:59:00+08:00, 2026-12-02T00:01:00+08:00)",
		"Codex week gpt codex Pro 100 (prolite) gpt-6.1-terra fast 2 0 0 2 23 2 8 25",
		"Codex calls with unknown plan excluded: 1", "weekly: 37.5% used",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("report missing %q: %s", want, got)
		}
	}
	if o.report(path, &out, reset) == nil {
		t.Fatal("used expired quota to select a new week")
	}
	first := reset.Add(-7*24*time.Hour + 30*time.Second)
	q.Observed = first.Add(-time.Second)
	if err := saveJSON(filepath.Join(path+".d", "codex.json"), q); err != nil {
		t.Fatal(err)
	}
	if err := o.report(path, &out, first.Add(30*time.Second)); err == nil {
		t.Fatal("reported a zero-length range before the first complete minute")
	}
	o.Plan = "pro"
	if o.report(path, &out, now) == nil {
		t.Fatal("accepted another plan's quota")
	}
	out.Reset()
	o = UsageOptions{By: "model", Last: time.Minute, Model: key.Model, Tier: "fast"}
	if err := o.report(path, &out, now); err != nil {
		t.Fatal(err)
	}
	got = strings.Join(strings.Fields(out.String()), " ")
	if !strings.Contains(got, "1m0s Total - - - - 3 1 0 2 101 1 4 102") {
		t.Fatalf("wrong last complete minute: %s", got)
	}
}
