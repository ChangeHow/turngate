package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ChangeHow/turngate/host/internal/accounts"
)

type codexToken func(context.Context) (string, error)

var errAuthorization = errors.New("upstream authorization unavailable")

var codexSessionID = regexp.MustCompile(`^[\w.:-]{1,64}$`)

// A published plan is immutable. Refreshing its models never changes the
// credentials, billing path or parser of an in-flight request.
type plan struct {
	vendor, provider     string
	models               []model
	modelURL             string
	accepts              func(string) bool
	protocol             string
	endpoint, credential string
	authorize            func(*http.Request) error
	prepare              func(map[string]json.RawMessage, bool) error
	allowance            readQuota
	observe              observeUsage
}

type model struct {
	ID         string `json:"id"`
	InputLimit int    `json:"inputLimit,omitempty"`
}

func (p plan) withModels(models []model) *plan {
	p.models = models
	return &p
}

type providerFactory func(func(string) string) plan

var providers = map[string]providerFactory{
	"gpt":      openAI,
	"glm":      zhipu,
	"deepseek": deepSeek,
}

// VerifyLogin returns the initial GPT catalog without a model POST.
func VerifyLogin(vendor string, env func(string) string) (string, error) {
	factory, ok := providers[vendor]
	if !ok {
		return "", errors.New("unknown provider")
	}
	p := factory(env)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: noRedirect}
	if p.allowance != nil {
		if len(p.allowance(context.Background(), client)) == 0 {
			if vendor == "gpt" {
				return "", errors.New("未能核验该工作区的 Codex 订阅额度，请检查账号、套餐和网络。未切换到按量 API")
			}
			return "", errors.New("无法读取该账号的额度，请检查凭据、套餐和网络")
		}
		if vendor != "gpt" {
			return "", nil
		}
	}
	if vendor != "gpt" || p.credential == "" {
		return "", errors.New("missing provider credentials")
	}
	ids := p.modelIDs(context.Background(), client)
	if len(ids) == 0 {
		return "", errors.New("未读取到可用的 GPT 模型，请检查账号权限和网络后重新登录。原配置保持不变")
	}
	return strings.Join(ids, ","), nil
}

// Only the public projection crosses the wire or the worker handoff.
type route struct {
	model
	Path   string `json:"path"`
	Vendor string `json:"vendor"`
}

type inventory struct {
	plans map[string]*plan
	byID  map[string]*plan
	list  modelList
}

func catalog(env func(string) string, registry map[string]providerFactory) (*inventory, error) {
	plans := make(map[string]*plan)
	for name, factory := range registry {
		p := factory(env)
		if p.credential == "" && p.authorize == nil {
			continue
		}
		p.vendor = name
		for _, id := range strings.Split(env(strings.ToUpper(name)+"_MODELS"), ",") {
			if id = strings.TrimSpace(id); id != "" {
				p.models = append(p.models, model{ID: id})
			}
		}
		if len(p.models) != 0 {
			plans[name] = &p
		}
	}
	if len(plans) == 0 {
		return nil, errors.New("configure model IDs and credentials")
	}
	return indexPlans(plans, nil)
}

// Build the lookup table and picker together, including an explicit [] after
// withdrawal. Empty plans can still refresh and answer quota requests.
func indexPlans(plans map[string]*plan, stale []string) (*inventory, error) {
	c := &inventory{plans: plans, byID: make(map[string]*plan), list: modelList{Data: []route{}, Stale: stale}}
	for _, p := range plans {
		for _, m := range p.models {
			if !modelID.MatchString(m.ID) || m.InputLimit < 0 {
				return nil, errors.New("invalid model ID or limit")
			}
			if c.byID[m.ID] != nil {
				return nil, errors.New("duplicate model ID")
			}
			c.byID[m.ID] = p
			c.list.Data = append(c.list.Data, route{m, p.protocol, p.vendor})
		}
	}
	sort.Slice(c.list.Data, func(i, j int) bool { return c.list.Data[i].ID < c.list.Data[j].ID })
	slices.Sort(stale)
	return c, nil
}

func (p plan) request(ctx context.Context, obj map[string]json.RawMessage, raw []byte) (*http.Request, error) {
	streaming := string(obj["stream"]) == "true"
	if p.prepare != nil {
		if err := p.prepare(obj, streaming); err != nil {
			return nil, err
		}
		var err error
		raw, err = json.Marshal(obj)
		if err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	// Do not allow the transport to reconstruct a submitted model POST.
	req.GetBody = nil
	if p.authorize != nil {
		if err := p.authorize(req); err != nil {
			return nil, errAuthorization
		}
	} else {
		req.Header.Set("Authorization", "Bearer "+p.credential)
	}
	req.Header.Set("Content-Type", "application/json")
	if streaming {
		req.Header.Set("Accept", "text/event-stream")
	}
	if p.provider == "codex" {
		// ChatGPT routes the prompt cache by session-id. OpenCode already
		// supplies a stable affinity in the body, including on tool turns.
		// Never copy inbound headers or derive an ID from prompt contents.
		var key string
		if raw := obj["prompt_cache_key"]; len(raw) > 2 && len(raw) <= 2+6*64 &&
			json.Unmarshal(raw, &key) == nil && codexSessionID.MatchString(key) {
			req.Header.Set("Session-Id", key)
			req.Header.Set("Thread-Id", key)
		}
	}
	return req, nil
}

func openAI(env func(string) string) plan {
	return openAIPlan(env, nil)
}

func openAIPlan(env func(string) string, source codexToken) plan {
	p := plan{provider: "openai-api", protocol: "/responses", endpoint: "https://api.openai.com/v1/responses", credential: env("OPENAI_API_KEY")}
	p.modelURL = "https://api.openai.com/v1/models"
	p.accepts = func(id string) bool { return accounts.ValidateModels(id) == nil }
	token := env("CODEX_ACCESS_TOKEN")
	subscription := token != "" || source != nil
	p.prepare = func(obj map[string]json.RawMessage, stream bool) error {
		// Responses otherwise saves application state by default. Background
		// jobs and hosted conversations persist data independently of store.
		if string(obj["background"]) == "true" || (obj["conversation"] != nil && string(obj["conversation"]) != "null") {
			return errors.New("only stateless foreground responses are supported")
		}
		obj["store"] = json.RawMessage("false")
		if !subscription {
			return nil
		}
		if !stream {
			return errors.New("Codex requires streaming")
		}
		if _, ok := obj["instructions"]; !ok {
			obj["instructions"] = json.RawMessage(`""`)
		}
		delete(obj, "max_output_tokens")
		return nil
	}
	if !subscription {
		return p
	}
	p.provider = "codex"
	p.endpoint = "https://chatgpt.com/backend-api/codex/responses"
	p.modelURL = "https://chatgpt.com/backend-api/codex/models?client_version=0.180.0"
	p.credential = token
	account := env("CODEX_ACCOUNT_ID")
	p.authorize = func(req *http.Request) error {
		bearer := token
		if source != nil {
			var err error
			bearer, err = source(req.Context())
			if err != nil || bearer == "" {
				return errAuthorization
			}
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		if account != "" {
			req.Header.Set("ChatGPT-Account-ID", account)
		}
		req.Header.Set("originator", "turngate")
		req.Header.Set("User-Agent", "turngate/0.1")
		return nil
	}
	p.allowance = quotaReader("https://chatgpt.com/backend-api/wham/usage", "", p.authorize, func(b []byte) []window {
		return codexQuotaForAccount(b, account)
	})
	return p
}

func chatUsage(obj map[string]json.RawMessage, stream bool) error {
	if !stream {
		return nil
	}
	options := map[string]json.RawMessage{}
	if b := obj["stream_options"]; b != nil {
		if err := json.Unmarshal(b, &options); err != nil || options == nil {
			return errors.New("invalid stream options")
		}
	}
	options["include_usage"] = json.RawMessage("true")
	obj["stream_options"], _ = json.Marshal(options)
	return nil
}

func zhipu(env func(string) string) plan {
	p := plan{provider: "glm-coding", protocol: "/chat/completions", endpoint: "https://open.bigmodel.cn/api/coding/paas/v4/chat/completions", credential: env("GLM_API_KEY"), prepare: chatUsage}
	if env("GLM_PLAN") == "api" {
		p.provider = "glm-api"
		p.endpoint = "https://open.bigmodel.cn/api/paas/v4/chat/completions"
	} else {
		p.allowance = quotaReader("https://open.bigmodel.cn/api/monitor/usage/quota/limit", p.credential, nil, glmQuota)
	}
	// Coding subscriptions and the general API have different catalogs.
	p.modelURL = strings.TrimSuffix(p.endpoint, "/chat/completions") + "/models"
	p.accepts = glmID.MatchString
	return p
}

func deepSeek(env func(string) string) plan {
	p := plan{provider: "deepseek", protocol: "/chat/completions", endpoint: "https://api.deepseek.com/chat/completions", credential: env("DEEPSEEK_API_KEY"), prepare: chatUsage}
	p.modelURL = "https://api.deepseek.com/models"
	p.accepts = deepSeekID.MatchString
	p.allowance = quotaReader("https://api.deepseek.com/user/balance", "Bearer "+p.credential, nil, deepSeekQuota)
	return p
}
