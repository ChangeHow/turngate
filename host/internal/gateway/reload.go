package gateway

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/ChangeHow/turngate/host/internal/accounts"
)

func (g *gateway) Wait(ctx context.Context) error {
	// A canceled quota handler may return before a reader finishes entering
	// the shared token source. Join those readers before its final rotation.
	g.quotaReads.Wait()
	err := g.stats.drain(ctx)
	if source := g.active.Load().legacy; source != nil {
		return errors.Join(err, source.Wait(ctx))
	}
	return err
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
	next.configured, err = g.configure(p.Env(g.env), source)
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
	plans := maps.Clone(r.configured.plans)
	var stale []string
	for vendor, p := range plans {
		prev := old.configured.plans[vendor]
		if prev == nil || prev.provider != p.provider || prev.credential != p.credential || !slices.Equal(prev.models, p.models) {
			continue
		}
		if p.provider == "codex" && (r.profile.Legacy != old.profile.Legacy || r.profile.AccountID != old.profile.AccountID) {
			continue
		}
		plans[vendor] = p.withModels(last.plans[vendor].models)
		if slices.Contains(last.list.Stale, vendor) {
			stale = append(stale, vendor)
		}
	}
	if next, err := indexPlans(plans, stale); err == nil {
		r.discovery.latest.Store(next)
	}
}
