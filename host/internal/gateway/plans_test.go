package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestInvalidConfigurationDoesNotPublishModels(t *testing.T) {
	const vendor = "fixture-vendor-credential-0123456789"
	for _, tc := range []struct{ name, key, value string }{
		{"missing device key", "GATEWAY_KEYS", ""},
		{"short second key", "GATEWAY_KEYS", benchKey + ",short"},
		{"duplicate device key", "GATEWAY_KEYS", benchKey + "," + benchKey},
		{"relay and device share a key", "RELAY_KEY", benchKey},
		{"vendor and device share a key", "GATEWAY_KEYS", vendor},
		{"vendor and relay share a key", "RELAY_KEY", vendor},
		{"unknown GLM plan", "GLM_PLAN", "other"},
		{"no eligible models", "DEEPSEEK_API_KEY", ""},
		{"duplicate model", "DEEPSEEK_MODELS", "fixture,fixture"},
		{"invalid inventory entry", "DEEPSEEK_MODELS", "fixture,bad id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"GATEWAY_KEYS": benchKey, "DEEPSEEK_MODELS": "fixture", "DEEPSEEK_API_KEY": vendor,
				"USAGE_FILE": filepath.Join(t.TempDir(), "usage.json"),
			}
			env[tc.key] = tc.value
			g, err := New(func(name string) string { return env[name] })
			if g != nil || err == nil || strings.Contains(err.Error(), vendor) || strings.Contains(err.Error(), benchKey) {
				t.Fatal("expected safe startup failure")
			}
		})
	}
}

func TestModelCancellation(t *testing.T) {
	cancelled := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, firstEvent)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(cancelled)
	}))
	defer up.Close()
	g := benchGateway(t, up.URL)
	s := httptest.NewServer(g)
	defer s.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", s.URL+"/v1/chat/completions", strings.NewReader(`{"model":"fixture","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+benchKey)
	r, err := g.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	r.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("vendor request not cancelled")
	}
	s.Close()
	g.stats.catchUp(t.Context())
	if c := g.stats.days[today()]["deepseek"]; c.Calls != 1 || c.Failures != 1 || c.Interrupted != 1 || c.Measured != 0 {
		t.Fatalf("cancelled request: %+v", c)
	}
	if text := diagnosticText(g); !strings.Contains(text, "event=canceled vendor=deepseek status=200 count=1 ") ||
		!strings.Contains(text, "via=local provider=deepseek model=custom tier=standard format=sse stage=read") {
		t.Fatalf("unexpected cancellation diagnostics: %s", text)
	}
}

func callGateway(g *gateway, path, key, body string) *httptest.ResponseRecorder {
	method := "GET"
	if body != "" {
		method = "POST"
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	// Callers inspect the private ledger and diagnostics after this fixture.
	g.stats.catchUp(context.Background())
	return w
}

func TestNewPlanThroughPublicAPI(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer fixture-secret" {
			t.Error("credential isolation")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"units":27,"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()
	g := benchGateway(t, upstream.URL)
	g.active.Load().configured = fixtureCatalog(t, map[string]string{"EXTRA_MODELS": "new-model"}, map[string]providerFactory{
		"extra": func(func(string) string) plan {
			return plan{protocol: "/chat/completions", endpoint: upstream.URL, credential: "fixture-secret", observe: func(data []byte, event string, c *counts) responseState {
				var result struct{ Units int64 }
				if json.Unmarshal(data, &result) != nil {
					return responseInvalid
				}
				c.Input = result.Units
				c.Measured = 1
				return responseOpen
			}}
		},
	})
	const path = "/v1/chat/completions"
	const body = `{"model":"new-model","stream":true}`
	for _, tc := range []struct {
		path, key, body string
		want            int
	}{
		{path, "wrong", body, 401}, {"/v1/responses", benchKey, body, 404}, {path, benchKey, `{"model":"missing"}`, 404},
		{"/v1/models", benchKey, "", 200}, {path, benchKey, body, 200},
	} {
		w := callGateway(g, tc.path, tc.key, tc.body)
		if w.Code != tc.want || strings.Contains(w.Body.String(), "fixture-secret") {
			t.Fatalf("unexpected response at %s: %d", tc.path, w.Code)
		}
		if tc.path == "/v1/models" && !strings.Contains(w.Body.String(), `"id":"new-model"`) {
			t.Fatal("missing catalog entry")
		}
	}
	var usage struct {
		Today string
		Days  map[string]map[string]counts
	}
	if err := json.Unmarshal(callGateway(g, "/v1/usage", benchKey, "").Body.Bytes(), &usage); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || usage.Days[usage.Today]["extra"] != (counts{Calls: 1, Measured: 1, Input: 27, Bytes: int64(len(body))}) {
		t.Fatal("unexpected ledger or upstream calls")
	}
	if err := g.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	toolReport(t, g, UsageOptions{Model: "new-model"}, "Requests: 1; complete: 1;", "read 1 0")
}

type fixtureHTTP func(*http.Request) *http.Response

func (f fixtureHTTP) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

func TestCodexSessionHeaders(t *testing.T) {
	codex := openAI(func(k string) string {
		if k == "CODEX_ACCESS_TOKEN" {
			return "fixture"
		}
		return ""
	})
	base := func(string) string { return "" }
	for _, tc := range []struct {
		name string
		plan plan
		key  string
		want string
	}{
		{"OpenCode affinity", codex, `"ses_fixture\u0031"`, "ses_fixture1"},
		{"different session", codex, `"ses_other"`, "ses_other"},
		{"maximum", codex, `"` + strings.Repeat("a", 64) + `"`, strings.Repeat("a", 64)},
		{"absent", codex, "", ""},
		{"empty", codex, `""`, ""},
		{"non-string", codex, `123`, ""},
		{"unsafe characters", codex, `"x\r\nX-Other: abc"`, ""},
		{"oversized", codex, `"` + strings.Repeat("a", 65) + `"`, ""},
		{"API billing", openAI(base), `"ses_fixture"`, ""},
		{"GLM", zhipu(base), `"ses_fixture"`, ""},
		{"DeepSeek", deepSeek(base), `"ses_fixture"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]json.RawMessage{"stream": json.RawMessage("true")}
			if tc.key != "" {
				body["prompt_cache_key"] = json.RawMessage(tc.key)
			}
			r, err := tc.plan.request(t.Context(), body, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Body.Close()
			if r.Header.Get("Session-Id") != tc.want || r.Header.Get("Thread-Id") != tc.want || r.Header.Get("X-Other") != "" {
				t.Error("unexpected session headers")
			}
		})
	}
}

func TestPlanQuotaIsolation(t *testing.T) {
	env := map[string]string{"GPT_MODELS": "one,two", "GLM_MODELS": "three", "DEEPSEEK_MODELS": "four", "CODEX_ACCESS_TOKEN": "a", "CODEX_ACCOUNT_ID": "account", "GLM_API_KEY": "b", "DEEPSEEK_API_KEY": "c"}
	g := benchGateway(t, "")
	g.active.Load().configured = fixtureCatalog(t, env, providers)
	var calls atomic.Int32
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		calls.Add(1)
		status := 200
		var body, auth string
		switch r.URL.Host + r.URL.Path {
		case "chatgpt.com/backend-api/wham/usage":
			auth = "Bearer a"
			if r.Header.Get("ChatGPT-Account-ID") != "account" {
				t.Error("missing account")
			}
			body = `{"rate_limit":{"primary_window":{"used_percent":0,"reset_at":1700000000,"limit_window_seconds":18000}}}`
		case "open.bigmodel.cn/api/monitor/usage/quota/limit":
			auth = "b"
			status = 429
			body = "sensitive upstream error"
		case "api.deepseek.com/user/balance":
			auth = "Bearer c"
			body = `{"balance_infos":[{"currency":"CNY","total_balance":"10.00"}]}`
		default:
			t.Error("unexpected destination")
		}
		if r.Header.Get("Authorization") != auth {
			t.Error("wrong provider key")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
	})
	w := callGateway(g, "/v1/quota", benchKey, "")
	var got map[string]allowance
	if json.Unmarshal(w.Body.Bytes(), &got) != nil || strings.Contains(w.Body.String(), "sensitive") || calls.Load() != 3 || got["glm"].Status != "unavailable" || got["deepseek"].Status != "ok" || got["gpt"].Status != "ok" {
		t.Fatal("partial quota failure not isolated")
	}
	a := got["gpt"].Windows[0]
	if a.Name != "5h" || a.Used == nil || *a.Used != 0 || a.Reset != 1700000000000 || got["deepseek"].Windows[0].Balance != "10.00" {
		t.Fatal("quota precision")
	}
	glm := glmQuota([]byte(`{"success":true,"data":{"limits":[{"type":"TOKENS_LIMIT","unit":6,"number":7,"percentage":40,"nextResetTime":1700000000000}]}}`))
	if len(glm) != 1 || glm[0].Name != "weekly" || *glm[0].Used != 40 || glm[0].Reset != a.Reset {
		t.Fatal("GLM window")
	}
}

func TestCodexWeeklyOnlyQuota(t *testing.T) {
	for _, key := range []string{"primary_window", "secondary_window"} {
		body := `{"rate_limit":{"` + key + `":{"used_percent":37,"limit_window_seconds":604800,"reset_at":1798853400}}}`
		windows := codexQuota([]byte(body))
		if len(windows) != 1 || windows[0].Name != "weekly" || windows[0].Used == nil || *windows[0].Used != 37 || windows[0].Reset != 1798853400000 {
			t.Fatalf("unexpected quota for %s: %+v", key, windows)
		}
	}
}

func TestLegacyQuotaAndModelAuthorization(t *testing.T) {
	env := map[string]string{
		"USAGE_FILE": filepath.Join(t.TempDir(), "usage.json"), "GATEWAY_KEYS": benchKey,
		"GPT_MODELS": "gpt-test", "CODEX_ACCOUNT_ID": "workspace", "OPENAI_API_KEY": "never-use",
	}
	var denied atomic.Bool
	g, err := NewWithCodex(func(k string) string { return env[k] }, func(context.Context) (string, error) {
		if denied.Load() {
			return "", context.Canceled
		}
		return "renewed", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.stats.drain(context.Background()) })
	var calls atomic.Int32
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		calls.Add(1)
		if r.URL.Host != "chatgpt.com" || r.Header.Get("ChatGPT-Account-ID") != "workspace" || r.Header.Get("Authorization") != "Bearer renewed" {
			t.Error("wrong subscription authorization")
		}
		if r.URL.Path == "/backend-api/wham/usage" {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"account_id":"workspace","rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":604800}}}`))}
		}
		if r.URL.Path != "/backend-api/codex/responses" || r.GetBody != nil {
			t.Error("subscription POST changed destination or became replayable")
		}
		return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader("upstream-private"))}
	})
	if q := g.quotas(t.Context())["gpt"]; q.Status != "ok" || q.Windows[0].Name != "weekly" || *q.Windows[0].Used != 0 {
		t.Fatal("missing weekly-only quota")
	}
	if len(codexQuotaForAccount([]byte(`{"account_id":"other","rate_limit":{"primary_window":{"used_percent":10}}}`), "workspace")) != 0 {
		t.Fatal("accepted a different workspace's quota")
	}
	const body = `{"model":"gpt-test","stream":true}`
	if w := callGateway(g, "/v1/responses", benchKey, body); w.Code != 401 || strings.Contains(w.Body.String(), "private") {
		t.Fatal("unexpected upstream rejection")
	}
	denied.Store(true)
	if w := callGateway(g, "/v1/responses", benchKey, body); w.Code != 503 || g.quotas(t.Context())["gpt"].Status != "unavailable" ||
		calls.Load() != 2 || g.stats.days[today()]["gpt"].Calls != 1 {
		t.Fatal("renewal failure retried, fell back to API billing, or changed usage")
	}
}

func TestResponsesStreamWithoutContentType(t *testing.T) {
	const body = `{"model":"one","stream":true}`
	const jsonReply = `{"status":"completed","usage":{"input_tokens":100,"output_tokens":2,"input_tokens_details":{"cached_tokens":10}}}`
	for _, tc := range []struct {
		name, contentType, payload, wantType string
		stream                               bool
	}{
		{"missing stream type", "", response, "text/event-stream", true},
		{"explicit event stream", "Text/Event-Stream; charset=utf-8", response, "Text/Event-Stream; charset=utf-8", true},
		{"explicit JSON", "application/json", jsonReply, "application/json", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := benchGateway(t, "")
			env := map[string]string{"GPT_MODELS": "one", "OPENAI_API_KEY": "test"}
			g.active.Load().configured = fixtureCatalog(t, env, providers)
			g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {tc.contentType}},
					Body: io.NopCloser(strings.NewReader(tc.payload))}
			})
			w := callGateway(g, "/v1/responses", benchKey, body)
			if w.Code != 200 || w.Header().Get("Content-Type") != tc.wantType || w.Flushed != tc.stream || w.Body.String() != tc.payload {
				t.Errorf("unexpected response: status=%d type=%q flushed=%t unchanged=%t", w.Code, w.Header().Get("Content-Type"), w.Flushed, w.Body.String() == tc.payload)
			}
			if c := g.stats.days[today()]["gpt"]; c != (counts{Calls: 1, Bytes: int64(len(body)), Measured: 1, Input: 100, Output: 2, Cached: 10}) {
				t.Errorf("unexpected usage: %+v", c)
			}
		})
	}
}

func TestCodexFailureAccounting(t *testing.T) {
	g := benchGateway(t, "")
	env := map[string]string{"GPT_MODELS": "one", "CODEX_ACCESS_TOKEN": "test", "OPENAI_API_KEY": "unused"}
	g.active.Load().configured = fixtureCatalog(t, env, providers)
	const failed = "event: response.failed\ndata: {\"type\":\"response.failed\"}\n\n"
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		var obj map[string]any
		if json.NewDecoder(r.Body).Decode(&obj) != nil || obj["store"] != false || obj["max_output_tokens"] != nil || r.URL.Host != "chatgpt.com" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("wrong subscription request")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(failed))}
	})
	w := callGateway(g, "/v1/responses", benchKey, `{"model":"one","stream":true,"store":true,"max_output_tokens":55}`)
	if w.Body.String() != failed || g.stats.days[today()]["gpt"].Failures != 1 {
		t.Fatal("model failure lost")
	}
}

func TestResponsesAPIRequestsAreStateless(t *testing.T) {
	env := map[string]string{"GPT_MODELS": "one", "OPENAI_API_KEY": "fixture-api"}
	g := benchGateway(t, "")
	g.active.Load().configured = fixtureCatalog(t, env, providers)
	calls := 0
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		calls++
		var obj map[string]any
		if json.NewDecoder(r.Body).Decode(&obj) != nil || obj["store"] != false ||
			obj["max_output_tokens"] != float64(55) || obj["input"] != "fixture" ||
			r.URL.String() != "https://api.openai.com/v1/responses" || r.Header.Get("Authorization") != "Bearer fixture-api" {
			t.Fatal("wrong API storage flag, request fields or destination")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"status":"completed","usage":{"input_tokens":3,"output_tokens":1}}`))}
	})
	for _, extra := range []string{"", `,"store":true`} {
		body := `{"model":"one","input":"fixture","max_output_tokens":55` + extra + `}`
		if w := callGateway(g, "/v1/responses", benchKey, body); w.Code != 200 {
			t.Fatal("stateless API request failed")
		}
	}
	for _, extra := range []string{`"background":true`, `"conversation":"conv_fixture"`} {
		if w := callGateway(g, "/v1/responses", benchKey, `{"model":"one",`+extra+`}`); w.Code != 400 {
			t.Fatal("stateful request was not rejected locally")
		}
	}
	if calls != 2 || g.stats.days[today()]["gpt"].Measured != 2 {
		t.Fatal("unexpected API calls or ledger count")
	}
}
