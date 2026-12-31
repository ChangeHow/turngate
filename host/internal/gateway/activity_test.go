package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func activityValue(t *testing.T, db *sql.DB, query string) int64 {
	t.Helper()
	var n int64
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestToolWeekCoverage(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 31, 0, 1, 0, 0, time.FixedZone("Host", 8*3600))
	l := &ledger{path: filepath.Join(t.TempDir(), "usage.json"), days: map[string]map[string]counts{
		"2026-12-30": {"glm": {Calls: 5}}, "2026-12-31": {"glm": {Calls: 1}},
	}}
	report, err := l.toolWeek(ctx, now)
	if err != nil || report.Tools[5].Untracked != 5 {
		t.Fatal(report, err)
	}
	dir, err := detailDir(l.path, true)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openActivity(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	batch := activityBatch{}
	for i, at := range []time.Time{now.AddDate(0, 0, -7), now.Add(-2 * time.Minute), now.Add(-2 * time.Minute), now} {
		tools := &chatTools{toolResult: toolResult{seen: true, partial: i == 2}}
		tools.add("read")
		tools.add("private-name")
		batch.add(settlement{bucket: bucket{at, usageKey{Vendor: "glm", Model: "glm-5"}, counts{Calls: 1}}, tools: tools})
	}
	if err := batch.commit(ctx, db, 1); err != nil {
		t.Fatal(err)
	}
	report, err = l.toolWeek(ctx, now)
	if err != nil || report.Tools[5].Pending != 2 || len(report.Tools[5].Calls) != 0 {
		t.Fatal(report, err)
	}
	if err := commitTools(ctx, db); err != nil {
		t.Fatal(err)
	}
	report, err = l.toolWeek(ctx, now)
	d := report.Tools[5]
	if err != nil || d.Complete != 1 || d.Partial != 1 || d.Untracked != 3 || d.WithTools != 1 ||
		d.Multiple != 1 || d.Models["glm-5"] != 2 || d.Calls["other"] != 1 || d.Calls["read"] != 1 ||
		len(d.Calls) != 2 || report.Tools[6].Complete != 1 {
		t.Fatal(report, err)
	}
}

func TestActivityCommitRecovery(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := openActivity(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().Truncate(time.Minute)
	key := usageKey{Vendor: "glm", Provider: "glm-api", Model: "glm-5.4", Tier: "standard"}
	batch := activityBatch{}
	for _, n := range []int64{1, 2} {
		tools := &chatTools{toolResult: toolResult{seen: true}}
		for range n {
			tools.add("read")
		}
		batch.add(settlement{
			bucket:    bucket{now, key, counts{Calls: 1, Measured: 1, Output: 40}},
			firstText: 300 * time.Millisecond, generation: time.Second,
			tools: tools,
		})
	}
	// An ambiguous acknowledgement must not multiply any of the counters.
	for range 2 {
		if err := batch.commit(ctx, db, 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`CREATE TRIGGER fail BEFORE DELETE ON pending_tools BEGIN SELECT RAISE(ABORT,'fault'); END`); err != nil {
		t.Fatal(err)
	}
	if commitTools(ctx, db) == nil {
		t.Fatal("tool fault did not interrupt transaction")
	}
	if err := commitTiming(ctx, db, dir); err != nil {
		t.Fatal(err)
	}
	p, err := readProgress(db)
	if err != nil || p != (progress{Usage: 1, Timing: 1}) ||
		activityValue(t, db, "SELECT sum(calls) FROM minutes") != 2 ||
		activityValue(t, db, "SELECT count(*) FROM tools") != 0 ||
		activityValue(t, db, "SELECT sum(n) FROM pending_tools WHERE metric='requests'") != 2 {
		t.Fatalf("unrelated batch rolled back or partial tools visible: %+v %v", p, err)
	}
	var times map[string]streamTiming
	if err := readDetailFile(dir, now.Format(time.DateOnly)+".timing.json", &times); err != nil || times["glm"].Millis[300] != 2 {
		t.Fatalf("timing lost or duplicated: %+v %v", times, err)
	}
	if _, err := db.Exec("DROP TRIGGER fail"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := commitTools(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	if activityValue(t, db, "SELECT sum(n) FROM tools WHERE metric='calls'") != 3 ||
		activityValue(t, db, "SELECT sum(n) FROM tools WHERE metric='multiple'") != 1 ||
		activityValue(t, db, "SELECT count(*) FROM pending_tools") != 0 {
		t.Fatal("tool recovery changed request or invocation cardinality")
	}
}

func faultSQL(t *testing.T, g *gateway, query string) {
	t.Helper()
	dir, err := detailDir(g.stats.path, true)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openActivity(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func TestBlockedLedgerDoesNotBlockModelOrQuota(t *testing.T) {
	g := benchGateway(t, "https://fixture.test")
	const data = `{"usage":{"prompt_tokens":7,"completion_tokens":2}}`
	g.client.Transport = fixtureHTTP(func(*http.Request) *http.Response {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}
	})
	g.stats.Lock()
	done := make(chan bool, 1)
	go func() {
		for range queueSize + batchSize + 1 {
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"fixture"}`))
			r.Header.Set("Authorization", "Bearer "+benchKey)
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			if w.Code != 200 || w.Body.String() != data {
				done <- false
				return
			}
		}
		g.rememberCodex(g.active.Load(), time.Now(), []window{{plan: "pro"}})
		done <- true
	}()
	select {
	case ok := <-done:
		g.stats.Unlock()
		if !ok {
			t.Fatal("telemetry changed a model response")
		}
	case <-time.After(3 * time.Second):
		g.stats.Unlock()
		<-done
		t.Fatal("a handler waited for ledger I/O")
	}
	if err := g.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diagnosticText(g), "event=usage_dropped") {
		t.Fatal("missing queue overflow diagnostics")
	}
}

type heldTools struct {
	chatTools
	started, release chan struct{}
}

func (h *heldTools) aggregate() toolResult {
	close(h.started)
	<-h.release
	return h.chatTools.aggregate()
}

func TestSlowAnalysisDoesNotHoldReceiptOrAllowHandoff(t *testing.T) {
	g := benchGateway(t, "")
	parser := &heldTools{started: make(chan struct{}), release: make(chan struct{})}
	defer func() {
		select {
		case <-parser.release:
		default:
			close(parser.release)
		}
	}()
	parser.seen = true
	parser.add("glob")
	at := time.Now().Truncate(time.Minute)
	key := usageKey{Vendor: "glm", Provider: "glm-api", Model: "glm-5.4", Tier: "standard"}
	job := settlement{bucket: bucket{at, key, counts{Calls: 1}}, tools: parser}
	receipt := make(chan string, 1)
	go func() { receipt <- g.stats.submit(job) }()
	<-parser.started
	select {
	case err := <-receipt:
		if err != "" {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiting for tool processing before completing a model request")
	}
	toolReport(t, g, UsageOptions{}, "Requests: 1;", "untracked: 1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	week := make(chan any, 1)
	go func() { week <- g.stats.week(ctx, at, true) }()
	next := job
	next.tools = &chatTools{toolResult: toolResult{seen: true}}
	go func() { receipt <- g.stats.submit(next) }()
	select {
	case failure := <-receipt:
		if failure != "" {
			t.Fatal(failure)
		}
	case <-time.After(time.Second):
		t.Fatal("the previous analysis blocked the following usage receipt")
	}
	toolReport(t, g, UsageOptions{}, "Requests: 2;", "untracked: 2")
	cancel()
	select {
	case result := <-week:
		if result != nil {
			t.Fatal("weekly read missed an in-flight intake")
		}
	case <-time.After(time.Second):
		t.Fatal("weekly read ignored cancellation during intake")
	}
	if err := g.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("unconfirmed work escaped the admission barrier")
	}
	close(parser.release)
	// A rejected checkpoint resumes the old writer; it must finish the first
	// batch before opening the same database for the next admission.
	if g.stats.submit(next) != "" {
		t.Fatal("could not resume the old generation")
	}
	if _, err := g.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	toolReport(t, g, UsageOptions{}, "Requests: 3; complete: 3;", "glob 1 0")
}

func TestNewIntakeFailureDoesNotStarveCommittedBatches(t *testing.T) {
	g := benchGateway(t, "")
	key := usageKey{Vendor: "glm", Provider: "glm-api", Model: "glm-5.4", Tier: "standard"}
	job := settlement{bucket: bucket{time.Now().Truncate(time.Minute), key, counts{Calls: 1}},
		tools: &chatTools{toolResult: toolResult{seen: true}}}
	faultSQL(t, g, `CREATE TRIGGER fail BEFORE DELETE ON pending_tools BEGIN SELECT RAISE(ABORT,'fault'); END`)
	if g.stats.submit(job) != "" || g.Wait(t.Context()) == nil {
		t.Fatal("expected failed tool commit after a durable intake")
	}
	toolReport(t, g, UsageOptions{}, "pending: 1; untracked: 0")
	faultSQL(t, g, `DROP TRIGGER fail;
		CREATE TRIGGER fail BEFORE INSERT ON pending_tools BEGIN SELECT RAISE(ABORT,'fault'); END`)
	if g.stats.submit(job) != "" || g.Wait(t.Context()) == nil {
		t.Fatal("expected failed second intake")
	}
	toolReport(t, g, UsageOptions{}, "Requests: 2; complete: 1;", "pending: 0; untracked: 1")
	faultSQL(t, g, `DROP TRIGGER fail`)
	if err := g.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	toolReport(t, g, UsageOptions{}, "Requests: 2; complete: 2;", "pending: 0; untracked: 0")
}

func TestActivityFailureRejectsHandoffWithoutLosingUsage(t *testing.T) {
	g := benchGateway(t, "https://fixture.test")
	faultSQL(t, g, `CREATE TRIGGER fail BEFORE INSERT ON pending_tools BEGIN SELECT RAISE(ABORT,'fault'); END`)
	const data = `{"choices":[{"message":{"tool_calls":[{"function":{"name":"read"}}]}}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`
	var posts int
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		posts++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}
	})
	send := func() {
		t.Helper()
		w := callGateway(g, "/v1/chat/completions", benchKey, `{"model":"fixture"}`)
		if w.Code != 200 || w.Body.String() != data || g.stats.unsaved {
			t.Fatal("analysis failure affected response or main ledger")
		}
	}
	send()
	if _, err := g.Checkpoint(); err == nil {
		t.Fatal("transferred an unconfirmed intake")
	}
	toolReport(t, g, UsageOptions{}, "Requests: 1; complete: 0;", "pending: 0; untracked: 1")
	faultSQL(t, g, `DROP TRIGGER fail;
		CREATE TRIGGER fail BEFORE DELETE ON pending_tools BEGIN SELECT RAISE(ABORT,'fault'); END`)
	send()
	if _, err := g.Checkpoint(); err == nil {
		t.Fatal("ignored a failed tool batch")
	}
	toolReport(t, g, UsageOptions{}, "Requests: 2; complete: 0;", "pending: 2; untracked: 0")
	faultSQL(t, g, "DROP TRIGGER fail")
	if _, err := g.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if posts != 2 {
		t.Fatal("replayed a model POST on storage recovery")
	}
	toolReport(t, g, UsageOptions{}, "Requests: 2; complete: 2;", "pending: 0; untracked: 0", "read 2 0")
}

func TestPendingAnalysisSurvivesRestartAndTimingExportRetry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.json")
	at := time.Date(2026, 12, 30, 23, 59, 0, 0, time.Local)
	day := at.Format(time.DateOnly)
	key := usageKey{Vendor: "deepseek", Provider: "deepseek", Model: "deepseek-flash", Tier: "standard"}
	c := counts{Calls: 1, Measured: 1, Input: 10, Output: 20}
	if err := saveJSON(path, map[string]map[string]counts{day: {key.Vendor: c}}); err != nil {
		t.Fatal(err)
	}
	d, err := detailDir(path, true)
	if err != nil {
		t.Fatal(err)
	}
	b := bucket{at, key, c}
	if err := saveJSON(filepath.Join(d, day+".json"), []bucket{b}); err != nil {
		t.Fatal(err)
	}
	db, err := openActivity(d, true)
	if err != nil {
		t.Fatal(err)
	}
	// The previous process committed intake and disappeared before either
	// consumer ran. A preflight read alone must not drain the database.
	batch := activityBatch{}
	batch.add(settlement{bucket: b, tools: &chatTools{toolResult: toolResult{seen: true}}, firstText: time.Millisecond, generation: time.Second})
	if err := batch.commit(t.Context(), db, 1); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	l, err := openLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	g := &gateway{stats: l}
	t.Cleanup(func() { l.drain(context.Background()) })
	checkWeek := func() {
		t.Helper()
		days := l.week(t.Context(), at, true).(map[string]any)["days"].(map[string]map[string]performance)
		p := days[day][key.Vendor]
		if p.TTFT == nil || *p.TTFT != 1 || p.TPS == nil || *p.TPS != 20 || p.Calls != 1 {
			t.Fatalf("weekly timing did not include exactly the accepted sample: %+v", p)
		}
	}
	checkWeek()
	toolReport(t, g, UsageOptions{}, "pending: 1; untracked: 0")
	// Simulate interruption after the compatibility file was replaced but
	// before its durable export could be acknowledged.
	faultSQL(t, g, `CREATE TRIGGER fail BEFORE DELETE ON timing_export BEGIN SELECT RAISE(ABORT,'fault'); END`)
	g.RecoverAnalysis()
	if err := l.drain(t.Context()); err == nil {
		t.Fatal("unacknowledged timing export was ignored")
	}
	checkWeek()
	toolReport(t, g, UsageOptions{}, "Requests: 1; complete: 1;", "pending: 0; untracked: 0")
	faultSQL(t, g, "DROP TRIGGER fail")
	if err := l.drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkWeek()
	var hist map[string]streamTiming
	if err := readDetailFile(d, day+".timing.json", &hist); err != nil || hist[key.Vendor].Millis[1] != 1 || hist[key.Vendor].Tokens != 20 {
		t.Fatalf("replayed timing delta after export: %+v %v", hist, err)
	}
}

func TestActivityRejectsPrivateStoreDamage(t *testing.T) {
	g := benchGateway(t, "https://fixture.test")
	dir, err := detailDir(g.stats.path, true)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "activity.sqlite")
	raw := []byte("private-corrupt-store")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"ok"}}]}`))}
	})
	callGateway(g, "/v1/chat/completions", benchKey, `{"model":"fixture"}`)
	if g.Wait(t.Context()) == nil {
		t.Fatal("accepted damaged activity history")
	}
	if err := (UsageOptions{By: "tool"}).Print(g.stats.path, io.Discard); err == nil || strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "private-corrupt") {
		t.Fatal("corrupt data hidden or disclosed")
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, raw) || g.stats.unsaved || PrintUsage(g.stats.path, io.Discard) != nil {
		t.Fatal("damaged analysis store was overwritten or blocked model usage")
	}
	if err := os.Rename(path, path+".backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".backup", path); err != nil {
		t.Fatal(err)
	}
	if _, err := openActivity(dir, true); err == nil {
		t.Fatal("followed a symlink")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := g.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	toolReport(t, g, UsageOptions{}, "Requests: 1; complete: 1;")
}
