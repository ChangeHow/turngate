package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

type window struct {
	Name    string   `json:"name"`
	Used    *float64 `json:"usedPercent,omitempty"`
	Reset   int64    `json:"resetAt,omitempty"`
	Balance string   `json:"balance,omitempty"`
	plan    string   // Host-only Codex billing classification
}
type allowance struct {
	Status  string   `json:"status"`
	Windows []window `json:"windows,omitempty"`
}
type readQuota func(context.Context, *http.Client) []window

func (g *gateway) quotas(parent context.Context) map[string]allowance {
	ctx, cancel := context.WithTimeout(parent, 6*time.Second)
	defer cancel()
	out := map[string]allowance{}
	type result struct {
		name    string
		windows []window
	}
	current := g.active.Load()
	started := time.Now()
	models := current.models
	ch := make(chan result, len(models))
	pending := 0
	for _, r := range models {
		if _, ok := out[r.Vendor]; ok {
			continue
		}
		read := r.adapter.allowance
		if read == nil {
			out[r.Vendor] = allowance{Status: "unsupported"}
			continue
		}
		out[r.Vendor] = allowance{Status: "unavailable"}
		pending++
		g.quotaReads.Go(func() { ch <- result{r.Vendor, read(ctx, g.client)} })
	}
collect:
	for range pending {
		select {
		case q := <-ch:
			if len(q.windows) > 0 {
				out[q.name] = allowance{"ok", q.windows}
			}
		case <-ctx.Done():
			break collect
		}
	}
	// Do not block the other vendors' reads on disk I/O, or let a slow
	// earlier refresh replace a newer sample after a login change.
	if q := out["gpt"]; q.Status == "ok" {
		g.rememberCodex(current, started, q.Windows)
		if g.active.Load() != current {
			out["gpt"] = allowance{Status: "unavailable"}
		}
	}
	return out
}

func quotaReader(url, auth string, authorize func(*http.Request) error, decode func([]byte) []window) readQuota {
	return func(ctx context.Context, client *http.Client) []window {
		req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			return nil
		}
		if authorize != nil {
			if authorize(req) != nil {
				return nil
			}
		} else {
			req.Header.Set("Authorization", auth)
		}
		res, err := client.Do(req)
		if err != nil {
			return nil
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return nil
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if err != nil {
			return nil
		}
		return decode(b)
	}
}

func percent(p *float64) bool { return p != nil && *p >= 0 && *p <= 100 }
func codexQuota(b []byte) []window {
	return codexQuotaForAccount(b, "")
}

func codexQuotaForAccount(b []byte, account string) []window {
	type period struct {
		Used  *float64 `json:"used_percent"`
		Reset int64    `json:"reset_at"`
		Span  int64    `json:"limit_window_seconds"`
	}
	var q struct {
		Account string          `json:"account_id"`
		Plan    json.RawMessage `json:"plan_type"`
		Rate    struct {
			Primary   period `json:"primary_window"`
			Secondary period `json:"secondary_window"`
		} `json:"rate_limit"`
	}
	if json.Unmarshal(b, &q) != nil || account != "" && q.Account != "" && account != q.Account {
		return nil
	}
	var plan string
	json.Unmarshal(q.Plan, &plan)
	var out []window
	for i, w := range []period{q.Rate.Primary, q.Rate.Secondary} {
		if !percent(w.Used) {
			continue
		}
		name := []string{"primary", "secondary"}[i]
		if w.Span == 604800 {
			name = "weekly"
		} else if w.Span > 0 && w.Span%3600 == 0 {
			name = fmt.Sprintf("%dh", w.Span/3600)
		}
		out = append(out, window{Name: name, Used: w.Used, Reset: w.Reset * 1000, plan: codexPlan(plan)})
	}
	return out
}
func glmQuota(b []byte) []window {
	var q struct {
		Success *bool
		Data    struct {
			Limits []struct {
				Type          string
				Percentage    *float64
				NextResetTime int64
				Unit, Number  int
			}
		}
	}
	if json.Unmarshal(b, &q) != nil || q.Success != nil && !*q.Success {
		return nil
	}
	var out []window
	for _, w := range q.Data.Limits {
		if !percent(w.Percentage) {
			continue
		}
		name := "allowance"
		switch {
		case w.Type == "TIME_LIMIT":
			name = "MCP"
		case w.Unit == 6:
			name = "weekly"
		case w.Unit == 3 && w.Number > 0:
			name = fmt.Sprintf("%dh", w.Number)
		}
		out = append(out, window{Name: name, Used: w.Percentage, Reset: w.NextResetTime})
	}
	return out
}

var currency = regexp.MustCompile(`^[A-Z]{3}$`)
var amount = regexp.MustCompile(`^-?\d{1,18}(\.\d{1,18})?$`)

func deepSeekQuota(b []byte) []window {
	var q struct {
		Balances []struct {
			Currency string
			Balance  string `json:"total_balance"`
		} `json:"balance_infos"`
	}
	if json.Unmarshal(b, &q) != nil {
		return nil
	}
	var out []window
	for _, v := range q.Balances {
		if currency.MatchString(v.Currency) && amount.MatchString(v.Balance) {
			out = append(out, window{Name: v.Currency, Balance: v.Balance})
		}
	}
	return out
}
