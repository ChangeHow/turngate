package gateway

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChangeHow/turngate/host/internal/accounts"
)

func TestCodexAttributionIsBoundToTheDispatchedRoute(t *testing.T) {
	const service = "fixture-usage-reload"
	const model = "gpt-6.1-terra"
	const body = `{"model":"gpt-6.1-terra","stream":true,"service_tier":"priority","input":"private-prompt"}`
	g := managedCatalogHost(t, service, accounts.Profile{
		GPTModels: model, Codex: "private-subscription", AccountID: "private-account",
	})
	const quota = `{"account_id":"private-account","plan_type":"prolite","email":"private-email","rate_limit":{"primary_window":{"used_percent":0,"limit_window_seconds":604800}}}`
	started, release := make(chan struct{}), make(chan struct{})
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		data := response
		switch r.URL.Host + r.URL.Path {
		case "chatgpt.com/backend-api/wham/usage":
			data = quota
		case "chatgpt.com/backend-api/codex/responses":
			close(started)
			<-release
		case "api.openai.com/v1/responses":
			// Subscription metadata on a different billing path is irrelevant.
			data = `data: {"type":"codex.rate_limits","plan_type":"prolite"}` + "\n\n" + response
		default:
			t.Error("unexpected vendor request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}
	})
	if w := callGateway(g, "/v1/quota", benchKey, ""); w.Code != 200 || strings.Contains(w.Body.String(), "prolite") {
		t.Fatal("Host-only billing metadata changed the Connector's quota response")
	}
	done := make(chan int, 1)
	go func() { done <- callGateway(g, "/v1/responses", benchKey, body).Code }()
	select {
	case <-started:
	case <-done:
		t.Fatal("subscription call did not reach the vendor")
	}
	next := accounts.Profile{GPTModels: model, OpenAI: "private-api-key"}
	if accounts.Write(service, accounts.Active, next) != nil || g.Reload() != nil {
		close(release)
		t.Fatal("could not switch to API billing")
	}
	api := callGateway(g, "/v1/responses", benchKey, body)
	close(release)
	if <-done != 200 || api.Code != 200 {
		t.Fatal("account switch interrupted generation")
	}
	if text := diagnosticText(g); !strings.Contains(text, "plan=prolite plan_source=quota plan_conflict=false") || strings.Contains(text, "private-") {
		t.Fatalf("unexpected plan diagnostics: %s", text)
	}
	var out bytes.Buffer
	if err := (UsageOptions{By: "tier"}).Print(g.stats.path, &out); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(out.String()), " ")
	for _, want := range []string{
		"All time gpt codex Pro 100 (prolite) gpt-6.1-terra fast 1 0 0 1 100 2 10 102",
		"All time gpt openai-api - gpt-6.1-terra fast 1 0 0 1 100 2 10 102",
		"All time Total - - - - 2 0 0 2 200 4 20 204 10.00%", "weekly: 0% used",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("lost billing attribution: %s", text)
		}
	}
	dir := g.stats.path + ".d"
	for _, name := range []string{"codex.json", today() + ".json"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || bytes.Contains(raw, []byte("private-")) || bytes.Contains(raw, []byte(benchKey)) ||
			bytes.Contains(raw, []byte("msg_1")) || bytes.Contains(raw, []byte("Authorization")) {
			t.Fatal("unexpected private data or missing aggregate")
		}
	}
}

func TestLateQuotaCannotClassifyAnotherCodexLogin(t *testing.T) {
	const service = "fixture-quota-reload"
	profile := accounts.Profile{GPTModels: "gpt-6.1-terra", Codex: "private-old-login", AccountID: "old"}
	g := managedCatalogHost(t, service, profile)
	started, release := make(chan struct{}), make(chan struct{})
	var fail atomic.Bool
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		data, status := response, 200
		if r.Method == "GET" {
			if r.Header.Get("ChatGPT-Account-ID") == "old" {
				close(started)
				<-release
				data = `{"account_id":"old","plan_type":"prolite","rate_limit":{"primary_window":{"used_percent":90}}}`
			} else if fail.Load() {
				data, status = "private-error", 503
			} else {
				data = `{"account_id":"new","plan_type":"pro","rate_limit":{"primary_window":{"used_percent":11}}}`
			}
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data))}
	})
	old := make(chan allowance, 1)
	go func() { old <- g.quotas(t.Context())["gpt"] }()
	select {
	case <-started:
	case <-old:
		t.Fatal("initial quota query did not reach the old workspace")
	}
	profile.Codex, profile.AccountID = "private-new-login", "new"
	if accounts.Write(service, accounts.Active, profile) != nil || g.Reload() != nil || g.quotas(t.Context())["gpt"].Status != "ok" {
		close(release)
		t.Fatal("cannot load new workspace quota")
	}
	close(release)
	if q := <-old; q.Status != "unavailable" || len(q.Windows) != 0 {
		t.Fatal("returned old login's quota after switching workspaces")
	}
	fail.Store(true)
	if g.quotas(t.Context())["gpt"].Status != "unavailable" {
		t.Fatal("returned a cached result as a successful live query")
	}
	callGateway(g, "/v1/responses", benchKey, `{"model":"gpt-6.1-terra","stream":true}`)
	var out bytes.Buffer
	if err := (UsageOptions{Provider: "codex"}).Print(g.stats.path, &out); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(out.String()), " ")
	if !strings.Contains(text, "All time gpt codex Pro 200 (pro) gpt-6.1-terra standard 1") ||
		!strings.Contains(text, "primary: 11% used") || strings.Contains(text, "prolite") || strings.Contains(text, "private-") {
		t.Fatalf("unexpected subscription or saved quota: %s", text)
	}
}

func TestCodexPlanEvidence(t *testing.T) {
	const named = "event: codex.rate_limits\ndata: {\"plan_type\":\"promax\"}\n\n"
	const update = "data: {\"type\":\"codex.rate_limits\",\"plan_type\":\"pro\"}\n\n"
	const unrecognized = "data: {\"type\":\"codex.rate_limits\",\"plan_type\":\"private-sku\"}\n\n"
	for _, tc := range []struct {
		name, account, header, event, want string
		expired                            bool
		quotaAge                           time.Duration
	}{
		{name: "expired credential", account: "workspace", expired: true, want: "unknown plan_source=unknown plan_conflict=false"},
		{name: "other workspace", account: "different", want: "unknown plan_source=unknown plan_conflict=false"},
		{name: "expired quota", account: "workspace", quotaAge: 6 * time.Minute, want: "prolite plan_source=credential plan_conflict=false"},
		{name: "newer quota", account: "workspace", quotaAge: time.Minute, want: "pro plan_source=quota plan_conflict=true"},
		{name: "response header", account: "workspace", header: "plus", want: "plus plan_source=header plan_conflict=true"},
		{name: "stream update", account: "workspace", header: "plus", event: update, want: "pro plan_source=event plan_conflict=true"},
		{name: "named SSE event", account: "workspace", event: named, want: "promax plan_source=event plan_conflict=true"},
		{name: "unrecognized SKU", account: "workspace", event: unrecognized, want: "unknown plan_source=event plan_conflict=false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := benchGateway(t, "")
			claims := `{"https://api.openai.com/auth":{"chatgpt_account_id":"workspace","chatgpt_plan_type":"prolite"}}`
			if tc.expired {
				claims = `{"exp":1,` + claims[1:]
			}
			env := map[string]string{
				"GPT_MODELS": "gpt-6.2-astra", "CODEX_ACCOUNT_ID": tc.account,
				"CODEX_ACCESS_TOKEN": "x." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".x",
			}
			g.active.Load().models = catalog(func(k string) string { return env[k] }, providers)
			if tc.quotaAge != 0 {
				g.active.Load().quota.Store(&codexSnapshot{Observed: time.Now().Add(-tc.quotaAge), Plan: "pro"})
			}
			data := `data: {"type":"response.output_text.delta","delta":"codex.rate_limits","plan_type":"private-delta"}` + "\n\n" + tc.event + response
			g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
				return &http.Response{StatusCode: 200, Header: http.Header{"X-Codex-Plan-Type": {tc.header}},
					Body: io.NopCloser(strings.NewReader(data))}
			})
			const body = `{"model":"gpt-6.2-astra","stream":true,"service_tier":"ultrafast"}`
			for range 2 {
				w := callGateway(g, "https://host.test/v1/responses", benchKey, body)
				if w.Body.String() != data || w.Header().Get("Turngate-Service-Tier") != "ultrafast" {
					t.Fatal("changed response stream or service tier")
				}
			}
			text := diagnosticText(g)
			for _, want := range []string{
				"event=completed vendor=gpt status=200 count=2 ",
				"via=relay provider=codex model=gpt-6.2-astra tier=ultrafast format=sse_fallback stage=terminal plan=" + tc.want,
				"upload_count=2", "headers_count=2", "first_write_count=2", "first_event_count=2", "persist_count=2",
				fmt.Sprintf("upload_bytes=%d decoded_bytes=%d response_bytes=%d measured=2 input=200 output=4 cached=20", 2*len(body), 2*len(body), 2*len(data)),
			} {
				if !strings.Contains(text, want) {
					t.Fatalf("missing %s in %s", want, text)
				}
			}
			if strings.Contains(text, "private-") || strings.Contains(text, env["CODEX_ACCESS_TOKEN"]) || strings.Contains(text, "workspace") {
				t.Fatal("private data appeared in diagnostics")
			}
		})
	}
}

func TestPrivateUsageDirectoryFailureAndRecovery(t *testing.T) {
	g := benchGateway(t, "")
	env := map[string]string{"GPT_MODELS": "gpt-6.1-terra", "CODEX_ACCESS_TOKEN": "fixture-only"}
	g.active.Load().models = catalog(func(k string) string { return env[k] }, providers)
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		data := response
		if r.Method == "GET" {
			data = `{"plan_type":"prolite","rate_limit":{"primary_window":{"used_percent":21}}}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}
	})
	dir := g.stats.path + ".d"
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	const body = `{"model":"gpt-6.1-terra","stream":true}`
	if q := g.quotas(t.Context())["gpt"]; q.Status != "ok" || *q.Windows[0].Used != 21 || g.stats.unsaved {
		t.Fatal("snapshot failure changed the live quota or marked usage unsaved")
	}
	if w := callGateway(g, "/v1/responses", benchKey, body); w.Code != 200 || w.Body.String() != response || !g.stats.unsaved {
		t.Fatal("detail failure blocked the stream or was hidden")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("Host wrote to a non-private directory")
	}
	logs := diagnosticText(g)
	if !strings.Contains(logs, "event=quota_snapshot_failed") || !strings.Contains(logs, "event=usage_details_failed") ||
		strings.Contains(logs, "event=usage_totals_failed") {
		t.Fatalf("misidentified storage failure: %s", logs)
	}
	filter := UsageOptions{Plan: "prolite"}
	if PrintUsage(g.stats.path, io.Discard) != nil || filter.Print(g.stats.path, io.Discard) == nil {
		t.Fatal("unexpected availability of totals or private detail")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	g.quotas(t.Context())
	callGateway(g, "/v1/responses", benchKey, body)
	var out bytes.Buffer
	if err := filter.Print(g.stats.path, &out); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(out.String()), " ")
	if g.stats.unsaved || !strings.Contains(text, "All time Total - - - - 2 0 0 2 200 4 20 204") ||
		!strings.Contains(text, "primary: 21% used") || strings.Contains(text, "Unattributed") {
		t.Fatalf("failed to recover the two original calls and quota: %s", text)
	}
}

func TestGLMBillingPaths(t *testing.T) {
	g := benchGateway(t, "")
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(lastEvent))}
	})
	for _, plan := range []string{"coding", "api"} {
		env := map[string]string{"GLM_MODELS": "glm-5.4", "GLM_API_KEY": "private-glm-key", "GLM_PLAN": plan}
		g.active.Load().models = catalog(func(k string) string { return env[k] }, providers)
		callGateway(g, "/v1/chat/completions", benchKey, `{"model":"glm-5.4","stream":true}`)
	}
	var out bytes.Buffer
	if err := (UsageOptions{By: "provider", Provider: "glm"}).Print(g.stats.path, &out); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(out.String()), " ")
	for _, provider := range []string{"glm-coding", "glm-api"} {
		if !strings.Contains(text, "All time glm "+provider+" - - - 1 0 0 1 12345 279 9000 12624") {
			t.Fatalf("unexpected GLM aggregation: %s", text)
		}
	}
}
