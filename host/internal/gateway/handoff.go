package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"time"
)

// Only the serving generation may refresh a grant. Use its bounded discovery
// before draining, while existing model requests can still make progress.
func (g *gateway) Warm(ctx context.Context) error {
	r := g.active.Load()
	if r.discovery != nil {
		_, list := g.discover(ctx, r)
		if len(list.Data) == 0 || len(list.Stale) != 0 {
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
}

func digest(v any) [32]byte {
	data, _ := json.Marshal(v)
	return sha256.Sum256(data)
}

func (r *routing) configDigest() [32]byte {
	return digest([]any{r.profile, r.models})
}

// Checkpoint runs behind the admission barrier, after all request defers
// (including the last usage write) and before any replacement can dispatch.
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
	h := handoff{Config: r.configDigest(), Totals: digest(g.stats.days), Reloads: g.reloads.Load(), Quota: r.quota.Load()}
	if d := r.discovery; d != nil {
		h.Catalog, h.Next = d.latest.Load(), d.next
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
	fresh, err := New(g.env)
	if err != nil || digest(fresh.stats.days) != h.Totals {
		return errors.New("usage changed")
	}
	r := fresh.active.Load()
	if r.configDigest() != h.Config || (r.discovery == nil) != (h.Catalog == nil) {
		return errors.New("account or models changed")
	}
	if h.Catalog != nil {
		for i := range h.Catalog.Data {
			m := &h.Catalog.Data[i]
			for _, initial := range r.models {
				if m.Vendor == initial.Vendor && m.Path == initial.Path {
					m.adapter = initial.adapter
					break
				}
			}
			if m.adapter.endpoint == "" || !modelID.MatchString(m.ID) {
				return errors.New("incompatible route")
			}
		}
		r.discovery.latest.Store(h.Catalog)
		r.discovery.next = h.Next
	}
	r.quota.Store(h.Quota)
	g.active.Store(r)
	g.pid, g.stats = os.Getppid(), fresh.stats
	g.reloads.Store(h.Reloads)
	return nil
}
