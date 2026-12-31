package gateway

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChangeHow/turngate/host/internal/devicekey"
)

type endOfUpload func()

func (finish endOfUpload) Read([]byte) (int, error) {
	finish()
	return 0, io.EOF
}

func TestDeviceRevocationAndDiagnostics(t *testing.T) {
	dir := devicekey.Dir(t.TempDir())
	if err := os.Chmod(string(dir), 0700); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"GATEWAY_KEY_DIR": string(dir), "USAGE_FILE": filepath.Join(t.TempDir(), "usage.json"),
		"DEEPSEEK_API_KEY": "private-upstream-key", "DEEPSEEK_MODELS": "fixture",
	}
	load := func(k string) string { return env[k] }
	g, err := New(load)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(label string) string {
		token, err := dir.Issue(label)
		if err != nil || !devicekey.Managed(token) {
			t.Fatal("could not issue device key")
		}
		return token
	}
	first := issue("Office laptop")
	devices, err := dir.List()
	if err != nil || len(devices) != 1 || devices[0].Label != "Office laptop" {
		t.Fatal("expected one named device")
	}
	id := devices[0].ID()
	path := filepath.Join(string(dir), id+".json")
	if data, err := os.ReadFile(path); err != nil || bytes.Contains(data, []byte(first)) {
		t.Fatal("missing record or bearer token on disk")
	}
	for _, field := range []string{"GATEWAY_KEYS", "RELAY_KEY", "DEEPSEEK_API_KEY"} {
		old := env[field]
		env[field] = first
		if _, err := New(load); err == nil || strings.Contains(err.Error(), first) {
			t.Fatal("accepted a second key source or reused a device credential")
		}
		env[field] = old
	}
	other := issue("Other")
	health := func(token string, status int) {
		t.Helper()
		if code := callGateway(g, "/health", token, "").Code; code != status {
			t.Fatalf("health: got %d, want %d", code, status)
		}
	}
	health(first, 200)
	health(devices[0].Digest, 401)
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	health(first, 401)
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := dir.Revoke("../" + id); err == nil {
		t.Fatal("accepted invalid revocation ID")
	}
	health(first, 200)
	calls := 0
	g.client.Transport = fixtureHTTP(func(r *http.Request) *http.Response {
		calls++
		return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader("private-vendor-error"))}
	})
	const pathModel = "/v1/chat/completions"
	const body = `{"model":"fixture","messages":[{"content":"private-prompt"}]}`
	// The upload passed the first authorization. Revoke before the last
	// read returns and ensure the request never reaches the vendor or ledger.
	upload := io.MultiReader(strings.NewReader(body), endOfUpload(func() {
		if err := dir.Revoke(id); err != nil {
			t.Fatal(err)
		}
	}))
	req := httptest.NewRequest("POST", pathModel, upload)
	req.Header.Set("Authorization", "Bearer "+first)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, req)
	if w.Code != 401 || calls != 0 || len(g.stats.days) != 0 {
		t.Fatal("revoked upload was accepted or counted")
	}
	health(first, 401)
	health(other, 200)
	if callGateway(g, pathModel, first, body).Code != 401 {
		t.Fatal("revoked key could submit a model request")
	}
	for range 2 {
		if callGateway(g, pathModel, other, body).Code != 429 {
			t.Fatal("expected vendor rejection")
		}
	}
	if calls != 2 {
		t.Fatal("unexpected upstream calls")
	}
	var out bytes.Buffer
	logger := log.New(&out, "", 0)
	g.events.flush(logger)
	text := out.String()
	if !strings.Contains(text, "event=upstream_rejected vendor=deepseek status=429 count=2 avg_ms=") ||
		!strings.Contains(text, "event=unauthorized vendor=- status=401 count=5 ") {
		t.Fatal("missing aggregate diagnostic counts")
	}
	for _, secret := range []string{first, other, id, "Office laptop", "private-", "fixture"} {
		if strings.Contains(text, secret) {
			t.Fatal("private data in diagnostics")
		}
	}
	out.Reset()
	g.events.flush(logger)
	if out.Len() != 0 {
		t.Fatal("diagnostics repeated a window")
	}
	remaining, err := dir.List()
	if err != nil || len(remaining) != 1 || dir.Revoke(remaining[0].ID()) != nil {
		t.Fatal("could not revoke the last key")
	}
	health(other, 401)
	if err := g.Wait(t.Context()); err != nil {
		t.Fatal(err)
	}
	g, err = New(load)
	if err != nil {
		t.Fatal(err)
	}
	health(first, 401)
	health(other, 401)
}
