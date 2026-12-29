package gateway

import (
	"errors"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ChangeHow/turngate/host/internal/accounts"
	"github.com/ChangeHow/turngate/host/internal/diagnostics"
)

// Only the local service manager signals a change. Join both a pending
// reload and any token rotation when the two listeners shut down.
func (g *gateway) WatchAccounts() func() {
	if g.env("GATEWAY_KEYCHAIN_SERVICE") == "" {
		return func() {}
	}
	changes := make(chan os.Signal, 1)
	signal.Notify(changes, syscall.SIGUSR2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range changes {
			start := time.Now()
			result := "applied"
			if err := g.Reload(); err != nil {
				result = "rejected"
			}
			diagnostics.Log.Printf("provider reload %s elapsed_ms=%d", result, time.Since(start).Milliseconds())
		}
	}()
	return func() {
		signal.Stop(changes)
		close(changes)
		<-done
		if source := g.active.Load().legacy; source != nil {
			source.Wait()
		}
	}
}

// Reload is called at managed startup and by the local signal handler.
// No HTTP request can change accounts. An invalid profile, missing grant
// or credential conflict leaves all previously published routes in use.
func (g *gateway) Reload() error {
	g.reload.Lock()
	defer g.reload.Unlock()
	defer g.reloads.Add(1)
	service := g.env("GATEWAY_KEYCHAIN_SERVICE")
	if service == "" {
		return errors.New("managed accounts not configured")
	}
	p, err := accounts.Read(service, accounts.Active)
	if err != nil || p == (accounts.Profile{}) {
		return errors.New("managed provider credentials unavailable")
	}
	old := g.active.Load()
	next := &routing{discovery: &modelDiscovery{refreshing: make(chan struct{}, 1)}, profile: p}
	var source codexToken
	if p.Legacy != "" {
		if old != nil && old.profile.Legacy == p.Legacy {
			if err := p.CheckLegacy(service); err != nil {
				return err
			}
			next.legacy = old.legacy
		} else {
			next.legacy, err = p.OpenLegacy(service, g.env)
			if err != nil {
				return err
			}
		}
		source = next.legacy.Token
	}
	next.models, err = g.configure(p.Env(g.env), source)
	if err != nil {
		return err
	}
	if old != nil && old.legacy != nil {
		if old.legacy == next.legacy {
			if err := old.legacy.Rebind(p); err != nil {
				return err
			}
		} else if err := old.legacy.Retire(); err != nil {
			return err
		}
	}
	if old != nil {
		next.keepCatalog(old)
	}
	g.active.Store(next)
	return nil
}

// Adding a provider must not temporarily withdraw another account's
// discovered models before the next Connector refresh. Never carry IDs
// across a change of credential, account, billing path or configured list.
func (r *routing) keepCatalog(old *routing) {
	last := old.discovery.latest.Load()
	if last == nil {
		return
	}
	a, b := old.profile, r.profile
	keep := map[string]bool{
		"glm":      a.GLM == b.GLM,
		"deepseek": a.DeepSeek == b.DeepSeek,
		"gpt": a.OpenAI == b.OpenAI && a.Codex == b.Codex && a.Legacy == b.Legacy &&
			a.AccountID == b.AccountID && a.GPTModels == b.GPTModels,
	}
	list := modelList{Data: []route{}}
	for _, m := range r.models {
		if !keep[m.Vendor] {
			list.Data = append(list.Data, m)
		}
	}
	for _, m := range last.Data {
		if keep[m.Vendor] {
			list.Data = append(list.Data, m)
		}
	}
	r.discovery.latest.Store(&list)
}
