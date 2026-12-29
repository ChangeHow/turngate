package gateway

import (
	"bytes"
	"cmp"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/ChangeHow/turngate/host/internal/accounts"
)

// Keep the vendor SKU distinct from the requested model's service tier.
// Never treat a Codex login alone as proof of a particular subscription.
func codexPlan(raw string) string {
	raw = strings.ToLower(raw)
	switch raw {
	case "free", "go", "plus", "prolite", "pro", "promax", "team", "business", "enterprise", "edu":
		return raw
	}
	return "unknown"
}

type codexSnapshot struct {
	Observed time.Time `json:"observed"`
	Plan     string    `json:"plan"`
	Windows  []window  `json:"windows"`
}

// Reuse successful, account-checked quota reads. An old on-disk snapshot is
// for display only: it cannot identify the login after restart or hot reload.
func (g *gateway) rememberCodex(current *routing, observed time.Time, windows []window) {
	q := &codexSnapshot{observed, windows[0].plan, windows}
	g.stats.Lock()
	defer g.stats.Unlock()
	if g.active.Load() != current {
		return
	}
	if prev := current.quota.Load(); prev != nil && prev.Observed.After(q.Observed) {
		return
	}
	current.quota.Store(q)
	dir, err := detailDir(g.stats.path, true)
	if err != nil || saveJSON(filepath.Join(dir, "codex.json"), q) != nil {
		g.events.add("quota_snapshot_failed", "gpt", 0, 0)
	}
}

// Evidence belongs to one dispatch. Only its classified key goes into the
// ledger; diagnostics can also explain which signal won a disagreement.
type billing struct {
	usageKey
	source   string
	conflict bool
}

func (r *routing) billingFor(m route, tier string, req *http.Request) billing {
	b := billing{usageKey: usageKey{
		Vendor: m.Vendor, Provider: cmp.Or(m.adapter.provider, m.Vendor), Model: m.ID, Tier: tier,
	}}
	if b.Provider != "codex" {
		return b
	}
	access, _ := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	b.Plan = codexPlan(accounts.CodexPlan(access, req.Header.Get("ChatGPT-Account-ID")))
	b.source = "credential"
	if b.Plan == "unknown" {
		b.source = "unknown"
	}
	// Only a recent observation from this routing generation can override
	// the plan in a still-valid token issued before a subscription change.
	if q := r.quota.Load(); q != nil && q.Plan != "unknown" && time.Since(q.Observed) < 5*time.Minute {
		b.reportedPlan(q.Plan, "quota")
	}
	return b
}

func (b *billing) reportedPlan(value, source string) {
	if b.Provider != "codex" || value == "" {
		return
	}
	plan := codexPlan(value)
	if b.Plan != "unknown" && plan != "unknown" && b.Plan != plan {
		b.conflict = true
	}
	b.Plan, b.source = plan, source
}

func (b *billing) observer(observe observeUsage) observeUsage {
	if b.Provider != "codex" {
		return observe
	}
	return func(data []byte, name string, c *counts) responseState {
		// The subscription reported on this stream is more specific than
		// a previous quota observation. Never read plan fields on deltas.
		if name == "codex.rate_limits" || bytes.Contains(data, []byte(`"codex.rate_limits"`)) {
			var e struct {
				Type string `json:"type"`
				Plan string `json:"plan_type"`
			}
			if json.Unmarshal(data, &e) == nil && cmp.Or(e.Type, name) == "codex.rate_limits" {
				b.reportedPlan(e.Plan, "event")
			}
		}
		return observe(data, name, c)
	}
}

func requestedTier(obj map[string]json.RawMessage) string {
	raw, ok := obj["service_tier"]
	if !ok {
		return "standard"
	}
	var tier string
	if json.Unmarshal(raw, &tier) == nil {
		switch tier {
		case "priority":
			return "fast"
		case "ultrafast":
			return "ultrafast"
		case "", "default", "auto":
			return "standard"
		}
	}
	return "other"
}

func (k usageKey) valid() bool {
	if !modelID.MatchString(k.Model) || !modelID.MatchString(k.Vendor) || k.Vendor != "gpt" && k.Tier != "standard" {
		return false
	}
	switch k.Tier {
	case "standard", "fast", "ultrafast", "other":
	default:
		return false
	}
	if k.Provider == "codex" {
		return k.Vendor == "gpt" && k.Plan == codexPlan(k.Plan)
	}
	if k.Plan != "" {
		return false
	}
	switch k.Vendor {
	case "gpt":
		return k.Provider == "openai-api"
	case "glm":
		return k.Provider == "glm-coding" || k.Provider == "glm-api"
	default:
		return k.Provider == k.Vendor
	}
}
