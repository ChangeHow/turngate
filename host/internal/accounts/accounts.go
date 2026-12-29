// Package accounts shares an opt-in Keychain profile between the local CLI
// and Host. Credentials are never expanded into the Host process environment.
package accounts

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"strings"

	"github.com/zalando/go-keyring"

	"github.com/ChangeHow/turngate/host/internal/devicekey"
)

const (
	Active  = "providers-v2"
	Pending = "providers-pending"
)

type Profile struct {
	GLM       string `json:"glm,omitempty"`
	DeepSeek  string `json:"deepseek,omitempty"`
	OpenAI    string `json:"openai,omitempty"`
	Codex     string `json:"codex,omitempty"`
	AccountID string `json:"account,omitempty"`
	GPTModels string `json:"models,omitempty"`
}

var (
	secret  = regexp.MustCompile(`^[!-~]+$`)
	model   = regexp.MustCompile(`^(gpt-[a-zA-Z0-9]|o[0-9])[a-zA-Z0-9._-]{0,123}$`)
	account = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

func ValidateSecret(s string) error {
	if len(s) < 12 || len(s) > 8192 || !secret.MatchString(s) || devicekey.Reserved(s) {
		return errors.New("请输入厂商凭据，请勿使用 Turngate 设备 Key")
	}
	return nil
}

func ValidateModels(ids string) error {
	seen := map[string]bool{}
	for _, id := range strings.Split(ids, ",") {
		if !model.MatchString(id) || seen[id] {
			return errors.New("请填写不重复的 GPT 模型 ID，多个用英文逗号分隔")
		}
		seen[id] = true
	}
	return nil
}

func (p Profile) Validate() error {
	if p == (Profile{}) {
		return errors.New("未配置厂商账号")
	}
	if p.OpenAI != "" && p.Codex != "" || p.AccountID != "" && (p.Codex == "" || !account.MatchString(p.AccountID) || devicekey.Reserved(p.AccountID)) {
		return errors.New("请检查 OpenAI 登录方式和账户 ID")
	}
	if p.OpenAI != "" || p.Codex != "" || p.GPTModels != "" {
		if p.OpenAI == "" && p.Codex == "" || ValidateModels(p.GPTModels) != nil {
			return errors.New("请检查 OpenAI 模型和凭据")
		}
	}
	seen := map[string]bool{}
	for _, value := range []string{p.GLM, p.DeepSeek, p.OpenAI, p.Codex} {
		if value == "" {
			continue
		}
		if err := ValidateSecret(value); err != nil {
			return err
		}
		if seen[value] || value == p.AccountID || strings.Contains(p.GPTModels, value) {
			return errors.New("请为每家厂商使用独立凭据")
		}
		seen[value] = true
	}
	return nil
}

// The macOS launcher uses a separate registration item. Check before the
// first verification GET, not just when starting the gateway.
func (p Profile) CheckRegistration(service string) error {
	stored, err := keyring.Get(service, "registration")
	if err != nil || stored == "" {
		return errors.New("无法检查 Relay 注册凭据，请确认 Host 登录钥匙串已解锁")
	}
	for _, field := range []string{p.GLM, p.DeepSeek, p.OpenAI, p.Codex, p.AccountID} {
		if stored == field || stored == "tg1-"+base64.StdEncoding.EncodeToString([]byte(field)) {
			return errors.New("厂商账号不能使用 Relay 注册凭据")
		}
	}
	return nil
}

// Env is the complete managed inventory. Do not fall back to ambient vendor
// credentials when a provider is missing or its authorization method changes.
func (p Profile) Env(fallback func(string) string) func(string) string {
	values := map[string]string{
		"GLM_API_KEY": p.GLM, "GLM_MODELS": "glm-5.4", "GLM_PLAN": "coding",
		"DEEPSEEK_API_KEY": p.DeepSeek, "DEEPSEEK_MODELS": "deepseek-flash",
		"OPENAI_API_KEY": p.OpenAI, "CODEX_ACCESS_TOKEN": p.Codex,
		"CODEX_ACCOUNT_ID": p.AccountID, "GPT_MODELS": p.GPTModels,
	}
	return func(name string) string {
		if value, managed := values[name]; managed {
			return value
		}
		return fallback(name)
	}
}

func missing(err error) bool {
	var exit *exec.ExitError
	return errors.Is(err, keyring.ErrNotFound) || errors.As(err, &exit) && exit.ExitCode() == 44
}

func Read(service, slot string) (Profile, error) {
	value, err := keyring.Get(service, slot)
	if missing(err) {
		return Profile{}, nil
	}
	if err != nil {
		return Profile{}, errors.New("无法读取登录钥匙串，请在已解锁的 Host 上运行")
	}
	var p Profile
	if json.Unmarshal([]byte(value), &p) != nil || p.Validate() != nil {
		return Profile{}, errors.New("钥匙串中的厂商配置无效，已停止操作")
	}
	return p, nil
}

// Write verifies the result because macOS security -i may exit successfully
// even if a command was rejected. The zero profile clears only this slot.
func Write(service, slot string, p Profile) error {
	var err error
	if p == (Profile{}) {
		err = keyring.Delete(service, slot)
		if missing(err) {
			err = nil
		}
	} else {
		if err := p.Validate(); err != nil {
			return err
		}
		data, errJSON := json.Marshal(p)
		if errJSON != nil {
			return errors.New("无法编码厂商配置")
		}
		err = keyring.Set(service, slot, string(data))
		if errors.Is(err, keyring.ErrSetDataTooBig) {
			return errors.New("凭据总长度超出系统钥匙串写入限制")
		}
	}
	got, readErr := Read(service, slot)
	if err != nil || readErr != nil || got != p {
		return errors.New("无法确认钥匙串写入成功，请检查本机登录钥匙串")
	}
	return nil
}
