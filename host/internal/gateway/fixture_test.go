package gateway

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ChangeHow/turngate/host/internal/accounts"
	"github.com/ChangeHow/turngate/host/internal/server"
	"github.com/zalando/go-keyring"
)

// Compiled only into the cross-process test executable. Production binaries
// cannot change a plan's destination or enable the synthetic upstream.
type localVendor struct{ addr string }

// Preserve the production tunnel observer while counting encoded uploads.
type fixtureGateway struct {
	*gateway
	zstdPosts *atomic.Int64
}

func (g fixtureGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.Header.Get("Content-Encoding") == "zstd" {
		g.zstdPosts.Add(1)
	}
	g.gateway.ServeHTTP(w, r)
}

func (v localVendor) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.URL.Scheme, r.URL.Host = "http", v.addr
	return http.DefaultTransport.RoundTrip(r)
}

const chunk = `data: {"id":"chatcmpl-fixture","model":"fixture-deepseek","object":"chat.completion.chunk","created":1700000000,"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}` + "\n\n"
const final = `data: {"id":"chatcmpl-fixture","model":"fixture-deepseek","object":"chat.completion.chunk","created":1700000000,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12345,"completion_tokens":279,"prompt_cache_hit_tokens":9000}}` + "\n\ndata: [DONE]\n\n"
const response = `event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","role":"assistant","id":"msg_1","status":"in_progress","content":[]},"sequence_number":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","delta":"ok","output_index":0,"content_index":0,"item_id":"msg_1","sequence_number":1}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","model":"fixture-gpt","status":"completed","output":[],"usage":{"input_tokens":100,"output_tokens":2,"input_tokens_details":{"cached_tokens":10}}}}

`

// A raw contract client can pause the stream until it sees the first argument
// fragment. OpenCode instead executes the read and sends back the tool result.
func fixtureTool(w http.ResponseWriter, r *http.Request, release <-chan struct{}) {
	first := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"path\":"}}]}}]}` + "\n\n"
	last := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"turngate-fixture.txt\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" +
		`data: {"choices":[],"usage":{"prompt_tokens":19,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":12}}}` + "\n\ndata: [DONE]\n\n"
	if r.URL.Path == "/backend-api/codex/responses" {
		first = `event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":""}}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"path\":"}

`
		last = `event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"\"turngate-fixture.txt\"}"}

event: response.function_call_arguments.done
data: {"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"path\":\"turngate-fixture.txt\"}"}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":"{\"path\":\"turngate-fixture.txt\"}","status":"completed"}}

event: response.completed
data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":19,"output_tokens":4,"input_tokens_details":{"cached_tokens":12}}}}

`
	} else if release == nil {
		// A thinking-mode Chat tool round must carry the opaque marker back
		// on the assistant message that requested the tool.
		io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"reasoning_content":"turngate-reasoning-marker"}}]}`+"\n\n")
	}
	io.WriteString(w, first)
	w.(http.Flusher).Flush()
	if release != nil {
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
	}
	io.WriteString(w, last)
}

// Count a variant only when the synthetic vendor receives its native controls.
func fixtureVariant(data []byte) string {
	var body struct {
		Model     string
		Tier      string `json:"service_tier"`
		Store     *bool
		Include   []string
		Reasoning *struct{ Effort, Summary string }
		Effort    *string `json:"reasoning_effort"`
		Thinking  *struct {
			Type  string
			Clear *bool `json:"clear_thinking"`
		}
	}
	if json.Unmarshal(data, &body) != nil {
		return ""
	}
	key := body.Model + "/"
	if body.Model == "gpt-5.4" || body.Model == "gpt-5.6-luna" || body.Model == "gpt-6.2-astra" {
		if body.Store == nil || *body.Store || body.Thinking != nil || body.Effort != nil ||
			body.Reasoning == nil || body.Reasoning.Summary != "auto" || !slices.Contains(body.Include, "reasoning.encrypted_content") {
			return ""
		}
		if body.Tier != "" {
			if body.Tier != "priority" && body.Tier != "ultrafast" {
				return ""
			}
			key += body.Tier + "/"
		}
		return key + body.Reasoning.Effort
	}
	if body.Thinking == nil || body.Reasoning != nil {
		return ""
	}
	switch body.Model {
	case "glm-5.4":
		if body.Thinking.Clear == nil || *body.Thinking.Clear {
			return ""
		}
	case "deepseek-flash":
		if body.Thinking.Clear != nil {
			return ""
		}
		if body.Thinking.Type == "disabled" && body.Effort == nil {
			return key + "none"
		}
	default:
		return ""
	}
	if body.Thinking.Type != "enabled" || body.Effort == nil || *body.Effort == "none" {
		return ""
	}
	return key + *body.Effort
}

func TestFixtureHost(t *testing.T) {
	if os.Getenv("TURNGATE_FIXTURE") != "1" {
		t.Skip("started by bench/cluster.mjs")
	}
	ctx, cancel := signal.NotifyContext(t.Context(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	var requests, cancellations, rateLimited, zstdPosts atomic.Int64
	var thinkingMu sync.Mutex
	thinking := make(map[string]int)
	webThinking := os.Getenv("GLM_MODELS") == "glm-5.4" && os.Getenv("DEEPSEEK_MODELS") == "deepseek-flash"
	var rejectNext atomic.Bool
	var readNext, expectResult atomic.Bool
	release := make(chan struct{}, 1)
	managed := os.Getenv("TURNGATE_MANAGED")
	profile := accounts.Profile{
		GLM: "fixture-glm-only", DeepSeek: "fixture-deepseek-only",
		Codex: "fixture-codex-only", GPTModels: "gpt-5.6-luna",
	}
	if managed != "" {
		keyring.MockInit()
		defer keyring.MockRestore()
		initial := profile
		if managed == "reload" {
			initial = accounts.Profile{DeepSeek: profile.DeepSeek}
		}
		if err := accounts.Write("fixture", accounts.Active, initial); err != nil {
			t.Fatal(err)
		}
	}
	stream := strings.Repeat(chunk, 63) + final
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if managed == "reload" && r.Method == "POST" && r.URL.Path == "/stage-providers" {
			next := profile
			next.Revision = strings.Repeat("b", 32)
			if accounts.Write("fixture", accounts.Active, next) != nil {
				w.WriteHeader(500)
				return
			}
			w.WriteHeader(204)
			return
		}
		if r.Method == "POST" && r.URL.Path == "/reject-next" {
			rejectNext.Store(true)
			w.WriteHeader(204)
			return
		}
		if r.Method == "POST" && r.URL.Path == "/read-next" {
			readNext.Store(true)
			w.WriteHeader(204)
			return
		}
		if r.Method == "POST" && r.URL.Path == "/release-tool" {
			select {
			case release <- struct{}{}:
				w.WriteHeader(204)
			default:
				w.WriteHeader(409)
			}
			return
		}
		if r.Method == "GET" {
			switch r.URL.Path {
			case "/stats":
				fmt.Fprintf(w, `{"requests":%d,"cancellations":%d,"rateLimited":%d,"zstdPosts":%d}`,
					requests.Load(), cancellations.Load(), rateLimited.Load(), zstdPosts.Load())
			case "/thinking-stats":
				if !webThinking {
					w.WriteHeader(404)
					return
				}
				thinkingMu.Lock()
				json.NewEncoder(w).Encode(thinking)
				thinkingMu.Unlock()
			case "/backend-api/wham/usage":
				if managed == "true" {
					fmt.Fprintf(w, `{"plan_type":"prolite","rate_limit":{"primary_window":{"used_percent":37.5,"limit_window_seconds":604800,"reset_at":%d}}}`, time.Now().Add(72*time.Hour).Unix())
				} else {
					io.WriteString(w, `{"plan_type":"promax","rate_limit":{"primary_window":{"used_percent":12,"limit_window_seconds":18000}}}`)
				}
			case "/backend-api/codex/models":
				// The upstream lists base routes. Speed choices only exist in OpenCode.
				io.WriteString(w, `{"models":[
					{"slug":"gpt-6.3-astra","visibility":"list","context_window":272000},
					{"slug":"gpt-6.2-astra","visibility":"list","context_window":272000},
					{"slug":"gpt-6.2-sol","visibility":"list","context_window":500000},
					{"slug":"gpt-6.1-terra","visibility":"list","context_window":500000},
					{"slug":"gpt-6.1-sol","visibility":"list","context_window":500000},
					{"slug":"gpt-6-sol","visibility":"list","context_window":272000},
					{"slug":"gpt-6-luna","visibility":"list","context_window":272000},
					{"slug":"gpt-6-astra","visibility":"list","context_window":272000},
					{"slug":"gpt-5.6-luna","visibility":"list","context_window":272000},
					{"slug":"gpt-internal","visibility":"hide"}]}`)
			case "/models":
				io.WriteString(w, `{"data":[{"id":"deepseek-flash"},{"id":"deepseek-v4-pro"}]}`)
			case "/api/coding/paas/v4/models":
				io.WriteString(w, `{"data":[{"id":"glm-5.4"},{"id":"glm-5.3"},{"id":"glm-5.3-flash"}]}`)
			case "/api/monitor/usage/quota/limit":
				http.Error(w, "fixture-only quota failure", 503)
			case "/user/balance":
				io.WriteString(w, `{"balance_infos":[{"currency":"CNY","total_balance":"10.00"}]}`)
			default:
				w.WriteHeader(404)
			}
			return
		}
		requests.Add(1)
		credential := "fixture-vendor-only"
		if managed != "" {
			switch r.URL.Path {
			case "/backend-api/codex/responses":
				credential = profile.Codex
			case "/api/coding/paas/v4/chat/completions":
				credential = profile.GLM
			default:
				credential = profile.DeepSeek
			}
		}
		if r.URL.Path != "/direct" && r.Header.Get("Authorization") != "Bearer "+credential {
			http.Error(w, "unexpected authentication", 401)
			return
		}
		head, err := io.ReadAll(io.LimitReader(r.Body, 128))
		if err != nil {
			return
		}
		if webThinking {
			rest, err := io.ReadAll(r.Body)
			if err != nil {
				return
			}
			data := append(bytes.Clone(head), rest...)
			r.Body = io.NopCloser(bytes.NewReader(rest))
			// Standalone generate/text calls can omit affinity. Session prompts
			// and their tool continuations must carry it through the Host.
			session := bytes.Contains(data, []byte("turngate-first-turn"))
			if r.URL.Path == "/backend-api/codex/responses" {
				var body struct {
					CacheKey string `json:"prompt_cache_key"`
				}
				if json.Unmarshal(data, &body) != nil || (session && body.CacheKey == "") ||
					r.Header.Get("Session-Id") != body.CacheKey || r.Header.Get("Thread-Id") != body.CacheKey {
					http.Error(w, "incorrect Codex session affinity", 400)
					return
				}
			}
			if session {
				variant := fixtureVariant(data)
				if variant == "" {
					http.Error(w, "invalid thinking controls", 400)
					return
				}
				thinkingMu.Lock()
				thinking[variant]++
				thinkingMu.Unlock()
			}
		}
		native := readNext.Swap(false)
		if native || bytes.Contains(head, []byte(`"_fixture":"tool"`)) {
			rest, err := io.ReadAll(r.Body)
			data := append(head, rest...)
			if err != nil || !bytes.Contains(data, []byte(`"tools":[`)) || !bytes.Contains(data, []byte(`"name":"read"`)) {
				http.Error(w, "missing tool", 400)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if r.URL.Path == "/backend-api/codex/responses" {
				// Codex can stream events without declaring a media type.
				// Suppress net/http's automatic text/plain detection too.
				w.Header()["Content-Type"] = nil
			}
			if native {
				if !bytes.Contains(data, []byte("turngate-first-turn")) || !bytes.Contains(data, []byte(`"role":"assistant"`)) {
					http.Error(w, "missing history", 400)
					return
				}
				if r.URL.Path != "/backend-api/codex/responses" && bytes.Contains(data, []byte(`"max_completion_tokens":`)) {
					http.Error(w, "unexpected chat token limit field", 400)
					return
				}
				expectResult.Store(true)
				fixtureTool(w, r, nil)
			} else {
				fixtureTool(w, r, release)
			}
			return
		}
		if expectResult.Swap(false) {
			rest, err := io.ReadAll(r.Body)
			data := append(head, rest...)
			if err != nil || !bytes.Contains(data, []byte("call_1")) || !bytes.Contains(data, []byte("turngate-file-receipt")) {
				http.Error(w, "missing tool result", 400)
				return
			}
			if r.URL.Path != "/backend-api/codex/responses" && !bytes.Contains(data, []byte(`"reasoning_content":"turngate-reasoning-marker"`)) {
				http.Error(w, "missing chat reasoning field", 400)
				return
			}
		}
		if _, err = io.Copy(io.Discard, r.Body); err != nil {
			return
		}
		if rejectNext.Swap(false) || bytes.Contains(head, []byte(`"_fixture":"reject"`)) {
			rateLimited.Add(1)
			http.Error(w, "private provider detail", 429)
			return
		}
		if bytes.Contains(head, []byte(`"_fixture":"redirect"`)) {
			http.Redirect(w, r, "/direct", 307)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if r.URL.Path == "/backend-api/codex/responses" {
			io.WriteString(w, response)
			if bytes.Contains(head, []byte(`"_fixture":"cut-after-terminal"`)) {
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
			return
		}
		io.WriteString(w, chunk)
		w.(http.Flusher).Flush()
		switch {
		case bytes.Contains(head, []byte(`"_fixture":"hold"`)):
			select {
			case <-r.Context().Done():
				cancellations.Add(1)
			case <-ctx.Done():
			}
		case bytes.Contains(head, []byte(`"_fixture":"cut"`)):
			panic(http.ErrAbortHandler)
		case bytes.Contains(head, []byte(`"_fixture":"aborted"`)):
			io.WriteString(w, `data: {"choices":[{"index":0,"delta":{},"finish_reason":"aborted"}]}`+"\n\n"+
				`data: {"choices":[],"usage":{"prompt_tokens":17,"completion_tokens":1,"prompt_cache_hit_tokens":9}}`+"\n\ndata: [DONE]\n\n")
		default:
			io.WriteString(w, stream)
		}
	}))
	defer up.Close()
	fmt.Println("fixture upstream on", up.Listener.Addr())
	settings := map[string]string{
		"CODEX_ACCESS_TOKEN": "fixture-vendor-only", "GLM_API_KEY": "fixture-vendor-only", "DEEPSEEK_API_KEY": "fixture-vendor-only",
		"GPT_MODELS":      cmp.Or(os.Getenv("GPT_MODELS"), "fixture-gpt"),
		"GLM_MODELS":      cmp.Or(os.Getenv("GLM_MODELS"), "fixture-glm"),
		"DEEPSEEK_MODELS": cmp.Or(os.Getenv("DEEPSEEK_MODELS"), "fixture-deepseek"),
		"GATEWAY_KEYS":    os.Getenv("GATEWAY_KEYS"), "GATEWAY_KEY_DIR": os.Getenv("GATEWAY_KEY_DIR"),
		"USAGE_FILE": os.Getenv("USAGE_FILE"), "RELAY_KEY": os.Getenv("RELAY_KEY"),
	}
	env := func(key string) string { return settings[key] }
	if managed != "" {
		settings["GATEWAY_KEYCHAIN_SERVICE"] = "fixture"
	}
	g, err := New(env)
	if err != nil {
		t.Fatal(err)
	}
	g.client.Transport = localVendor{up.Listener.Addr().String()}
	defer g.StartDiagnostics()()
	defer g.WatchAccounts()()
	if err := server.Run(ctx, os.Getenv, fixtureGateway{g, &zstdPosts}); err != nil {
		t.Fatal(err)
	}
}
