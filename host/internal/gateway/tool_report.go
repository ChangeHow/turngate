package gateway

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"text/tabwriter"
	"time"
)

type toolCount struct{ complete, partial int64 }

type toolSummary struct {
	expected, pending                           int64
	complete, partial, unavailable, unsupported int64
	withTools, multiple                         int64
	calls                                       map[string]toolCount
}

// One snapshot, three independent sums. Joining a request total directly to
// the tool rows would count a multi-tool model response more than once.
func (o UsageOptions) toolSummary(dir string, start, end time.Time, bounded bool) (toolSummary, error) {
	var s toolSummary
	db, err := openActivity(dir, false)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	defer db.Close()
	rows, err := db.Query(`WITH selected AS (
		SELECT id, calls FROM minutes WHERE
		(?1='' OR vendor=?1 OR provider=?1) AND (?2='' OR plan=?2) AND
		(?3='' OR model=?3) AND (?4='' OR tier=?4) AND
		(NOT ?5 OR (minute>=?6 AND minute<?7))
	)
	SELECT '', 'expected', 0, coalesce(sum(calls),0) FROM selected
	UNION ALL SELECT '', 'pending', 0, coalesce(sum(n),0) FROM pending_tools JOIN selected ON bucket=id WHERE metric='requests'
	UNION ALL SELECT coverage, metric, tool, sum(n) FROM tools JOIN selected ON bucket=id GROUP BY coverage,metric,tool`,
		o.Provider, o.Plan, o.Model, o.Tier, bounded, start.Unix(), end.Unix())
	if err != nil {
		return s, err
	}
	defer rows.Close()
	s.calls = make(map[string]toolCount)
	for rows.Next() {
		var coverage, metric string
		var class int
		var n int64
		if err := rows.Scan(&coverage, &metric, &class, &n); err != nil {
			return s, err
		}
		switch metric {
		case "expected":
			s.expected = n
		case "pending":
			s.pending = n
		case "requests":
			switch coverage {
			case "complete":
				s.complete = n
			case "partial":
				s.partial = n
			case "unavailable":
				s.unavailable = n
			case "unsupported":
				s.unsupported = n
			}
		case "with_tools":
			if coverage == "complete" {
				s.withTools = n
			}
		case "multiple":
			if coverage == "complete" {
				s.multiple = n
			}
		case "calls":
			if class <= 0 || class >= len(toolNames) || coverage != "complete" && coverage != "partial" {
				return s, errors.New("invalid tool category")
			}
			tool := toolNames[class]
			c := s.calls[tool]
			if coverage == "complete" {
				c.complete = n
			} else {
				c.partial = n
			}
			s.calls[tool] = c
		}
	}
	if err := rows.Err(); err != nil {
		return s, err
	}
	if s.expected != s.complete+s.partial+s.unavailable+s.unsupported+s.pending || s.multiple > s.withTools || s.withTools > s.complete {
		return s, errors.New("inconsistent activity counts")
	}
	return s, nil
}

func (s toolSummary) write(out io.Writer, requests int64) error {
	if s.expected > requests {
		return errors.New("tool statistics exceed saved usage")
	}
	fmt.Fprintln(out, "Model tool calls across all devices on this Host (execution and Skill success are unknown).")
	fmt.Fprintf(out, "Requests: %d; complete: %d; partial: %d; unavailable: %d; unsupported: %d; pending: %d; untracked: %d.\n",
		requests, s.complete, s.partial, s.unavailable, s.unsupported, s.pending, requests-s.expected)
	if s.complete > 0 {
		fmt.Fprintf(out, "Complete requests with tools: %d/%d (%.2f%%); multiple tools: %d.\n",
			s.withTools, s.complete, 100*float64(s.withTools)/float64(s.complete), s.multiple)
	} else {
		fmt.Fprintln(out, "Complete requests with tools: unavailable.")
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "Tool\tComplete calls\tPartial calls (lower bound)")
	for _, tool := range slices.Sorted(maps.Keys(s.calls)) {
		c := s.calls[tool]
		fmt.Fprintf(w, "%s\t%d\t%d\n", tool, c.complete, c.partial)
	}
	fmt.Fprintln(w, "Untracked includes older Hosts and gaps before intake. Only the outer execute call is counted.")
	return w.Flush()
}
