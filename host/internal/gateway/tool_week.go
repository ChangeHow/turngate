package gateway

import (
	"context"
	"errors"
	"maps"
	"os"
	"time"
)

type toolDay struct {
	Date               string           `json:"date"`
	Requests           int64            `json:"requests"`
	Complete           int64            `json:"complete"`
	Partial            int64            `json:"partial"`
	Unavailable        int64            `json:"unavailable"`
	Unsupported        int64            `json:"unsupported"`
	Pending            int64            `json:"pending"`
	Untracked          int64            `json:"untracked"`
	WithTools          int64            `json:"withTools"`
	Multiple           int64            `json:"multiple"`
	Calls              map[string]int64 `json:"calls"`
	Models             map[string]int64 `json:"models"`
	Skills             map[string]int64 `json:"skills,omitempty"`
	SkillNamesRecorded *int64           `json:"skillNamesRecorded,omitempty"`
}

type toolWeek struct {
	Tools   []toolDay `json:"tools"`
	Unsaved bool      `json:"unsaved"`
}

func (l *ledger) toolWeek(ctx context.Context, now time.Time) (toolWeek, error) {
	var report toolWeek
	for i := -6; i <= 0; i++ {
		report.Tools = append(report.Tools, toolDay{
			Date:  now.AddDate(0, 0, i).Format(time.DateOnly),
			Calls: make(map[string]int64), Models: make(map[string]int64),
		})
	}
	// Wait for intake, never for the independent analytics commits.
	l.Lock()
	ready := l.staged
	l.Unlock()
	if ready != nil {
		select {
		case <-ctx.Done():
			return report, ctx.Err()
		case <-ready:
		}
	}
	dir, err := detailDir(l.path, false)
	if err == nil {
		l.Lock()
		labels := maps.Clone(l.skillLabels)
		l.Unlock()
		err = readToolWeek(ctx, dir, report.Tools, labels)
	}
	if err != nil && !os.IsNotExist(err) {
		return report, err
	}
	// Intake follows the ledger receipt. Read totals last so a concurrent
	// receipt can only appear as a temporary gap, never inflate coverage.
	l.Lock()
	defer l.Unlock()
	report.Unsaved = l.unsaved
	for i := range report.Tools {
		d := &report.Tools[i]
		for _, v := range l.days[d.Date] {
			d.Requests += v.Calls
		}
		d.Untracked = d.Requests - d.Complete - d.Partial - d.Unavailable - d.Unsupported - d.Pending
		if d.Untracked < 0 || d.Multiple > d.WithTools || d.WithTools > d.Complete {
			return report, errors.New("inconsistent tool totals")
		}
	}
	return report, nil
}

func readToolWeek(ctx context.Context, dir string, days []toolDay, labels map[[32]byte]string) error {
	db, err := openActivity(dir, false)
	if err != nil {
		return err
	}
	defer db.Close()
	// Both rankings come from the same complete calls. Pending and partial
	// requests contribute only to coverage, never to a tool's share.
	query := `WITH selected AS (
		SELECT id, day, model FROM minutes WHERE day BETWEEN ? AND ?
	)
	SELECT day, model, coverage, metric, tool, sum(n)
	FROM selected JOIN tools ON bucket=id
	WHERE coverage='complete' OR metric='requests'
	GROUP BY day,model,coverage,metric,tool
	UNION ALL SELECT day,'','pending','requests',0,sum(n)
	FROM selected JOIN pending_tools ON bucket=id WHERE metric='requests' GROUP BY day`
	// An older activity store may not have category counters until its first
	// successful write. Keep that unknown separate from a recorded zero.
	var categories bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type='table' AND name='categories')").Scan(&categories); err != nil {
		return err
	}
	if categories {
		query += ` UNION ALL SELECT day,digest,'complete','category',0,n FROM categories
			WHERE day BETWEEN ?1 AND ?2 AND n>0`
	}
	rows, err := db.QueryContext(ctx, query, days[0].Date, days[6].Date)
	if err != nil {
		return err
	}
	defer rows.Close()
	byDate := make(map[string]*toolDay)
	for i := range days {
		if categories {
			days[i].SkillNamesRecorded = new(int64)
		}
		byDate[days[i].Date] = &days[i]
	}
	for rows.Next() {
		var date, model, coverage, metric string
		var tool int
		var n int64
		if err := rows.Scan(&date, &model, &coverage, &metric, &tool, &n); err != nil {
			return err
		}
		d := byDate[date]
		if d == nil {
			return errors.New("invalid tool date")
		}
		switch metric {
		case "category":
			if len(model) != 32 {
				return errors.New("invalid category digest")
			}
			*d.SkillNamesRecorded += n
			if name := labels[[32]byte([]byte(model))]; name != "" {
				if d.Skills == nil {
					d.Skills = make(map[string]int64)
				}
				d.Skills[name] += n
			}
		case "requests":
			switch coverage {
			case "complete":
				d.Complete += n
			case "partial":
				d.Partial += n
			case "unavailable":
				d.Unavailable += n
			case "unsupported":
				d.Unsupported += n
			case "pending":
				d.Pending += n
			default:
				return errors.New("invalid tool coverage")
			}
		case "with_tools":
			d.WithTools += n
		case "multiple":
			d.Multiple += n
		case "calls":
			if tool <= 0 || tool >= len(toolNames) || !modelID.MatchString(model) {
				return errors.New("invalid tool bucket")
			}
			d.Calls[toolNames[tool]] += n
			d.Models[model] += n
		default:
			return errors.New("invalid tool metric")
		}
	}
	for i := range days {
		day := &days[i]
		total := day.Calls["skill"]
		if day.SkillNamesRecorded != nil && *day.SkillNamesRecorded > total {
			return errors.New("inconsistent skill totals")
		}
		if total == 0 {
			day.SkillNamesRecorded = nil
		}
	}
	return rows.Err()
}
