package gateway

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"time"
)

// Additive to activity.sqlite v1 so older Hosts can still write the ledger.
// Keep only the eight local days that can contribute to a seven-day chart.
const reportTimingSchema = `CREATE TABLE IF NOT EXISTS report_timing (
  day TEXT NOT NULL, vendor TEXT NOT NULL, model TEXT NOT NULL, slot INTEGER NOT NULL,
  millis INTEGER NOT NULL, samples INTEGER NOT NULL, tokens INTEGER NOT NULL, micros INTEGER NOT NULL,
  PRIMARY KEY(day,vendor,model,slot,millis)
) STRICT, WITHOUT ROWID;`

const quarterHour = 15 * time.Minute

type reportMetrics [4]*float64

type reportBucket struct {
	Start   time.Time     `json:"start"`
	End     time.Time     `json:"end"`
	Metrics reportMetrics `json:"metrics"`
}

type vendorDayReport struct {
	Tokens    *int64         `json:"tokens"`
	Metrics   reportMetrics  `json:"metrics"`
	MedianQPM *float64       `json:"medianQPM"`
	Buckets   []reportBucket `json:"buckets"`
	Unsaved   bool           `json:"unsaved"`
}

type modelDayRow struct {
	ID      string        `json:"id"`
	Tokens  int64         `json:"tokens"`
	Metrics reportMetrics `json:"metrics"`
}

func measuredTokens(c counts) *int64 {
	if c.Measured == 0 {
		return nil
	}
	n := c.Input + c.Output
	return &n
}

func (l *ledger) weekChart(now time.Time) any {
	l.Lock()
	defer l.Unlock()
	days := make(map[string]map[string]*int64, 7)
	for i := 0; i < 7; i++ {
		day := now.AddDate(0, 0, -i).Format(time.DateOnly)
		vendors := map[string]*int64{}
		for vendor, c := range l.days[day] {
			vendors[vendor] = measuredTokens(c)
		}
		days[day] = vendors
	}
	return map[string]any{"today": now.Format(time.DateOnly), "days": days, "unsaved": l.unsaved}
}

func reportValues(c counts, timing streamTiming, peak *float64) (values reportMetrics) {
	if c.Input > 0 {
		n := float64(c.Cached) * 100 / float64(c.Input)
		values[0] = &n
	}
	var timed int64
	for _, samples := range timing.Millis {
		timed += samples
	}
	if timed > 0 && timed <= c.Calls {
		if timing.Micros > 0 {
			n := float64(timing.Tokens) * 1e6 / float64(timing.Micros)
			values[1] = &n
		}
		values[3] = timing.median()
	}
	values[2] = peak
	return values
}

type minuteCalls map[int64]int64

func (minutes minuteCalls) statistics() (peak, median *float64) {
	if len(minutes) == 0 {
		return nil, nil
	}
	var maxCalls int64
	histogram := streamTiming{Millis: map[int64]int64{}}
	for _, calls := range minutes {
		maxCalls = max(maxCalls, calls)
		histogram.Millis[calls]++
	}
	n := float64(maxCalls)
	return &n, histogram.median()
}

func (l *ledger) reportRows(dir, day string) ([]bucket, map[string]counts, error) {
	totals := l.days[day]
	if dir == "" || len(totals) == 0 {
		return nil, totals, nil
	}
	if loaded := l.details[day]; loaded != nil && loaded.loaded {
		left, err := remainder(loaded.rows, totals)
		return loaded.rows, left, err
	}
	return readDay(dir, day, totals)
}

func reportTimings(ctx context.Context, tx *sql.Tx, first, last, vendor string, models bool) (map[string]streamTiming, map[int64]streamTiming, error) {
	byModel := map[string]streamTiming{}
	bySlot := map[int64]streamTiming{}
	if tx == nil {
		return byModel, bySlot, nil
	}
	var table int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='report_timing'").Scan(&table); err != nil {
		return nil, nil, err
	}
	if table == 0 {
		return byModel, bySlot, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT model,slot,millis,samples,tokens,micros
		FROM report_timing WHERE day BETWEEN ? AND ? AND vendor=?`, first, last, vendor)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var model string
		var slot, millis, samples, tokens, micros int64
		if err := rows.Scan(&model, &slot, &millis, &samples, &tokens, &micros); err != nil {
			return nil, nil, err
		}
		t := bySlot[slot]
		if models {
			t = byModel[model]
		}
		if t.Millis == nil {
			t.Millis = map[int64]int64{}
		}
		t.Millis[millis] += samples
		t.Tokens += tokens
		t.Micros += micros
		if models {
			byModel[model] = t
		} else {
			bySlot[slot] = t
		}
	}
	return byModel, bySlot, rows.Err()
}

func (l *ledger) dayReport(ctx context.Context, now, date time.Time, vendor string, hours int, models bool) (any, error) {
	if !l.lockWeekly(ctx) {
		return nil, ctx.Err()
	}
	defer l.timingMu.Unlock()
	defer l.Unlock()
	dir, err := detailDir(l.path, false)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if os.IsNotExist(err) {
		dir = ""
	}
	var tx *sql.Tx
	if dir != "" {
		db, err := openActivity(dir, false)
		if err == nil {
			defer db.Close()
			tx, err = db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if err != nil {
				return nil, err
			}
			defer tx.Rollback()
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	day := date.Format(time.DateOnly)
	rows, left, err := l.reportRows(dir, day)
	if err != nil {
		return nil, err
	}
	if models {
		byModel, _, err := reportTimings(ctx, tx, day, day, vendor, true)
		if err != nil {
			return nil, err
		}
		totals := map[string]counts{}
		for _, row := range rows {
			if row.Vendor == vendor {
				totals[row.Model] = totals[row.Model].plus(row.counts)
			}
		}
		items := make([]modelDayRow, 0, len(totals))
		for id, total := range totals {
			if n := measuredTokens(total); n != nil && *n > 0 {
				items = append(items, modelDayRow{id, *n, reportValues(total, byModel[id], nil)})
			}
		}
		return map[string]any{"items": items, "unattributed": measuredTokens(left[vendor]), "unsaved": l.unsaved}, nil
	}
	c := l.days[day][vendor]
	end := date.AddDate(0, 0, 1)
	if end.After(now) {
		end = now.Truncate(quarterHour)
	}
	start := end.Add(-time.Duration(hours) * time.Hour)
	first := start.Format(time.DateOnly)
	_, bySlot, err := reportTimings(ctx, tx, first, day, vendor, false)
	if err != nil {
		return nil, err
	}
	todayMinutes := minuteCalls{}
	type interval struct {
		counts
		minutes minuteCalls
	}
	slots := map[int64]interval{}
	add := func(rows []bucket, complete, selected bool) {
		for _, row := range rows {
			if row.Vendor != vendor {
				continue
			}
			minute := row.Minute.Unix()
			if complete && selected {
				todayMinutes[minute] += row.Calls
			}
			if row.Minute.Before(start) || !row.Minute.Before(end) {
				continue
			}
			key := row.Minute.Truncate(quarterHour).Unix()
			slot := slots[key]
			slot.counts = slot.counts.plus(row.counts)
			if complete {
				if slot.minutes == nil {
					slot.minutes = minuteCalls{}
				}
				slot.minutes[minute] += row.Calls
			}
			slots[key] = slot
		}
	}
	add(rows, left[vendor].Calls == 0, true)
	for priorDate := start; priorDate.Format(time.DateOnly) < day; priorDate = priorDate.AddDate(0, 0, 1) {
		prior, rest, err := l.reportRows(dir, priorDate.Format(time.DateOnly))
		if err != nil {
			return nil, err
		}
		add(prior, rest[vendor].Calls == 0, false)
	}
	var timing streamTiming
	if dir != "" {
		stats, _ := timings(tx, dir, day)
		timing = stats[vendor]
	}
	peak, median := todayMinutes.statistics()
	result := vendorDayReport{Tokens: measuredTokens(c), Metrics: reportValues(c, timing, peak), MedianQPM: median, Unsaved: l.unsaved}
	for at := start; at.Before(end); at = at.Add(quarterHour) {
		slot := slots[at.Unix()]
		peak, _ := slot.minutes.statistics()
		result.Buckets = append(result.Buckets, reportBucket{at, at.Add(quarterHour), reportValues(slot.counts, bySlot[at.Unix()], peak)})
	}
	return result, nil
}

func (l *ledger) serveDayReport(w http.ResponseWriter, req *http.Request, now time.Time, models bool) {
	query := req.URL.Query()
	vendor := query.Get("vendor")
	date, err := time.ParseInLocation(time.DateOnly, query.Get("date"), now.Location())
	if err != nil || date.Format(time.DateOnly) > now.Format(time.DateOnly) ||
		date.Format(time.DateOnly) < now.AddDate(0, 0, -6).Format(time.DateOnly) ||
		(vendor != "gpt" && vendor != "glm" && vendor != "deepseek") {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	hours := 6
	if !models {
		switch query.Get("hours") {
		case "", "6":
		case "24":
			hours = 24
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	report, err := l.dayReport(req.Context(), now, date, vendor, hours, models)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		return
	}
	jsonOut(w, report)
}
