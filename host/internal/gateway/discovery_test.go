package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChangeHow/turngate/host/internal/accounts"
	"github.com/zalando/go-keyring"
)

func managedCatalogHost(t *testing.T, service string, p accounts.Profile) *gateway {
	t.Helper()
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	if err := accounts.Write(service, accounts.Active, p); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"GATEWAY_KEYS": benchKey, "GATEWAY_KEYCHAIN_SERVICE": service,
		"USAGE_FILE": filepath.Join(t.TempDir(), "usage.json"),
	}
	g, err := New(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestCatalogWaiterHonorsDeadline(t *testing.T) {
	g := managedCatalogHost(t, "slow-catalog", accounts.Profile{DeepSeek: "fixture-deepseek"})
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"deepseek-v4-pro"}]}`))}
	})
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- callGateway(g, "/v1/models", benchKey, "") }()
	select {
	case <-started:
	case <-first:
		t.Fatal("catalog read did not reach the vendor")
	}
	// A second workspace may have little time left after changing accounts.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		req := httptest.NewRequestWithContext(ctx, "GET", "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+benchKey)
		g.ServeHTTP(httptest.NewRecorder(), req)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("timed-out workspace still waiting for another workspace's discovery")
	}
	close(release)
	<-done
	if got := <-first; !strings.Contains(got.Body.String(), "deepseek-v4-pro") || calls.Load() != 1 {
		t.Fatal("a waiting workspace interrupted or duplicated the shared lookup")
	}
}

func TestCodingCatalogTracksNewModels(t *testing.T) {
	g := managedCatalogHost(t, "coding-catalog", accounts.Profile{GLM: "fixture-coding-key"})
	body := `{"data":[{"id":"glm-future"},{"id":"glm-future"},{"id":"glm-voice","output_modalities":["audio"]},{"id":"deepseek-other"}]}`
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		if r.Method != "GET" || r.URL.String() != "https://open.bigmodel.cn/api/coding/paas/v4/models" || r.Header.Get("Authorization") != "Bearer fixture-coding-key" {
			t.Error("unexpected Coding Plan request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
	})
	check := func(want string, stale bool) {
		t.Helper()
		g.active.Load().discovery.next = time.Time{}
		w := callGateway(g, "/v1/models", benchKey, "")
		var list modelList
		if json.Unmarshal(w.Body.Bytes(), &list) != nil || slices.Contains(list.Stale, "glm") != stale ||
			(want == "" && len(list.Data) != 0) || (want != "" && (len(list.Data) != 1 || list.Data[0].ID != want || list.Data[0].Path != "/chat/completions")) {
			t.Fatalf("unexpected GLM catalog: %s", w.Body.String())
		}
	}
	check("glm-future", false)
	body = `{"error":"unavailable"}`
	check("glm-future", true)
	body = `{"data":[]}`
	check("", false)
	body = `{"data":[{"id":"glm-next"}]}`
	check("glm-next", false)
}

func TestDiscoveryDuringAccountChange(t *testing.T) {
	const service = "catalog-reload"
	old := accounts.Profile{DeepSeek: "old-deepseek-key"}
	next := accounts.Profile{DeepSeek: "new-deepseek-key", GLM: "new-glm-credential"}
	g := managedCatalogHost(t, service, old)
	started, release := make(chan struct{}), make(chan struct{})
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		body := `{"data":[{"id":"deepseek-v4-pro"}]}`
		switch r.Header.Get("Authorization") {
		case "Bearer " + old.DeepSeek:
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			body = `{"data":[{"id":"deepseek-old"}]}`
		case "Bearer " + next.DeepSeek:
			if r.Method == "POST" {
				body = `{"usage":{"prompt_tokens":2,"completion_tokens":1}}`
			}
		case "Bearer " + next.GLM:
			body = `{"data":[{"id":"glm-5.4"}]}`
		default:
			t.Error("unexpected catalog authorization")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
	})
	pending := make(chan *httptest.ResponseRecorder, 1)
	go func() { pending <- callGateway(g, "/v1/models", benchKey, "") }()
	select {
	case <-started:
	case <-pending:
		t.Fatal("initial catalog read did not reach the vendor")
	}
	if err := accounts.Write(service, accounts.Active, next); err != nil {
		t.Fatal(err)
	}
	if err := g.Reload(); err != nil {
		t.Fatal(err)
	}
	fresh := callGateway(g, "/v1/models", benchKey, "")
	close(release)
	if late := <-pending; fresh.Code != 200 || late.Code != 200 || !strings.Contains(fresh.Body.String(), "deepseek-v4-pro") ||
		!strings.Contains(fresh.Body.String(), "glm-5.4") || late.Body.String() != fresh.Body.String() {
		t.Fatal("a late catalog response published the previous account's routes")
	}
	for id, want := range map[string]int{"deepseek-old": 404, "deepseek-v4-pro": 200} {
		if w := callGateway(g, "/v1/chat/completions", benchKey, `{"model":"`+id+`"}`); w.Code != want {
			t.Errorf("incorrect route for %s after account change: %d", id, w.Code)
		}
	}
}

func TestManagedCatalogRefresh(t *testing.T) {
	env := map[string]string{
		"GATEWAY_KEYS": benchKey, "GATEWAY_KEYCHAIN_SERVICE": "test",
		"USAGE_FILE":     filepath.Join(t.TempDir(), "usage.json"),
		"OPENAI_API_KEY": "must-not-bill", "GPT_MODELS": "must-not-publish",
	}
	profile := accounts.Profile{AccountID: "workspace", GPTModels: "gpt-5.6-luna", DeepSeek: "private-deepseek"}
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	login := accounts.LegacyLogin{Access: "renewed-access-token", Refresh: "refresh-token-fixture", AccountID: "workspace", Expires: time.Now().Add(time.Hour).Unix()}
	if profile.SelectLegacy(login) != nil || profile.StoreLegacy("test", login) != nil || accounts.Write("test", accounts.Active, profile) != nil {
		t.Fatal("cannot initialize managed login")
	}
	g, err := New(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var fail atomic.Bool
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		if r.Method != "GET" || r.URL.Scheme != "https" {
			t.Error("unexpected discovery request")
		}
		calls.Add(1)
		status, data := 200, ""
		switch r.URL.Host + r.URL.Path {
		case "chatgpt.com/backend-api/codex/models":
			if r.Header.Get("Authorization") != "Bearer renewed-access-token" || r.Header.Get("ChatGPT-Account-ID") != "workspace" || r.URL.Query().Get("client_version") == "" {
				t.Error("missing subscription authorization or catalog version")
			}
			data = `{"models":[{"slug":"gpt-6.1-sol","visibility":"list","context_window":500000,"max_context_window":872000,"description":"private"},
				{"slug":"gpt-6.1-sol","visibility":"list"},
				{"slug":"gpt-5.6-luna","visibility":"hide"},{"slug":"gpt-renewed-access-token","visibility":"list"},
				{"slug":"gpt-a,gpt-b","visibility":"list"},{"slug":"glm-5.4","visibility":"list"}]}`
			if fail.Load() {
				status, data = 503, "private upstream error"
			}
		case "api.deepseek.com/models":
			if r.Header.Get("Authorization") != "Bearer private-deepseek" {
				t.Error("wrong API credential")
			}
			data = `{"data":[{"id":"deepseek-v4-pro","output_modalities":["text"]},{"id":"deepseek-speech","output_modalities":["audio"]},
				{"id":"deepseek-bad id"},{"id":"gpt-6.1-sol"},{"id":"deepseek-private-deepseek"}]}`
			if fail.Load() {
				data = `{"data":[{"id":"deepseek-flash"}]}`
			}
		default:
			t.Error("unexpected destination")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(data))}
	})
	if w := callGateway(g, "/v1/models", "bad", ""); w.Code != 401 || calls.Load() != 0 {
		t.Fatal("discovery started without authorization")
	}
	read := func(path string, want, stale []string) {
		w := callGateway(g, path, benchKey, "")
		var got modelList
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
			t.Error("invalid catalog response")
			return
		}
		var ids []string
		for _, r := range got.Data {
			ids = append(ids, r.ID)
		}
		if slices.Contains(want, "gpt-6.1-sol") && !strings.Contains(w.Body.String(), `"inputLimit":500000`) {
			t.Error("missing Codex input limit in discovered or retained catalog")
		}
		if !slices.Equal(ids, want) || !slices.Equal(got.Stale, stale) || strings.Contains(w.Body.String(), "private") {
			t.Errorf("unexpected model IDs or fallback status: %v, %v", ids, got.Stale)
		}
	}
	initial := []string{"deepseek-flash", "gpt-5.6-luna"}
	read("/v1/models?configured=1", initial, nil)
	if calls.Load() != 0 {
		t.Fatal("startup verification contacted a vendor")
	}
	var group sync.WaitGroup
	for range 6 {
		group.Go(func() { read("/v1/models", []string{"deepseek-v4-pro", "gpt-6.1-sol"}, nil) })
	}
	group.Wait()
	// A remote device cannot request the local process receipt over TLS.
	remote := callGateway(g, "https://host.test/v1/models?configured=1", benchKey, "")
	var list modelList
	if remote.Code != 200 || json.Unmarshal(remote.Body.Bytes(), &list) != nil ||
		list.Revision != nil || list.Reloads != 0 || list.PID != 0 || !strings.Contains(remote.Body.String(), "deepseek-v4-pro") {
		t.Fatal("remote discovery returned local management information")
	}
	if calls.Load() != 2 {
		t.Fatal("concurrent workspaces duplicated discovery")
	}
	if w := callGateway(g, "/v1/responses", benchKey, `{"model":"gpt-5.6-luna","stream":true}`); w.Code != 404 {
		t.Fatal("withdrawn route still accepts requests")
	}
	fail.Store(true)
	g.active.Load().discovery.next = time.Time{}
	read("/v1/models", []string{"deepseek-flash", "gpt-6.1-sol"}, []string{"gpt"})
	read("/v1/models?configured=1", initial, nil)
	if calls.Load() != 4 || len(g.stats.days) != 0 {
		t.Fatal("discovery retried or affected model usage")
	}
}

func TestOpenAICatalogFiltersNonResponsesModels(t *testing.T) {
	p := openAI(func(k string) string {
		if k == "OPENAI_API_KEY" {
			return "private-api-key"
		}
		return ""
	})
	data := `{"data":[{"id":"gpt-4o-mini"},{"id":"o3"},{"id":"gpt-6.1-sol"},{"id":"gpt-4o-mini-tts"},
		{"id":"gpt-image-2"},{"id":"gpt-4o-realtime-preview"},{"id":"text-embedding-3-large"},{"id":"gpt-3.5-turbo"}]}`
	client := &http.Client{Transport: fixtureHTTP(func(r *http.Request) *http.Response {
		if r.URL.String() != "https://api.openai.com/v1/models" || r.Header.Get("Authorization") != "Bearer private-api-key" {
			t.Error("unexpected API catalog request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}
	})}
	if got := modelIDs(t.Context(), client, "gpt", p); !slices.Equal(got, []string{"gpt-4o-mini", "o3", "gpt-6.1-sol"}) {
		t.Fatalf("unexpected Responses models: %v", got)
	}
	data = `{"data":[]}`
	if got := modelIDs(t.Context(), client, "gpt", p); got == nil || len(got) != 0 {
		t.Fatal("empty catalog was treated as an outage")
	}
	data = `{"data":[]`
	if got := modelIDs(t.Context(), client, "gpt", p); got != nil {
		t.Fatal("malformed catalog was treated as authoritative")
	}
}
