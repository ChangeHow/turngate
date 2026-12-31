package gateway

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

// Older ledgers do not distinguish an absent cache field from an explicit zero.
func (c counts) cacheRate() string {
	if c.Measured == 0 || c.Input == 0 || c.Cached == 0 {
		return "-"
	}
	return fmt.Sprintf("%.2f%%", 100*float64(c.Cached)/float64(c.Input))
}

// PrintUsage reads only the last atomically saved aggregates. It needs no
// credentials, network connection, running Host or writable state directory.
func PrintUsage(path string, out io.Writer) error {
	if path == "" {
		path = ".state/usage.json"
	}
	l, err := readLedger(path)
	if err != nil {
		return err
	}
	all := make(map[string]counts)
	for _, day := range l.days {
		for vendor, c := range day {
			if !modelID.MatchString(vendor) {
				return errors.New("invalid usage vendor")
			}
			all[vendor] = all[vendor].plus(c)
		}
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "Period\tVendor\tCalls\tFailed\tInterrupted\tMeasured\tInput\tOutput\tCached\tCacheHit")
	write := func(period string, byVendor map[string]counts) {
		var total counts
		row := func(vendor string, c counts) {
			fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n", period, vendor, c.Calls,
				c.Failures, c.Interrupted, c.Measured, c.Input, c.Output, c.Cached, c.cacheRate())
		}
		for _, vendor := range slices.Sorted(maps.Keys(byVendor)) {
			row(vendor, byVendor[vendor])
			total = total.plus(byVendor[vendor])
		}
		row("Total", total)
	}
	day := today()
	write(day, l.days[day])
	write("All time", all)
	return w.Flush()
}

// UsageOptions selects a read-only breakdown from the Host's saved minute
// aggregates. The default report remains usable even without the detail files.
type UsageOptions struct {
	By, Provider, Plan, Model, Tier string
	Last                            time.Duration
	QuotaWeek                       bool
}

func (o UsageOptions) Print(path string, out io.Writer) error {
	if o == (UsageOptions{}) {
		return PrintUsage(path, out)
	}
	if o.By == "" {
		o.By = "tier"
	}
	switch o.By {
	case "provider", "model", "tier", "tool":
	default:
		return errors.New("--by must be provider, model, tier or tool")
	}
	if o.Last < 0 || o.Last%time.Minute != 0 {
		return errors.New("--last requires whole positive minutes")
	}
	switch o.Provider {
	case "", "gpt", "glm", "codex", "openai-api", "glm-coding", "glm-api", "deepseek":
	default:
		return errors.New("unknown provider")
	}
	switch o.Tier {
	case "", "standard", "fast", "ultrafast", "other":
	default:
		return errors.New("unknown tier")
	}
	if o.Model != "" && !modelID.MatchString(o.Model) {
		return errors.New("invalid model ID")
	}
	if o.Plan != "" && o.Plan != codexPlan(o.Plan) {
		return errors.New("unknown Codex plan; use the plan ID, e.g. prolite for Pro 100")
	}
	if o.Plan != "" || o.QuotaWeek {
		if o.Provider != "" && o.Provider != "codex" && o.Provider != "gpt" {
			return errors.New("--plan and --quota-week only apply to Codex")
		}
		o.Provider = "codex"
	}
	if o.QuotaWeek && o.Last > 0 {
		return errors.New("choose either --quota-week or --last")
	}
	return o.report(cmp.Or(path, ".state/usage.json"), out, time.Now())
}

type groupedUsage map[usageKey]counts

// Keep the upstream identifier visible so it can be passed to --plan.
func planLabel(id string) string {
	switch id {
	case "prolite":
		return "Pro 100 (prolite)"
	case "pro":
		return "Pro 200 (pro)"
	case "promax":
		return "Pro 500 (promax)"
	}
	return cmp.Or(id, "-")
}

// Use the vendor's actual weekly reset, not a calendar week. Partial minutes
// at either end cannot be split reliably, so leave them out of the report.
func (q *codexSnapshot) weekStart(now time.Time) (time.Time, error) {
	if q != nil && !q.Observed.After(now) {
		for _, w := range q.Windows {
			end := time.UnixMilli(w.Reset).In(now.Location())
			start := end.Add(-7 * 24 * time.Hour)
			if w.Name == "weekly" && percent(w.Used) && !q.Observed.Before(start) && now.Before(end) {
				first := start.Add(time.Minute - time.Nanosecond).Truncate(time.Minute)
				if !first.Before(now.Truncate(time.Minute)) {
					return time.Time{}, errors.New("no complete minute in the new Codex week yet")
				}
				return first, nil
			}
		}
	}
	return time.Time{}, errors.New("no matching active Codex week; refresh quota in Turngate")
}

func (o UsageOptions) includesVendor(vendor string) bool {
	switch o.Provider {
	case "":
		return true
	case "codex", "openai-api":
		return vendor == "gpt"
	case "glm-api", "glm-coding":
		return vendor == "glm"
	default:
		return vendor == o.Provider
	}
}

func (o UsageOptions) report(path string, out io.Writer, now time.Time) error {
	dir, err := detailDir(path, false)
	if os.IsNotExist(err) {
		dir = path + ".d"
	} else if err != nil {
		return errors.New("cannot read private usage directory")
	}
	var quota *codexSnapshot
	showQuota := o.Provider == "" || o.Provider == "codex" || o.Provider == "gpt"
	if showQuota {
		var q codexSnapshot
		if readDetailFile(dir, "codex.json", &q) == nil && !q.Observed.IsZero() && q.Plan == codexPlan(q.Plan) &&
			(o.Plan == "" || q.Plan == o.Plan) {
			quota = &q
		}
	}
	end := now.Truncate(time.Minute)
	start := end.Add(-o.Last)
	period := o.Last.String()
	if o.QuotaWeek {
		start, err = quota.weekStart(now)
		if err != nil {
			return err
		}
		period = "Codex week"
	}
	bounded := o.Last > 0 || o.QuotaWeek
	var tools toolSummary
	if o.By == "tool" {
		// Intake follows the ledger. Read it first so a concurrent write can
		// only show up as a coverage gap, never as extra analyzed requests.
		tools, err = o.toolSummary(dir, start, end, bounded)
		if err != nil {
			return errors.New("cannot read private tool statistics")
		}
	}
	l, err := readLedger(path)
	if err != nil {
		return err
	}
	day := now.Format(time.DateOnly)
	firstDate, lastDate := start.Format(time.DateOnly), end.Add(-time.Minute).Format(time.DateOnly)
	today, all := groupedUsage{}, groupedUsage{}
	var unassigned, unknown int64
	for date, totals := range l.days {
		if bounded && (date < firstDate || date > lastDate) {
			continue
		}
		rows, left, err := readDay(dir, date, totals)
		if errors.Is(err, errExcessDetails) {
			// A live Host may have replaced both files since we opened the
			// totals. Compare these same detail rows to the later ledger.
			if latest, readErr := readLedger(path); readErr == nil {
				left, err = remainder(rows, latest.days[date])
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", date, err)
		}
		for vendor, c := range left {
			if !modelID.MatchString(vendor) {
				return errors.New("invalid usage vendor")
			}
			if c.Calls == 0 || !o.includesVendor(vendor) {
				continue
			}
			if bounded || o.Plan != "" || o.Model != "" || o.Tier != "" || o.Provider != "" && o.Provider != vendor {
				unassigned += c.Calls
				continue
			}
			rows = append(rows, bucket{usageKey: usageKey{Vendor: vendor, Provider: "unattributed"}, counts: c})
		}
		for _, b := range rows {
			if bounded && (b.Minute.Before(start) || !b.Minute.Before(end)) {
				continue
			}
			k := b.usageKey
			if o.Provider != "" && k.Provider != o.Provider && k.Vendor != o.Provider ||
				o.Model != "" && k.Model != o.Model || o.Tier != "" && k.Tier != o.Tier {
				continue
			}
			if o.Plan != "" && k.Plan != o.Plan {
				if k.Plan == "unknown" {
					unknown += b.Calls
				}
				continue
			}
			if o.By == "provider" {
				k.Model = ""
				k.Plan = o.Plan
			}
			if o.By != "tier" {
				k.Tier = ""
			}
			all[k] = all[k].plus(b.counts)
			if date == day {
				today[k] = today[k].plus(b.counts)
			}
		}
	}
	if bounded {
		fmt.Fprintf(out, "Completed minutes: [%s, %s)\n", start.Format(time.RFC3339), end.Format(time.RFC3339))
	}
	if o.By == "tool" {
		var requests int64
		for _, c := range all {
			requests += c.Calls
		}
		if err := tools.write(out, requests); err != nil {
			return err
		}
	} else {
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "Period\tVendor\tProvider\tPlan\tModel\tTier\tCalls\tFailed\tInterrupted\tMeasured\tInput\tOutput\tCached\tTokens\tCacheHit")
		if bounded {
			all.write(w, period)
		} else {
			today.write(w, day)
			all.write(w, "All time")
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
	if unassigned > 0 {
		fmt.Fprintf(out, "Unattributed calls on these dates excluded: %d (no reliable minute, provider or model).\n", unassigned)
	}
	if unknown > 0 {
		fmt.Fprintf(out, "Codex calls with unknown plan excluded: %d.\n", unknown)
	}
	if o.By == "tool" {
		return nil
	}
	fmt.Fprintln(out, "Tokens = measured input + output; cached is included in input. Calls without usage are excluded from token totals.")
	fmt.Fprintln(out, "CacheHit = recorded cached / measured input. Missing cache fields can understate it; '-' means no recorded hits or input.")
	fmt.Fprintln(out, "Counts cover all devices and logins on this Host. '-' means unavailable or grouped.")
	if showQuota {
		quota.print(out, now)
	}
	return nil
}

func (rows groupedUsage) write(w io.Writer, period string) {
	keys := slices.SortedFunc(maps.Keys(rows), func(a, b usageKey) int {
		return cmp.Or(strings.Compare(a.Vendor, b.Vendor), strings.Compare(a.Provider, b.Provider),
			strings.Compare(a.Plan, b.Plan), strings.Compare(a.Model, b.Model), strings.Compare(a.Tier, b.Tier))
	})
	var sum counts
	row := func(k usageKey, c counts) {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t", period, k.Vendor, cmp.Or(k.Provider, "-"),
			planLabel(k.Plan), cmp.Or(k.Model, "-"), cmp.Or(k.Tier, "-"), c.Calls, c.Failures, c.Interrupted, c.Measured)
		if c.Measured == 0 {
			fmt.Fprintln(w, "-\t-\t-\t-\t-")
		} else {
			fmt.Fprintf(w, "%d\t%d\t%d\t%d\t%s\n", c.Input, c.Output, c.Cached, c.Input+c.Output, c.cacheRate())
		}
	}
	for _, k := range keys {
		row(k, rows[k])
		sum = sum.plus(rows[k])
	}
	row(usageKey{Vendor: "Total"}, sum)
}

func (q *codexSnapshot) print(out io.Writer, now time.Time) {
	if q == nil {
		fmt.Fprintln(out, "No matching Codex quota snapshot. Refresh quota in Turngate to sample it.")
		return
	}
	fmt.Fprintf(out, "Last Codex account quota: %s, sampled %s; shared across clients, independent of report filters:\n", planLabel(q.Plan), q.Observed.Format(time.RFC3339))
	for _, w := range q.Windows {
		if !percent(w.Used) || !modelID.MatchString(w.Name) {
			continue
		}
		fmt.Fprintf(out, "  %s: %g%% used", w.Name, *w.Used)
		if w.Reset > 0 {
			reset := time.UnixMilli(w.Reset)
			fmt.Fprintf(out, " · reset %s", reset.Format(time.RFC3339))
			if !now.Before(reset) {
				fmt.Fprint(out, " (expired)")
			}
		}
		fmt.Fprintln(out)
	}
}
