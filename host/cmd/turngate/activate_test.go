package main

import (
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChangeHow/turngate/host/internal/accounts"
	"github.com/ChangeHow/turngate/host/internal/gateway"
	"github.com/zalando/go-keyring"
)

func TestHotApply(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockRestore()
	const service = "test.turngate"
	const key = "fixture-device-key-longer-than-32-bytes"
	old := accounts.Profile{GLM: "first-glm-account"}
	if err := accounts.Write(service, accounts.Active, old); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"GATEWAY_KEYCHAIN_SERVICE": service, "GATEWAY_KEYS": key, "USAGE_FILE": filepath.Join(t.TempDir(), "ledger")}
	g, err := gateway.New(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g)
	defer srv.Close()
	i := installation{Label: service, Port: srv.Listener.Addr().(*net.TCPAddr).Port}
	check := func(p accounts.Profile) {
		t.Helper()
		if got, err := accounts.Read(service, accounts.Active); err != nil || got != p || !i.receipt(key).matches(p) {
			t.Fatal("profile and live receipt diverged")
		}
	}
	check(old)
	pid := os.Getpid()
	next := accounts.Profile{GLM: "second-glm-account", Revision: strings.Repeat("a", 32)}
	if err := i.hotApply(key, pid+1, old, next, func() error {
		t.Fatal("sent the reload signal to a launcher instead of the Host")
		return nil
	}); err == nil {
		t.Fatal("accepted a LaunchAgent that does not own the Host listener")
	}
	check(old)
	if err := i.hotApply(key, pid, old, next, g.Reload); err != nil {
		t.Fatal(err)
	}
	check(next)
	if i.receipt(key).matches(old) {
		t.Fatal("same model list acknowledged a different account")
	}
	blocked := accounts.Profile{GLM: key, Revision: strings.Repeat("b", 32)}
	if err := i.hotApply(key, pid, next, blocked, func() error {
		if g.Reload() == nil {
			t.Fatal("loaded a device key as a vendor credential")
		}
		return nil // Signal delivered, but the Host rejected the profile.
	}); err == nil {
		t.Fatal("missing rejection")
	}
	check(next)
	if err := i.hotApply(key, pid, old, next, func() error { t.Fatal("notified with a stale profile"); return nil }); err == nil {
		t.Fatal("stale client changed the running account")
	}
	check(next)
	// A lost launchctl result can leave a successfully switched service
	// behind. Verify the running revision even if the signal command failed.
	for _, delivered := range []bool{false, true} {
		notified := 0
		if err := i.hotApply(key, pid, next, old, func() error {
			notified++
			if delivered {
				if err := g.Reload(); err != nil {
					t.Fatal(err)
				}
			}
			if !delivered || notified == 1 {
				return errors.New("notification failed")
			}
			return nil
		}); err == nil {
			t.Fatal("missing signal error")
		}
		check(next)
	}
	// A mismatched receipt after publication must trigger a verified rollback.
	change := accounts.Profile{GLM: "third-glm-account", DeepSeek: "new-deepseek-account", Revision: strings.Repeat("c", 32)}
	notified := 0
	if err := i.hotApply(key, pid, next, change, func() error {
		notified++
		if notified == 1 {
			mismatch := change
			mismatch.DeepSeek = ""
			if err := accounts.Write(service, accounts.Active, mismatch); err != nil {
				t.Fatal(err)
			}
		}
		return g.Reload()
	}); err == nil || notified != 2 {
		t.Fatal("missing rollback after an incorrect inventory")
	}
	check(next)
}
