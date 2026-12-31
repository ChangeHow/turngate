package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"time"
)

// Only the serving generation may refresh a grant. Use its bounded discovery
// before draining, while existing model requests can still make progress.
func (g *gateway) Warm(ctx context.Context) error {
	r := g.active.Load()
	if r.discovery != nil {
		_, current := g.discover(ctx, r)
		if len(current.list.Data) == 0 || len(current.list.Stale) != 0 {
			return errors.New("catalog not ready")
		}
	}
	return ctx.Err()
}

// The private, in-memory handoff contains no plan adapters, grants or request
// data. Bind the catalog to exactly the same account and initial routes.
type handoff struct {
	Config  [32]byte
	Totals  [32]byte
	Reloads uint64
	Catalog *modelList
	Next    time.Time
	Quota   *codexSnapshot
	// Resolved identifiers are exchanged only over the private worker socket.
	// Do not include tool arguments, per-call state, or raw labels on disk.
	SkillLabels []string `json:",omitempty"`
}

func digest(v any) [32]byte {
	data, _ := json.Marshal(v)
	return sha256.Sum256(data)
}

func (r *routing) configDigest() [32]byte {
	return digest([]any{r.profile, r.configured.list.Data})
}

// Checkpoint runs behind the admission barrier. Wait drains the last queued
// usage writes before any replacement can dispatch.
func (g *gateway) Checkpoint() (json.RawMessage, error) {
	// Grant rotation may outlive a canceled request by many seconds. Keep
	// serving on the old generation if it is still busy saving the grant.
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	if err := g.Wait(ctx); err != nil {
		return nil, err
	}
	if g.stats.unsaved {
		return nil, errors.New("usage not saved")
	}
	r := g.active.Load()
	g.stats.Lock()
	h := handoff{Config: r.configDigest(), Totals: digest(g.stats.days), Reloads: g.reloads.Load(),
		Quota: r.quota.Load(), SkillLabels: slices.Sorted(maps.Values(g.stats.skillLabels))}
	g.stats.Unlock()
	if d := r.discovery; d != nil && d.latest.Load() != nil {
		h.Catalog, h.Next = &d.latest.Load().list, d.next
	}
	return json.Marshal(h)
}

// The preflight process may have read the ledger and Keychain before the old
// generation finished. Reopen both; never use a preflight copy for writes.
func (g *gateway) Adopt(data json.RawMessage) error {
	var h handoff
	if json.Unmarshal(data, &h) != nil {
		return errors.New("invalid handoff")
	}
	if len(h.SkillLabels) > maxSkillLabels {
		return errors.New("invalid skill labels")
	}
	for _, label := range h.SkillLabels {
		if !skillID.MatchString(label) {
			return errors.New("invalid skill label")
		}
	}
	fresh, err := New(g.env)
	if err != nil || digest(fresh.stats.days) != h.Totals {
		return errors.New("usage changed")
	}
	r := fresh.active.Load()
	if r.configDigest() != h.Config || (r.discovery == nil) != (h.Catalog == nil) {
		return errors.New("account or models changed")
	}
	if h.Catalog != nil {
		plans := make(map[string]*plan)
		for name, p := range r.configured.plans {
			plans[name] = p.withModels(nil)
		}
		for _, m := range h.Catalog.Data {
			p := plans[m.Vendor]
			if p == nil || p.protocol != m.Path || !p.accepts(m.ID) {
				return errors.New("incompatible route")
			}
			p.models = append(p.models, m.model)
		}
		catalog, err := indexPlans(plans, h.Catalog.Stale)
		if err != nil {
			return err
		}
		r.discovery.latest.Store(catalog)
		r.discovery.next = h.Next
	}
	r.quota.Store(h.Quota)
	if len(h.SkillLabels) > 0 {
		fresh.stats.skillLabels = make(map[[32]byte]string, len(h.SkillLabels))
		for _, label := range h.SkillLabels {
			fresh.stats.skillLabels[sha256.Sum256([]byte(label))] = label
		}
	}
	g.active.Store(r)
	g.pid, g.stats = os.Getppid(), fresh.stats
	g.stats.writer.events = &g.events
	g.reloads.Store(h.Reloads)
	return nil
}
