package gateway

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

type modelList struct {
	Data     []route  `json:"data"`
	Stale    []string `json:"stale,omitempty"`
	Revision *string  `json:"revision,omitempty"`
	Reloads  uint64   `json:"reloads,omitempty"`
	PID      int      `json:"pid,omitempty"`
}

type modelDiscovery struct {
	refreshing chan struct{}
	next       time.Time
	latest     atomic.Pointer[inventory]
}

func (r *routing) snapshot() *inventory {
	if r.discovery != nil {
		if current := r.discovery.latest.Load(); current != nil {
			return current
		}
	}
	return r.configured
}

func (c *inventory) find(path, id string) *plan {
	if p := c.byID[id]; p != nil && path == "/v1"+p.protocol {
		return p
	}
	return nil
}

func (c *inventory) candidate(path, id string) string {
	for name, p := range c.plans {
		if path == "/v1"+p.protocol && p.accepts != nil && p.accepts(id) {
			return name
		}
	}
	return ""
}

// A device can submit a cached picker choice before its first GET /models.
// Only a managed miss joins discovery; never retry a model submission.
func (g *gateway) resolve(ctx context.Context, path, id string) (*routing, *plan, int) {
	current := g.active.Load()
	if p := current.snapshot().find(path, id); p != nil {
		return current, p, http.StatusOK
	}
	if current.discovery == nil || !modelID.MatchString(id) {
		return nil, nil, http.StatusNotFound
	}
	if current.configured.candidate(path, id) == "" {
		return nil, nil, http.StatusNotFound
	}
	current, catalog := g.discover(ctx, current)
	if p := catalog.find(path, id); p != nil {
		return current, p, http.StatusOK
	}
	if slices.Contains(catalog.list.Stale, current.configured.candidate(path, id)) {
		return nil, nil, http.StatusServiceUnavailable
	}
	return nil, nil, http.StatusNotFound
}

// An account can change while a vendor is still answering. Never send a
// superseded generation to a picker that will cache it for another minute.
func (g *gateway) discover(parent context.Context, current *routing) (*routing, *inventory) {
	deadline := time.Now().Add(5 * time.Second)
	for parent.Err() == nil && time.Now().Before(deadline) {
		list := g.refreshCatalog(parent, current, deadline)
		next := g.active.Load()
		if next == current {
			return current, list
		}
		current = next
	}
	return current, current.unavailable()
}

// A waiter can exhaust its deadline before it sees any discovery result
// for the current account. Its fallback cannot confirm a missing model.
func (r *routing) unavailable() *inventory {
	c := *r.snapshot()
	c.list.Stale = slices.Sorted(maps.Keys(c.plans))
	return &c
}

// Coalesce simultaneous workspace reads without holding up generation or
// quota requests. Only a complete, immutable snapshot reaches the router.
func (g *gateway) refreshCatalog(parent context.Context, current *routing, deadline time.Time) *inventory {
	d := current.discovery
	ctx, cancel := context.WithDeadline(parent, deadline)
	defer cancel()
	// A workspace joining a lookup after an account switch can have a
	// shorter deadline than the workspace that started it.
	select {
	case d.refreshing <- struct{}{}:
		defer func() { <-d.refreshing }()
	case <-ctx.Done():
		return current.unavailable()
	}
	if ctx.Err() != nil {
		return current.unavailable()
	}
	if g.active.Load() != current || time.Now().Before(d.next) {
		return current.snapshot()
	}
	plans := maps.Clone(current.snapshot().plans)
	type result struct {
		vendor string
		models []model
	}
	results := make(chan result, len(plans))
	for vendor, p := range plans {
		go func() {
			start := time.Now()
			models := p.fetchModels(ctx, g.client)
			event := "catalog_ok"
			if models == nil {
				event = "catalog_unavailable"
			}
			g.events.add(event, vendor, 0, time.Since(start))
			results <- result{vendor, models}
		}()
	}
	var stale []string
	for range plans {
		res := <-results
		if res.models == nil {
			stale = append(stale, res.vendor)
			continue
		}
		plans[res.vendor] = plans[res.vendor].withModels(res.models)
	}
	next, err := indexPlans(plans, stale)
	if err != nil {
		next = current.unavailable()
	}
	if parent.Err() == nil && g.active.Load() == current {
		d.latest.Store(next)
		d.next = time.Now().Add(30 * time.Second)
	}
	return next
}

// The API catalog includes speech, image, realtime and other non-Responses
// models. Codex has its own picker visibility and a separate billing path.
var (
	responsesFamily = regexp.MustCompile(`^(gpt-(4o|4\.|[5-9]|[1-9][0-9])|o[1-9])`)
	otherAPI        = regexp.MustCompile(`-(audio|realtime|transcribe|tts|search|image)(-|$)`)
	deepSeekID      = regexp.MustCompile(`^deepseek-[a-zA-Z0-9][a-zA-Z0-9._-]{0,118}$`)
	glmID           = regexp.MustCompile(`^glm-[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
)

// Login only needs the IDs. Limits are refreshed with the account catalog.
func (p plan) modelIDs(ctx context.Context, client *http.Client) []string {
	models := p.fetchModels(ctx, client)
	if models == nil {
		return nil
	}
	ids := make([]string, len(models))
	for i, m := range models {
		ids[i] = m.ID
	}
	return ids
}

// A nil result means the catalog could not be read. An explicit empty
// catalog withdraws the vendor's routes. Never copy upstream model settings.
func (p plan) fetchModels(ctx context.Context, client *http.Client) []model {
	if p.modelURL == "" || p.accepts == nil {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.modelURL, nil)
	if err != nil {
		return nil
	}
	if p.authorize != nil {
		if p.authorize(req) != nil {
			return nil
		}
	} else {
		req.Header.Set("Authorization", "Bearer "+p.credential)
	}
	res, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil
	}
	const limit = 4 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	var catalog struct {
		Models []struct {
			Slug, Visibility string
			ContextWindow    json.RawMessage `json:"context_window"`
		}
		Data []struct {
			ID     string
			Output []string `json:"output_modalities"`
		}
	}
	if err != nil || len(body) > limit || json.Unmarshal(body, &catalog) != nil {
		return nil
	}
	models := []model{}
	seen := map[string]bool{}
	key := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	add := func(id string, inputLimit int) {
		if !modelID.MatchString(id) || seen[id] || strings.Contains(id, key) || strings.Contains(id, "sk-turngate-") {
			return
		}
		if !p.accepts(id) || p.provider == "openai-api" && (!responsesFamily.MatchString(id) || otherAPI.MatchString(id)) {
			return
		}
		seen[id] = true
		models = append(models, model{ID: id, InputLimit: inputLimit})
	}
	if p.provider == "codex" {
		if catalog.Models == nil {
			return nil
		}
		for _, m := range catalog.Models {
			if m.Visibility == "list" {
				// Use the normal Codex input budget, not the opt-in extended window.
				var input int32
				if json.Unmarshal(m.ContextWindow, &input) != nil || input < 0 {
					input = 0
				}
				add(m.Slug, int(input))
			}
		}
	} else {
		if catalog.Data == nil {
			return nil
		}
		for _, m := range catalog.Data {
			if m.Output == nil || len(m.Output) == 1 && m.Output[0] == "text" {
				add(m.ID, 0)
			}
		}
	}
	return models
}
