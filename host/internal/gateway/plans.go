package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// A plan owns the wire differences for one upstream. The gateway alone
// dispatches requests and commits observations to the ledger.
type plan struct {
	protocol             string
	endpoint, credential string
	headers              func(*http.Request)
	prepare              func(map[string]json.RawMessage, bool) error
	allowance            readQuota
	observe              observeUsage
}

type providerFactory func(func(string) string) plan

var providers = map[string]providerFactory{
	"gpt":      openAI,
	"glm":      zhipu,
	"deepseek": deepSeek,
}

// VerifyLogin checks only the selected account, without a model POST. Reuse
// the same endpoints, authorization headers and quota parsers as the Host.
func VerifyLogin(vendor string, env func(string) string) error {
	factory, ok := providers[vendor]
	if !ok {
		return errors.New("unknown provider")
	}
	p := factory(env)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: noRedirect}
	if p.allowance != nil {
		if len(p.allowance(context.Background(), client)) == 0 {
			return errors.New("无法读取该账号的额度，请检查凭据、套餐和网络")
		}
		return nil
	}
	if vendor != "gpt" || p.credential == "" {
		return errors.New("missing provider credentials")
	}
	req, err := http.NewRequest(http.MethodGet, "https://api.openai.com/v1/models", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.credential)
	res, err := client.Do(req)
	if err != nil {
		return errors.New("无法连接 OpenAI，请检查网络")
	}
	defer res.Body.Close()
	var models struct{ Data []struct{ ID string } }
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&models) != nil {
		return errors.New("无法读取 OpenAI 模型列表，请检查 API Key 和读取模型的权限")
	}
	allowed := map[string]bool{}
	for _, m := range models.Data {
		allowed[m.ID] = true
	}
	for _, id := range strings.Split(env("GPT_MODELS"), ",") {
		if !allowed[id] {
			return errors.New("所选模型未出现在此 OpenAI 账号的模型列表中")
		}
	}
	return nil
}

type route struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Vendor  string `json:"vendor"`
	adapter plan
}

func catalog(env func(string) string, registry map[string]providerFactory) []route {
	var out []route
	for name, factory := range registry {
		p := factory(env)
		if p.credential == "" {
			continue
		}
		for _, id := range strings.Split(env(strings.ToUpper(name)+"_MODELS"), ",") {
			if id = strings.TrimSpace(id); id != "" {
				out = append(out, route{id, p.protocol, name, p})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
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
	req.Header.Set("Authorization", "Bearer "+p.credential)
	req.Header.Set("Content-Type", "application/json")
	if streaming {
		req.Header.Set("Accept", "text/event-stream")
	}
	if p.headers != nil {
		p.headers(req)
	}
	return req, nil
}

func openAI(env func(string) string) plan {
	p := plan{protocol: "/responses", endpoint: "https://api.openai.com/v1/responses", credential: env("OPENAI_API_KEY")}
	token := env("CODEX_ACCESS_TOKEN")
	p.prepare = func(obj map[string]json.RawMessage, stream bool) error {
		// Responses otherwise saves application state by default. Background
		// jobs and hosted conversations persist data independently of store.
		if string(obj["background"]) == "true" || (obj["conversation"] != nil && string(obj["conversation"]) != "null") {
			return errors.New("only stateless foreground responses are supported")
		}
		obj["store"] = json.RawMessage("false")
		if token == "" {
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
	if token == "" {
		return p
	}
	p.endpoint = "https://chatgpt.com/backend-api/codex/responses"
	p.credential = token
	account := env("CODEX_ACCOUNT_ID")
	p.headers = func(req *http.Request) {
		if account != "" {
			req.Header.Set("ChatGPT-Account-ID", account)
		}
		req.Header.Set("originator", "turngate")
		req.Header.Set("User-Agent", "turngate/0.1")
	}
	p.allowance = quotaReader("https://chatgpt.com/backend-api/wham/usage", "Bearer "+token, p.headers, codexQuota)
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
	p := plan{protocol: "/chat/completions", endpoint: "https://open.bigmodel.cn/api/coding/paas/v4/chat/completions", credential: env("GLM_API_KEY"), prepare: chatUsage}
	if env("GLM_PLAN") == "api" {
		p.endpoint = "https://open.bigmodel.cn/api/paas/v4/chat/completions"
		return p
	}
	p.allowance = quotaReader("https://open.bigmodel.cn/api/monitor/usage/quota/limit", p.credential, nil, glmQuota)
	return p
}

func deepSeek(env func(string) string) plan {
	p := plan{protocol: "/chat/completions", endpoint: "https://api.deepseek.com/chat/completions", credential: env("DEEPSEEK_API_KEY"), prepare: chatUsage}
	p.allowance = quotaReader("https://api.deepseek.com/user/balance", "Bearer "+p.credential, nil, deepSeekQuota)
	return p
}
