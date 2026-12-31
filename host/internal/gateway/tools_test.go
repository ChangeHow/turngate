package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func toolReport(t *testing.T, g *gateway, o UsageOptions, want ...string) {
	t.Helper()
	o.By = "tool"
	var b bytes.Buffer
	if err := o.Print(g.stats.path, &b); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(b.String()), " ")
	for _, fragment := range want {
		if !strings.Contains(text, fragment) {
			t.Fatalf("missing %q in %s", fragment, text)
		}
	}
}

func TestNativeToolsAcrossDevicesAndHistory(t *testing.T) {
	g := benchGateway(t, "")
	g.keys = append(g.keys, "second-device")
	g.active.Load().configured = fixtureCatalog(t, map[string]string{
		"GLM_MODELS": "glm-5.4", "GLM_API_KEY": "private-glm",
		"GPT_MODELS": "gpt-6.3-astra", "CODEX_ACCESS_TOKEN": "private-gpt",
	}, providers)
	chat := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"re","arguments":"private-args"}},{"index":1,"function":{"name":"functions.execute","arguments":"tools.shell()"}}]}}]}

data: {"choices":[{"index":1,"delta":{"tool_calls":[{"index":0,"function":{"name":"skill","arguments":"{\"id\":\"private-demo\"}"}}]},"finish_reason":"tool_calls"},{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"private-code"}},{"index":0,"function":{"name":"ad"}}]}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"completion_tokens":4}}

data: [DONE]

`
	responses := `event: response.output_item.added
data: {"output_index":1,"item":{"type":"function_call","call_id":"private-id","name":"read"}}

data: {"type":"response.function_call_arguments.delta","output_index":1,"delta":"private-argument"}

data: {"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","name":"read","status":"completed"}}

data: {"type":"codex.rate_limits","plan_type":"prolite"}

data: {"type":"response.completed","response":{"output":[{"type":"reasoning"},{"type":"function_call","name":"read","arguments":"private-argument"},{"type":"function_call","name":"private-mcp"}],"usage":{"input_tokens":5,"output_tokens":3}}}

data: {"type":"response.completed","response":{"output":[{"type":"function_call","name":"shell"}]}}

`
	const chatInput = `{"model":"glm-5.4","messages":[{"role":"assistant","tool_calls":[{"function":{"name":"shell"}}]},{"role":"tool","content":"private-result"}],"stream":true}`
	const gptInput = `{"model":"gpt-6.3-astra","input":[{"type":"function_call","status":"completed","name":"shell"},{"type":"function_call_output","output":"private-output"}],"stream":true,"service_tier":"priority"}`
	var posts int
	send := func(key, path, body, mime, data string) {
		t.Helper()
		g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
			posts++
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {mime}}, Body: io.NopCloser(strings.NewReader(data))}
		})
		if w := callGateway(g, "/v1/"+path, key, body); w.Code != 200 || w.Body.String() != data {
			t.Fatalf("changed native response: HTTP %d", w.Code)
		}
	}
	send(benchKey, "chat/completions", chatInput, "text/event-stream", chat)
	send("second-device", "responses", gptInput, "text/event-stream", responses)
	send("second-device", "chat/completions", chatInput, "application/json",
		`{"choices":[{"message":{"content":"private-text","tool_calls":null},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":2}}`)
	if posts != 3 || !bytes.Equal(callGateway(g, "/v1/usage", benchKey, "").Body.Bytes(), callGateway(g, "/v1/usage", "second-device", "").Body.Bytes()) {
		t.Fatal("expected one shared ledger and three submissions")
	}
	if _, err := g.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	toolReport(t, g, UsageOptions{}, "Requests: 3; complete: 3;", "with tools: 2/3 (66.67%); multiple tools: 2",
		"execute 1 0 other 1 0 read 2 0 skill 1 0", "Skill success are unknown")
	toolReport(t, g, UsageOptions{Plan: "prolite", Tier: "fast", Model: "gpt-6.3-astra"},
		"Requests: 1; complete: 1;", "other 1 0 read 1 0")
	toolReport(t, g, UsageOptions{Provider: "glm-coding"}, "Requests: 2; complete: 2;", "execute 1 0 read 1 0 skill 1 0")
	toolReport(t, g, UsageOptions{Tier: "ultrafast"}, "Requests: 0;", "with tools: unavailable")
	var week toolWeek
	if err := json.Unmarshal(callGateway(g, "/v1/tools", "second-device", "").Body.Bytes(), &week); err != nil ||
		len(week.Tools) != 7 || week.Tools[6].Skills["private-demo"] != 1 {
		t.Fatalf("expected first device's skill count on second device: %v", err)
	}
	if err := filepath.WalkDir(filepath.Dir(g.stats.path), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if st, err := d.Info(); err != nil || st.Mode().Perm()&0077 != 0 {
			t.Fatal("non-private statistics file")
		}
		for _, secret := range []string{"private-", "tools.shell", "second-device", benchKey, "execute", "skill", "read"} {
			if bytes.Contains(b, []byte(secret)) {
				t.Fatalf("stored raw tool or request data in %s", d.Name())
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestToolCoverageDoesNotChangeUsage(t *testing.T) {
	g := benchGateway(t, "")
	g.active.Load().configured = fixtureCatalog(t, map[string]string{
		"DEEPSEEK_MODELS": "deepseek-flash", "DEEPSEEK_API_KEY": "synthetic",
		"GPT_MODELS": "gpt-test", "OPENAI_API_KEY": "synthetic",
	}, providers)
	const calls = `{"type":"function","function":{"name":"grep","arguments":"private"}}`
	const usage = `"usage":{"input_tokens":7,"output_tokens":2}`
	tooMany := strings.Repeat(calls+",", maxToolItems) + calls
	chat := []string{
		`{"choices":[{"message":{"tool_calls":[` + calls + `,` + calls + `]}}],` + usage + `}`,
		`{"choices":[{"message":{"tool_calls":[` + tooMany + `]}}],` + usage + `}`,
		`{"choices":[{"message":{"tool_calls":"not an array"}}],` + usage + `}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"unfinished"}}]}}],` + usage + `}`,
		`{"choices":[{"message":{"tool_calls":[{"function":{"name":"` + strings.Repeat("x", maxNameBytes+1) + `"}}]}}],` + usage + `}`,
		`{` + usage + `}`,
	}
	submit := func(path, id, data string, code int) {
		t.Helper()
		g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(data))}
		})
		w := callGateway(g, path, benchKey, `{"model":"`+id+`"}`)
		if w.Code != code || code == 200 && w.Body.String() != data {
			t.Fatal("tool observations changed delivery")
		}
	}
	for _, data := range chat {
		submit("/v1/chat/completions", "deepseek-flash", data, 200)
	}
	submit("/v1/chat/completions", "deepseek-flash", `{"private":"error"}`, 429)
	submit("/v1/responses", "gpt-test", `{"status":"completed","output":[{"type":"custom_tool_call","name":"patch"}],`+usage+`}`, 200)
	submit("/v1/responses", "gpt-test", `{"status":"incomplete","output":[{"type":"function_call","name":"read","status":"completed"},{"type":"function_call","name":"grep","status":"incomplete"}],`+usage+`}`, 200)
	if err := g.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	toolReport(t, g, UsageOptions{}, "Requests: 9; complete: 2; partial: 5; unavailable: 1; unsupported: 1; pending: 0; untracked: 0",
		"with tools: 2/2 (100.00%); multiple tools: 1", "grep 2 128 patch 1 0 read 0 1")
	var totals struct{ Days map[string]map[string]counts }
	if err := json.Unmarshal(g.stats.snapshot(false), &totals); err != nil {
		t.Fatal(err)
	}
	var sum counts
	for _, vendors := range totals.Days {
		for _, c := range vendors {
			sum = sum.plus(c)
		}
	}
	if sum.Measured != 8 || sum.Input != 56 || sum.Output != 16 || sum.Failures != 2 || sum.Calls != 9 {
		t.Fatalf("tool parsing invalidated usage: %+v", sum)
	}
}

func TestConcurrentToolSettlements(t *testing.T) {
	g := benchGateway(t, "https://fixture.test")
	const response = `{"choices":[{"message":{"tool_calls":[{"function":{"name":"glob"}}]}}]}`
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}
	})
	var wg sync.WaitGroup
	for range 96 {
		wg.Go(func() {
			w := callGateway(g, "/v1/chat/completions", benchKey, `{"model":"fixture"}`)
			if w.Code != http.StatusOK || w.Body.String() != response {
				t.Error("lost concurrent response")
			}
			var buf bytes.Buffer
			if err := (UsageOptions{By: "tool"}).Print(g.stats.path, &buf); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := g.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	toolReport(t, g, UsageOptions{}, "Requests: 96; complete: 96;", "with tools: 96/96", "glob 96 0")
}

func TestToolFragmentsWithoutACompleteItem(t *testing.T) {
	g := benchGateway(t, "")
	g.active.Load().configured = fixtureCatalog(t, map[string]string{
		"GPT_MODELS": "gpt-test", "OPENAI_API_KEY": "fixture",
		"DEEPSEEK_MODELS": "deepseek-flash", "DEEPSEEK_API_KEY": "fixture",
	}, providers)
	const usage = `"usage":{"input_tokens":7,"output_tokens":2}`
	const delta = `data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"private"}` + "\n\n"
	const end = `data: {"type":"response.completed","response":{` + usage + "}}\n\n"
	send := func(path, model, data string) {
		t.Helper()
		g.client.Transport = fixtureHTTP(func(*http.Request) *http.Response {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}
		})
		w := callGateway(g, path, benchKey, `{"model":"`+model+`","stream":true}`)
		if w.Code != 200 || w.Body.String() != data {
			t.Fatal("tool evidence affected a delivered stream")
		}
	}
	// A terminal usage snapshot alone cannot resolve missing tool names.
	send("/v1/responses", "gpt-test", delta+end)
	send("/v1/responses", "gpt-test", strings.Replace(delta, `"output_index":0,`, "", 1)+end)
	// A complete terminal item can still resolve the fragment by output index.
	send("/v1/responses", "gpt-test", delta+`data: {"type":"response.completed","response":{"output":[{"type":"function_call","name":"glob"}],`+usage+"}}\n\n")
	// A usage-only event, without any output evidence, cannot prove zero tools.
	send("/v1/responses", "gpt-test", end)
	send("/v1/responses", "gpt-test",
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","name":"read"}}`+"\n\n"+
			`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","name":"glob"}}`+"\n\n"+end)
	// An overlong continuation must not turn a truncated prefix into "read".
	send("/v1/chat/completions", "deepseek-flash",
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read"}}]}}]}`+"\n\n"+
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"`+strings.Repeat("x", maxNameBytes+1)+`"}}]},"finish_reason":"tool_calls"}],`+usage+"}\n\ndata: [DONE]\n\n")
	if err := g.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	toolReport(t, g, UsageOptions{Provider: "gpt"}, "Requests: 5; complete: 1; partial: 3; unavailable: 0; unsupported: 1;", "glob 1 0")
	var out bytes.Buffer
	if err := (UsageOptions{By: "tool", Provider: "deepseek"}).Print(g.stats.path, &out); err != nil ||
		!strings.Contains(out.String(), "partial: 1;") || strings.Contains(out.String(), "read ") {
		t.Fatalf("a prefix leaked into the tool totals: %s %v", out.String(), err)
	}
	var total counts
	for _, day := range g.stats.days {
		total = total.plus(day["gpt"]).plus(day["deepseek"])
	}
	if total.Calls != 6 || total.Measured != 6 || total.Failures != 0 || total.Input != 42 || total.Output != 12 {
		t.Fatalf("valid usage was lost: %+v", total)
	}
}

func TestToolDatesAndPriorLedger(t *testing.T) {
	g := benchGateway(t, "")
	now := time.Date(2026, 12, 31, 0, 1, 10, 0, time.Local)
	key := usageKey{Vendor: "glm", Provider: "glm-api", Model: "glm-5.4", Tier: "standard"}
	previous := now.Add(-time.Hour).Format(time.DateOnly)
	g.stats.days[previous] = map[string]counts{"glm": {Calls: 4}}
	if err := saveJSON(g.stats.path, g.stats.days); err != nil {
		t.Fatal(err)
	}
	toolReport(t, g, UsageOptions{}, "Requests: 4; complete: 0;", "untracked: 4", "with tools: unavailable")
	for _, minutes := range []int{2, 1, 0, 2} {
		at := now.Add(-time.Duration(minutes) * time.Minute)
		o := observation{group: billing{usageKey: key}, stream: &transfer{}, tools: &chatTools{}}
		c := counts{Calls: 1}
		o.Observe([]byte(`{"choices":[{"message":{"tool_calls":[{"function":{"name":"read"}}]}}]}`), "", &c)
		if failure := g.stats.submit(o.Finish(at, c)); failure != "" {
			t.Fatal(failure)
		}
	}
	if err := g.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	toolReport(t, g, UsageOptions{}, "Requests: 8; complete: 4;", "untracked: 4", "read 4 0")
	var out bytes.Buffer
	if err := (UsageOptions{By: "tool", Last: 2 * time.Minute}).report(g.stats.path, &out, now); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Requests: 3; complete: 3;") || !strings.Contains(out.String(), "untracked: 0") {
		t.Fatalf("completion minute was counted twice or assigned to the wrong day: %s", out.String())
	}
}
