package accounts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zalando/go-keyring"
)

type authFixture func(*http.Request) (int, string)

func (f authFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	if req.URL.Scheme != "https" || req.URL.Host != "auth.openai.com" || req.Method != "POST" || req.Header.Get("Authorization") != "" {
		return nil, errors.New("unexpected issuer request")
	}
	status, body := f(req)
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func useIssuer(t *testing.T, f authFixture) {
	old := authClient.Transport
	authClient.Transport = f
	t.Cleanup(func() { authClient.Transport = old })
}

func TestLegacyDeviceGrant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var polls int
		shown := false
		useIssuer(t, func(r *http.Request) (int, string) {
			switch r.URL.Path {
			case "/api/accounts/deviceauth/usercode":
				var body map[string]string
				if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["client_id"] != codex.ClientID {
					t.Fatal("unexpected device request")
				}
				return 200, `{"device_auth_id":"private","user_code":"TEST-1234","interval":"5"}`
			case "/api/accounts/deviceauth/token":
				var body map[string]string
				if !shown || json.NewDecoder(r.Body).Decode(&body) != nil || body["device_auth_id"] != "private" || body["user_code"] != "TEST-1234" {
					t.Fatal("unexpected poll")
				}
				polls++
				if polls == 1 {
					return 403, `{}`
				}
				return 200, `{"authorization_code":"fixture-code","code_verifier":"fixture-verifier"}`
			case "/oauth/token":
				if r.ParseForm() != nil || r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("client_id") != codex.ClientID ||
					r.Form.Get("redirect_uri") != issuer+"/deviceauth/callback" || r.Form.Get("code_verifier") != "fixture-verifier" || r.Form.Get("code") != "fixture-code" {
					t.Fatal("unexpected Legacy exchange")
				}
				payload := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"workspace"}}`))
				return 200, `{"id_token":"x.` + payload + `.x","access_token":"fixture-access","refresh_token":"fixture-refresh","expires_in":3600}`
			}
			t.Fatal("unexpected endpoint")
			return 0, ""
		})
		start := time.Now()
		l, err := LoginLegacy(t.Context(), func(url, code string) {
			shown = !shown && url == issuer+"/codex/device" && code == "TEST-1234"
		})
		if err != nil || time.Since(start) != 10*time.Second || l.AccountID != "workspace" || l.Expires != time.Now().Unix()+3600 {
			t.Fatal("failed to complete headless login")
		}
	})
}

func TestLegacyDoesNotExposeIssuerErrors(t *testing.T) {
	useIssuer(t, func(*http.Request) (int, string) { return 401, "upstream-private" })
	_, err := LoginLegacy(t.Context(), func(string, string) { t.Fatal("displayed a code after rejection") })
	if err == nil || strings.Contains(err.Error(), "upstream-private") {
		t.Fatal("expected sanitized login failure")
	}
}

func TestLegacyRotationAndStaging(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	const service = "test-turngate"
	old := LegacyLogin{"fixture-access", "fixture-refresh", "workspace", time.Now().Unix()}
	p := Profile{GLM: "fixture-glm-key", GPTModels: "gpt-test"}
	if p.SelectLegacy(old) != nil || p.StoreLegacy(service, old) != nil || Write(service, Active, p) != nil {
		t.Fatal("cannot stage login")
	}
	pending := p
	pending.DeepSeek = "fixture-deepseek"
	if Write(service, Pending, pending) != nil {
		t.Fatal("cannot stage another provider")
	}
	var calls atomic.Int32
	useIssuer(t, func(r *http.Request) (int, string) {
		calls.Add(1)
		if r.URL.Path != "/oauth/token" || r.ParseForm() != nil || r.Form.Get("grant_type") != "refresh_token" ||
			r.Form.Get("refresh_token") != old.Refresh || r.Form.Get("client_id") != codex.ClientID {
			t.Error("unexpected refresh request")
		}
		return 200, `{"access_token":"renewed-access","refresh_token":"renewed-refresh","expires_in":3600}`
	})
	env := func(string) string { return "" }
	source, err := p.OpenLegacy(service, env)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if access, err := source.Token(t.Context()); err != nil || access != "renewed-access" {
				t.Error("failed to share refresh")
			}
		})
	}
	wg.Wait()
	if err := source.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	conflict := pending
	conflict.DeepSeek = "renewed-refresh"
	if source.Rebind(conflict) == nil || source.Rebind(pending) != nil {
		t.Fatal("failed to validate the new profile against the latest grant")
	}
	if access, err := source.Token(t.Context()); err != nil || access != "renewed-access" || calls.Load() != 1 {
		t.Fatal("adding another vendor lost the current grant")
	}
	if err := (Profile{Legacy: p.Legacy, AccountID: p.AccountID, GPTModels: p.GPTModels, GLM: "renewed-refresh"}).CheckLegacy(service); err == nil {
		t.Fatal("allowed a rotated token as another provider key")
	}
	if Write(service, Active, Profile{}) != nil || p.DiscardUnused(service) != nil {
		t.Fatal("clearing the old profile failed")
	}
	next, err := Read(service, Pending)
	if err != nil || next != pending {
		t.Fatal("lost staged changes")
	}
	restarted, err := next.OpenLegacy(service, env)
	if err != nil {
		t.Fatal(err)
	}
	if access, err := restarted.Token(context.Background()); err != nil || access != "renewed-access" || calls.Load() != 1 {
		t.Fatal("staged changes restored stale tokens")
	}
	if Write(service, Pending, Profile{}) != nil || next.DiscardUnused(service) != nil {
		t.Fatal("cannot retire superseded grant")
	}
	if _, err := keyring.Get(service, p.Legacy); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatal("retired credential retained")
	}
}

func TestRetireLegacyDuringRefresh(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	const service = "retire-test"
	login := LegacyLogin{"previous-access", "previous-refresh", "workspace", time.Now().Unix()}
	p := Profile{GPTModels: "gpt-test"}
	if p.SelectLegacy(login) != nil || p.StoreLegacy(service, login) != nil {
		t.Fatal("cannot store the original grant")
	}
	source, err := p.OpenLegacy(service, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	useIssuer(t, func(r *http.Request) (int, string) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
			return 503, `{}`
		}
		return 200, `{"access_token":"renewed-access","refresh_token":"renewed-refresh","expires_in":3600}`
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiter := make(chan error, 1)
	go func() { _, err := source.Token(ctx); waiter <- err }()
	select {
	case <-started:
	case <-waiter:
		t.Fatal("expected a refresh before switching accounts")
	}
	cancel()
	if !errors.Is(<-waiter, context.Canceled) {
		t.Fatal("the cancelled caller stayed attached to the rotation")
	}
	pause, resume := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer resume()
	if !errors.Is(source.Wait(pause), context.DeadlineExceeded) {
		t.Fatal("a stalled rotation allowed handoff or blocked the old Host")
	}
	done := make(chan error, 1)
	go func() { done <- source.Retire() }()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if rotated, err := p.readLegacy(service); err != nil || rotated.Refresh != "renewed-refresh" {
		t.Fatal("the outstanding rotation was lost before rollback was possible")
	}
	if p.DiscardUnused(service) != nil {
		t.Fatal("failed to delete the superseded grant")
	}
	if err := source.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	if access, err := source.Token(t.Context()); access != "" || err == nil || source.Rebind(p) == nil {
		t.Fatal("a late request reused the superseded grant")
	}
	if _, err := keyring.Get(service, p.Legacy); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatal("a late request recreated the retired Keychain item")
	}
}

func TestRetireLegacyWithUnsavedRotation(t *testing.T) {
	keyring.MockInit()
	t.Cleanup(keyring.MockRestore)
	const service = "rotation-write-failure"
	login := LegacyLogin{"original-access", "original-refresh", "workspace", time.Now().Unix()}
	p := Profile{GPTModels: "gpt-test"}
	if p.SelectLegacy(login) != nil || p.StoreLegacy(service, login) != nil {
		t.Fatal("cannot store the original grant")
	}
	source, err := p.OpenLegacy(service, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	var rotations atomic.Int32
	useIssuer(t, func(*http.Request) (int, string) {
		rotations.Add(1)
		return 200, `{"access_token":"replacement-access","refresh_token":"replacement-refresh","expires_in":3600}`
	})
	keyring.MockInitWithError(errors.New("locked"))
	if access, err := source.Token(t.Context()); access != "" || err == nil {
		t.Fatal("used an unsaved grant")
	}
	if source.Retire() == nil {
		t.Fatal("retired an unsaved grant")
	}
	if source.Wait(t.Context()) == nil {
		t.Fatal("allowed a successor to start with an unsaved grant")
	}
	keyring.MockInit()
	if source.Wait(t.Context()) != nil {
		t.Fatal("did not finish the pending write before handoff")
	}
	if saved, err := p.readLegacy(service); err != nil || saved.Refresh != "replacement-refresh" {
		t.Fatal("did not persist the rotated token after recovery")
	}
	if access, err := source.Token(t.Context()); access != "replacement-access" || err != nil || rotations.Load() != 1 {
		t.Fatal("switching accounts lost an unsaved rotation needed for rollback")
	}
}
