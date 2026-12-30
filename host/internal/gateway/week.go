package gateway

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Keep timing histograms separate from the backwards-compatible ledger.
type streamTiming struct {
	Millis         map[int64]int64
	Tokens, Micros int64
}

func timings(dir, day string) (map[string]streamTiming, error) {
	rows := map[string]streamTiming{}
	err := readDetailFile(dir, day+".timing.json", &rows)
	if os.IsNotExist(err) {
		return rows, nil
	}
	if err != nil || rows == nil {
		return nil, errors.New("invalid timing data")
	}
	for _, r := range rows {
		if len(r.Millis) == 0 || r.Tokens < 0 || r.Micros < 0 {
			return nil, errors.New("invalid timing totals")
		}
		for ms, n := range r.Millis {
			if ms < 0 || n <= 0 {
				return nil, errors.New("invalid timing bucket")
			}
		}
	}
	return rows, nil
}

func (l *ledger) recordTiming(day, vendor string, c counts, x *transfer, end time.Time) error {
	dir, err := detailDir(l.path, false)
	if err != nil {
		return err
	}
	rows, err := timings(dir, day)
	if err != nil {
		return err
	}
	r := rows[vendor]
	if r.Millis == nil {
		r.Millis = map[int64]int64{}
	}
	r.Millis[x.firstText.Milliseconds()]++
	if us := (end.Sub(x.start) - x.firstText).Microseconds(); us > 0 && c.Measured > 0 && c.Output > 0 {
		r.Tokens += c.Output
		r.Micros += us
	}
	rows[vendor] = r
	return saveJSON(filepath.Join(dir, day+".timing.json"), rows)
}

func (r streamTiming) median() *float64 {
	var keys []int64
	var n int64
	for ms, k := range r.Millis {
		keys = append(keys, ms)
		n += k
	}
	slices.Sort(keys)
	var seen, lo int64
	for _, ms := range keys {
		if seen <= (n-1)/2 {
			lo = ms
		}
		seen += r.Millis[ms]
		if seen > n/2 {
			v := float64(lo+ms) / 2
			return &v
		}
	}
	return nil
}

type performance struct {
	counts
	QPM       *int64
	TPS, TTFT *float64
}

func (l *ledger) week(now time.Time, delta bool) any {
	l.Lock()
	defer l.Unlock()
	dir, dirErr := detailDir(l.path, false)
	days := map[string]map[string]performance{}
	for i := 0; i < 7; i++ {
		day := now.AddDate(0, 0, -i).Format(time.DateOnly)
		totals := l.days[day]
		out := map[string]performance{}
		days[day] = out
		var times map[string]streamTiming
		var rows []bucket
		var left map[string]counts
		if dirErr == nil && len(totals) > 0 {
			times, _ = timings(dir, day)
			if loaded := l.details[day]; loaded != nil && loaded.loaded {
				rows = loaded.rows
				left, _ = remainder(rows, totals)
			} else {
				rows, left, _ = readDay(dir, day, totals)
			}
		}
		for vendor, c := range totals {
			t := times[vendor]
			p := performance{counts: c, TTFT: t.median()}
			if t.Micros > 0 {
				v := float64(t.Tokens) * 1e6 / float64(t.Micros)
				p.TPS = &v
			}
			if left != nil && left[vendor].Calls == 0 {
				minutes := map[int64]int64{}
				var peak int64
				for _, b := range rows {
					if b.Vendor == vendor {
						m := b.Minute.Unix()
						minutes[m] += b.Calls
						peak = max(peak, minutes[m])
					}
				}
				p.QPM = &peak
			}
			out[vendor] = p
		}
		if delta {
			break
		}
	}
	return map[string]any{"today": now.Format(time.DateOnly), "days": days, "unsaved": l.unsaved}
}
