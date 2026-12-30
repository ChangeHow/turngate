package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ChangeHow/turngate/host/internal/accounts"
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
	latest     atomic.Pointer[modelList]
}

func (r *routing) snapshot() modelList {
	if r.discovery != nil {
		if list := r.discovery.latest.Load(); list != nil {
			return *list
		}
	}
	return modelList{Data: r.models}
}

func (l modelList) find(path, id string) (route, bool) {
	for _, r := range l.Data {
		if id == r.ID && path == "/v1"+r.Path {
			return r, true
		}
	}
	return route{}, false
}

// A device can submit a cached picker choice before its first GET /models.
// Only a managed miss joins discovery; never retry a model submission.
func (g *gateway) resolve(ctx context.Context, path, id string) (*routing, route, int) {
	current := g.active.Load()
	if r, ok := current.snapshot().find(path, id); ok {
		return current, r, http.StatusOK
	}
	if current.discovery == nil || !modelID.MatchString(id) {
		return nil, route{}, http.StatusNotFound
	}
	vendor := catalogVendor(id)
	if vendor == "" || !slices.ContainsFunc(current.models, func(m route) bool {
		return m.Vendor == vendor && path == "/v1"+m.Path
	}) {
		return nil, route{}, http.StatusNotFound
	}
	current, list := g.discover(ctx, current)
	if r, ok := list.find(path, id); ok {
		return current, r, http.StatusOK
	}
	if slices.Contains(list.Stale, vendor) {
		return nil, route{}, http.StatusServiceUnavailable
	}
	return nil, route{}, http.StatusNotFound
}

// An account can change while a vendor is still answering. Never send a
// superseded generation to a picker that will cache it for another minute.
func (g *gateway) discover(parent context.Context, current *routing) (*routing, modelList) {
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
func (r *routing) unavailable() modelList {
	list := modelList{Data: r.snapshot().Data}
	for _, m := range r.models {
		if !slices.Contains(list.Stale, m.Vendor) {
			list.Stale = append(list.Stale, m.Vendor)
		}
	}
	sort.Strings(list.Stale)
	return list
}

// Coalesce simultaneous workspace reads without holding up generation or
// quota requests. Only a complete, immutable snapshot reaches the router.
func (g *gateway) refreshCatalog(parent context.Context, current *routing, deadline time.Time) modelList {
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
	plans := map[string]plan{}
	for _, r := range current.models {
		plans[r.Vendor] = r.adapter
	}
	type result struct {
		vendor string
		routes []route
	}
	results := make(chan result, len(plans))
	for vendor, p := range plans {
		go func() {
			start := time.Now()
			routes := vendorRoutes(ctx, g.client, vendor, p)
			event := "catalog_ok"
			if routes == nil {
				event = "catalog_unavailable"
			}
			g.events.add(event, vendor, 0, time.Since(start))
			results <- result{vendor, routes}
		}()
	}
	list := modelList{Data: []route{}}
	replaced := map[string]bool{}
	for range plans {
		res := <-results
		if res.routes == nil {
			list.Stale = append(list.Stale, res.vendor)
			continue
		}
		replaced[res.vendor] = true
		list.Data = append(list.Data, res.routes...)
	}
	for _, r := range current.snapshot().Data {
		if !replaced[r.Vendor] {
			list.Data = append(list.Data, r)
		}
	}
	sort.Slice(list.Data, func(i, j int) bool { return list.Data[i].ID < list.Data[j].ID })
	sort.Strings(list.Stale)
	if parent.Err() == nil {
		d.latest.Store(&list)
		d.next = time.Now().Add(30 * time.Second)
	}
	return list
}

// The API catalog includes speech, image, realtime and other non-Responses
// models. Codex has its own picker visibility and a separate billing path.
var (
	responsesFamily = regexp.MustCompile(`^(gpt-(4o|4\.|[5-9]|[1-9][0-9])|o[1-9])`)
	otherAPI        = regexp.MustCompile(`-(audio|realtime|transcribe|tts|search|image)(-|$)`)
	deepSeekID      = regexp.MustCompile(`^deepseek-[a-zA-Z0-9][a-zA-Z0-9._-]{0,118}$`)
	glmID           = regexp.MustCompile(`^glm-[a-zA-Z0-9][a-zA-Z0-9._-]*$`)
)

func catalogVendor(id string) string {
	switch {
	case deepSeekID.MatchString(id):
		return "deepseek"
	case glmID.MatchString(id):
		return "glm"
	case accounts.ValidateModels(id) == nil:
		return "gpt"
	}
	return ""
}

// Login only needs the IDs. Limits are refreshed with the account catalog.
func modelIDs(ctx context.Context, client *http.Client, vendor string, p plan) []string {
	routes := vendorRoutes(ctx, client, vendor, p)
	if routes == nil {
		return nil
	}
	ids := make([]string, len(routes))
	for i, r := range routes {
		ids[i] = r.ID
	}
	return ids
}

// A nil result means the catalog could not be read. An explicit empty
// catalog withdraws the vendor's routes. Never copy upstream model settings.
func vendorRoutes(ctx context.Context, client *http.Client, vendor string, p plan) []route {
	codex := vendor == "gpt" && p.authorize != nil
	var endpoint string
	switch {
	case codex:
		endpoint = "https://chatgpt.com/backend-api/codex/models?client_version=0.180.0"
	case vendor == "gpt":
		endpoint = "https://api.openai.com/v1/models"
	case vendor == "deepseek":
		endpoint = "https://api.deepseek.com/models"
	case vendor == "glm":
		// Use the same billing surface as generation, never the general API
		// catalog for a Coding Plan subscription.
		endpoint = strings.TrimSuffix(p.endpoint, "/chat/completions") + "/models"
	default:
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil
	}
	if codex {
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
	routes := []route{}
	seen := map[string]bool{}
	key := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	add := func(id string, inputLimit int) {
		if !modelID.MatchString(id) || seen[id] || strings.Contains(id, key) || strings.Contains(id, "sk-turngate-") {
			return
		}
		if catalogVendor(id) != vendor || vendor == "gpt" && !codex && (!responsesFamily.MatchString(id) || otherAPI.MatchString(id)) {
			return
		}
		seen[id] = true
		routes = append(routes, route{ID: id, Path: p.protocol, Vendor: vendor, InputLimit: inputLimit, adapter: p})
	}
	if codex {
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
	return routes
}
