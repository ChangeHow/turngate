package server

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestHostAcceptsOnlyExplicitLoopbackIPs(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:9173", "[::1]:9173", "127.0.0.1:0"} {
		if !loopback(addr) {
			t.Fatalf("refused loopback address %q", addr)
		}
	}
	for _, addr := range []string{":9173", "0.0.0.0:9173", "[::]:9173", "localhost:9173", "192.0.2.1:9173", "127.0.0.1"} {
		if loopback(addr) {
			t.Fatalf("accepted non-loopback or malformed address %q", addr)
		}
	}
}

func TestRejectInvalidRelayConfigurationBeforeServing(t *testing.T) {
	const key = "synthetic-control-credential-0123456789"
	missing := filepath.Join(t.TempDir(), "missing.pem")
	for _, tc := range []struct{ addr, key, ca, field string }{
		{"relay.test", key, "", "RELAY_HOST"},
		{"relay.test:0", key, "", "RELAY_HOST"},
		{"relay.test:65536", key, "", "RELAY_HOST"},
		{"relay.test:9174", "short", "", "RELAY_KEY"},
		{"relay.test:9174", key, missing, "RELAY_CA"},
		{"relay.test:9174", key, "", "GATEWAY_CERT"},
	} {
		env := map[string]string{"RELAY_HOST": tc.addr, "RELAY_KEY": tc.key, "RELAY_CA": tc.ca}
		link, err := loadLink(func(name string) string { return env[name] })
		if link != nil || err == nil || !strings.Contains(err.Error(), tc.field) ||
			strings.Contains(err.Error(), tc.key) || strings.Contains(err.Error(), missing) {
			t.Fatalf("expected sanitized %s error", tc.field)
		}
	}
}
