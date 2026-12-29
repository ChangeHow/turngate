package accounts

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ChangeHow/turngate/host/internal/devicekey"
	"golang.org/x/oauth2"
)

// Codex device authorization uses its own polling protocol. Only the final
// code exchange and refresh are standard OAuth. No browser or local callback.
const issuer = "https://auth.openai.com"

var codex = oauth2.Config{
	ClientID:    "app_EMoamEEZ73f0CkXaXp7hrann",
	RedirectURL: issuer + "/deviceauth/callback",
	Endpoint:    oauth2.Endpoint{TokenURL: issuer + "/oauth/token", AuthStyle: oauth2.AuthStyleInParams},
}

var authClient = &http.Client{
	Timeout:       15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

var (
	codePattern = regexp.MustCompile(`^[a-zA-Z0-9-]{4,32}$`)
	errAnswer   = errors.New("Codex 授权响应无效，未保存账号")
	errExpired  = errors.New("Codex 授权失效，请重新运行 turngate auth login gpt --headless")
)

// LegacyLogin is kept in memory until the user confirms the change. Discard
// the ID token and the rest of the issuer response as soon as possible.
type LegacyLogin struct {
	Access    string `json:"access,omitempty"`
	Refresh   string `json:"refresh"`
	AccountID string `json:"account"`
	Expires   int64  `json:"expires,omitempty"`
}

func deviceRequest(ctx context.Context, path string, fields map[string]string, result any) (int, error) {
	body, _ := json.Marshal(fields)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, issuer+"/api/accounts/deviceauth/"+path, bytes.NewReader(body))
	if err != nil {
		return 0, errAnswer
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := authClient.Do(req)
	if err != nil {
		return 0, errors.New("无法连接 OpenAI 授权服务，请检查 Host 网络")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, fmt.Errorf("Codex 设备授权失败（HTTP %d），请检查 ChatGPT 安全设置中的设备码登录权限", res.StatusCode)
	}
	if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(result) != nil {
		return res.StatusCode, errAnswer
	}
	return res.StatusCode, nil
}

func LoginLegacy(ctx context.Context, show func(string, string)) (LegacyLogin, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	var device struct {
		ID       string      `json:"device_auth_id"`
		Code     string      `json:"user_code"`
		AltCode  string      `json:"usercode"`
		Interval json.Number `json:"interval"`
	}
	if _, err := deviceRequest(ctx, "usercode", map[string]string{"client_id": codex.ClientID}, &device); err != nil {
		return LegacyLogin{}, err
	}
	if device.Code == "" {
		device.Code = device.AltCode
	}
	if !codePattern.MatchString(device.Code) || device.ID == "" {
		return LegacyLogin{}, errAnswer
	}
	seconds, _ := device.Interval.Int64()
	if seconds < 1 {
		seconds = 5
	}
	show(issuer+"/codex/device", device.Code)
	poll := map[string]string{"device_auth_id": device.ID, "user_code": device.Code}
	for {
		select {
		case <-ctx.Done():
			return LegacyLogin{}, errors.New("设备码授权已取消或超时，请重新登录")
		case <-time.After(time.Duration(min(seconds, 900)) * time.Second):
		}
		var answer struct {
			Code     string `json:"authorization_code"`
			Verifier string `json:"code_verifier"`
		}
		status, err := deviceRequest(ctx, "token", poll, &answer)
		if status == http.StatusForbidden || status == http.StatusNotFound {
			continue // Codex returns these two statuses while waiting for consent.
		}
		if err != nil {
			return LegacyLogin{}, err
		}
		if answer.Code == "" || answer.Verifier == "" {
			return LegacyLogin{}, errAnswer
		}
		ctx = context.WithValue(ctx, oauth2.HTTPClient, authClient)
		tok, err := codex.Exchange(ctx, answer.Code, oauth2.VerifierOption(answer.Verifier))
		if err != nil {
			return LegacyLogin{}, errors.New("Codex 设备授权未完成，请重新登录")
		}
		return legacyTokens(tok, "")
	}
}

// Read routing metadata only from the fixed HTTPS token endpoint. The
// upstream authenticates the bearer; claims never authorize a Turngate user.
type tokenClaims struct {
	Account string `json:"chatgpt_account_id"`
	Auth    struct {
		Account string          `json:"chatgpt_account_id"`
		Plan    json.RawMessage `json:"chatgpt_plan_type"`
	} `json:"https://api.openai.com/auth"`
	Organizations []struct{ ID string } `json:"organizations"`
	Expires       int64                 `json:"exp"`
}

func claims(token string) tokenClaims {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return tokenClaims{}
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	var c tokenClaims
	if err != nil || json.Unmarshal(body, &c) != nil {
		return tokenClaims{}
	}
	return c
}

// CodexPlan reads optional billing metadata from the outbound credential.
// This never participates in authentication or selects an upstream.
func CodexPlan(access, account string) string {
	c := claims(access)
	if c.Expires != 0 && c.Expires <= time.Now().Unix() ||
		c.Auth.Account != "" && c.Account != "" && c.Auth.Account != c.Account ||
		account != "" && cmp.Or(c.Auth.Account, c.Account) != account {
		return ""
	}
	var plan string
	json.Unmarshal(c.Auth.Plan, &plan)
	return plan
}

func legacyTokens(tok *oauth2.Token, expected string) (LegacyLogin, error) {
	idToken, _ := tok.Extra("id_token").(string)
	id, access := claims(idToken), claims(tok.AccessToken)
	for _, value := range []string{id.Account, id.Auth.Account, access.Account, access.Auth.Account} {
		if expected != "" && value != "" && expected != value {
			return LegacyLogin{}, errors.New("Codex 返回的工作区与所选账号不一致")
		}
		expected = cmp.Or(expected, value)
	}
	// Some Legacy grants only identify the organization. Never let that
	// fallback override an explicit ChatGPT account or a pinned workspace.
	if expected == "" {
		if len(id.Organizations) > 0 {
			expected = id.Organizations[0].ID
		} else if len(access.Organizations) > 0 {
			expected = access.Organizations[0].ID
		}
	}
	if !account.MatchString(expected) || devicekey.Reserved(expected) || ValidateSecret(tok.AccessToken) != nil ||
		ValidateSecret(tok.RefreshToken) != nil || tok.AccessToken == tok.RefreshToken {
		return LegacyLogin{}, errAnswer
	}
	expires := access.Expires
	if !tok.Expiry.IsZero() && (expires == 0 || tok.Expiry.Unix() < expires) {
		expires = tok.Expiry.Unix()
	}
	if expires == 0 {
		expires = time.Now().Add(time.Hour).Unix()
	}
	if expires <= time.Now().Unix() {
		return LegacyLogin{}, errExpired
	}
	return LegacyLogin{tok.AccessToken, tok.RefreshToken, expected, expires}, nil
}
