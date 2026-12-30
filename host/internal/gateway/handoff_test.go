package gateway

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ChangeHow/turngate/host/internal/accounts"
)

func TestHandoffReopensGrantAndBindsDiscoveredRoutes(t *testing.T) {
	const service = "handoff"
	p := accounts.Profile{DeepSeek: "fixture-deepseek"}
	g := managedCatalogHost(t, service, p)
	login := accounts.LegacyLogin{
		Access: "fixture-before", Refresh: "fixture-refresh", AccountID: "fixture-workspace",
		Expires: time.Now().Add(time.Hour).Unix(),
	}
	p.GPTModels = "gpt-5.6-luna"
	if p.SelectLegacy(login) != nil || p.StoreLegacy(service, login) != nil ||
		accounts.Write(service, accounts.Active, p) != nil || g.Reload() != nil {
		t.Fatal("could not activate test grant")
	}
	next, err := New(g.env)
	if err != nil {
		t.Fatal(err)
	}
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		body := `{"data":[]}`
		if r.URL.Host == "chatgpt.com" {
			body = `{"models":[{"slug":"gpt-6.3-astra","visibility":"list","context_window":272000}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}
	})
	if err := g.Warm(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Simulate the serving generation's final grant write after preflight.
	login.Access, login.Refresh = "rotated-access", "rotated-refresh"
	if p.StoreLegacy(service, login) != nil {
		t.Fatal("could not rotate test grant")
	}
	state, err := g.Checkpoint()
	if err != nil || bytes.Contains(state, []byte("fixture-")) || bytes.Contains(state, []byte("rotated-")) {
		t.Fatal("failed to produce a credential-free handoff")
	}
	if err := next.Adopt(state); err != nil {
		t.Fatal(err)
	}
	next.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+login.Access {
			t.Error("successor lost the warm catalog or used the preflight grant")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}
	})
	w := callGateway(next, "/v1/responses", benchKey, `{"model":"gpt-6.3-astra","stream":true}`)
	if w.Code != 200 || w.Body.String() != response {
		t.Fatal("discovered model unavailable after rotation")
	}
	if err := next.Adopt(state); err == nil {
		t.Fatal("accepted a checkpoint older than the durable ledger")
	}
	state, err = next.Checkpoint()
	p.DeepSeek = "changed-deepseek"
	if err != nil || accounts.Write(service, accounts.Active, p) != nil || next.Adopt(state) == nil {
		t.Fatal("accepted a different account with identical initial models")
	}
}
