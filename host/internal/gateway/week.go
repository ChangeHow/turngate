package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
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

// A committed export is an absolute replacement. Until the legacy file and
// its directory have been synced, it wins over either version of that file.
func timings(tx *sql.Tx, dir, day string) (map[string]streamTiming, error) {
	rows := map[string]streamTiming{}
	err := sql.ErrNoRows
	if tx != nil {
		var raw []byte
		err = tx.QueryRow("SELECT histogram FROM timing_export WHERE day=?", day).Scan(&raw)
		if err == nil {
			err = json.Unmarshal(raw, &rows)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = readDetailFile(dir, day+".timing.json", &rows)
	}
	if err != nil && !os.IsNotExist(err) || rows == nil {
		return nil, errors.New("invalid timing data")
	}
	for vendor, r := range rows {
		if !modelID.MatchString(vendor) || len(r.Millis) == 0 || r.Tokens < 0 || r.Micros < 0 {
			return nil, errors.New("invalid timing totals")
		}
		for ms, n := range r.Millis {
			if ms < 0 || n <= 0 {
				return nil, errors.New("invalid timing bucket")
			}
		}
	}
	if tx == nil {
		return rows, nil
	}
	// Weekly reads include the current batch even before the timer fires.
	pending, err := tx.Query("SELECT vendor,millis,samples,tokens,micros FROM pending_timing WHERE day=?", day)
	if err != nil {
		return nil, err
	}
	defer pending.Close()
	for pending.Next() {
		var vendor string
		var ms, n, tokens, micros int64
		if err := pending.Scan(&vendor, &ms, &n, &tokens, &micros); err != nil || !modelID.MatchString(vendor) {
			return nil, errors.New("invalid pending timing")
		}
		r := rows[vendor]
		if r.Millis == nil {
			r.Millis = map[int64]int64{}
		}
		r.Millis[ms] += n
		r.Tokens += tokens
		r.Micros += micros
		rows[vendor] = r
	}
	return rows, pending.Err()
}

func timingDates(tx *sql.Tx) ([]string, error) {
	rows, err := tx.Query("SELECT day FROM pending_timing UNION SELECT day FROM timing_export")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var days []string
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			return nil, err
		}
		if _, err := time.Parse(time.DateOnly, day); err != nil {
			return nil, errors.New("invalid timing date")
		}
		days = append(days, day)
	}
	return days, rows.Err()
}

// Commit the histogram and its export together. Retrying an interrupted
// export only replaces a snapshot; it never adds the samples a second time.
func commitTiming(ctx context.Context, db *sql.DB, dir string) error {
	exports := make(map[string]json.RawMessage)
	err := transaction(ctx, db, func(tx *sql.Tx) error {
		days, err := timingDates(tx)
		if err != nil {
			return err
		}
		for _, day := range days {
			r, err := timings(tx, dir, day)
			if err != nil {
				return err
			}
			data, err := json.Marshal(r)
			if err != nil {
				return err
			}
			if _, err = tx.Exec("INSERT OR REPLACE INTO timing_export VALUES (?,?)", day, data); err != nil {
				return err
			}
			exports[day] = data
		}
		_, err = tx.Exec("DELETE FROM pending_timing; UPDATE progress SET timing=usage WHERE state=1")
		return err
	})
	if err != nil || len(exports) == 0 {
		return err
	}
	for day, data := range exports {
		if err := saveJSON(filepath.Join(dir, day+".timing.json"), data); err != nil {
			return err
		}
	}
	_, err = db.ExecContext(ctx, "DELETE FROM timing_export")
	return err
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
	QPM        *int64
	TPS, TTFT  *float64
	ModelCache *modelCacheDay `json:"modelCache,omitempty"`
}

type modelCacheTokens struct {
	Input  int64 `json:"inputTokens"`
	Cached int64 `json:"cachedTokens"`
}

type modelCacheDay struct {
	Models            map[string]modelCacheTokens `json:"models"`
	UnattributedInput int64                       `json:"unattributedInputTokens"`
}

func (l *ledger) lockWeekly(ctx context.Context) bool {
	// Wait for the matching intake without holding up usage receipts or the
	// timing exporter. A newer receipt may arrive while we wait.
	var ready <-chan struct{}
	for {
		if ready != nil {
			select {
			case <-ctx.Done():
				return false
			case <-ready:
			}
		}
		l.timingMu.Lock()
		l.Lock()
		if ready == l.staged {
			return true
		}
		ready = l.staged
		l.Unlock()
		l.timingMu.Unlock()
	}
}

func (l *ledger) week(ctx context.Context, now time.Time, delta bool) any {
	if !l.lockWeekly(ctx) {
		return nil
	}
	defer l.timingMu.Unlock()
	defer l.Unlock()
	dir, dirErr := detailDir(l.path, false)
	var tx *sql.Tx
	var timingErr error
	if dirErr == nil {
		db, err := openActivity(dir, false)
		if err == nil {
			defer db.Close()
			tx, timingErr = db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if tx != nil {
				defer tx.Rollback()
			}
		} else if !os.IsNotExist(err) {
			timingErr = err
		}
	}
	days := map[string]map[string]performance{}
	for i := 0; i < 7; i++ {
		day := now.AddDate(0, 0, -i).Format(time.DateOnly)
		totals := l.days[day]
		out := map[string]performance{}
		days[day] = out
		var times map[string]streamTiming
		var rows []bucket
		var left map[string]counts
		if os.IsNotExist(dirErr) {
			left = totals
		} else if dirErr == nil && len(totals) > 0 {
			if timingErr == nil {
				times, _ = timings(tx, dir, day)
			}
			if loaded := l.details[day]; loaded != nil && loaded.loaded {
				rows = loaded.rows
				left, _ = remainder(rows, totals)
			} else {
				rows, left, _ = readDay(dir, day, totals)
			}
		}
		modelCache := map[string]map[string]modelCacheTokens{}
		if left != nil {
			for _, b := range rows {
				if modelCache[b.Vendor] == nil {
					modelCache[b.Vendor] = map[string]modelCacheTokens{}
				}
				tokens := modelCache[b.Vendor][b.Model]
				tokens.Input += b.Input
				tokens.Cached += b.Cached
				modelCache[b.Vendor][b.Model] = tokens
			}
		}
		for vendor, c := range totals {
			t := times[vendor]
			p := performance{counts: c, TTFT: t.median()}
			if left != nil {
				p.ModelCache = &modelCacheDay{Models: modelCache[vendor], UnattributedInput: left[vendor].Input}
			}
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
	return map[string]any{"today": now.Format(time.DateOnly), "days": days, "unsaved": l.unsaved, "modelCache": true}
}
