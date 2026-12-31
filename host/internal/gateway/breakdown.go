package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Only published routes and classified billing metadata cross this boundary.
// A minute contains one aggregate per distinct key, never individual requests.
type usageKey struct {
	Vendor   string `json:"vendor"`
	Provider string `json:"provider"`
	Plan     string `json:"plan,omitempty"`
	Model    string `json:"model"`
	Tier     string `json:"tier"`
}

type bucket struct {
	Minute time.Time `json:"minute"`
	usageKey
	counts
}

type detailDay struct {
	rows          []bucket
	loaded, dirty bool
}

func (d *detailDay) add(b bucket) {
	// Usually the last row matches. Completion can race across a minute
	// boundary, and old rows may use a different UTC offset.
	for i := len(d.rows) - 1; i >= 0; i-- {
		r := &d.rows[i]
		if r.Minute.Equal(b.Minute) && r.usageKey == b.usageKey {
			r.counts = r.counts.plus(b.counts)
			return
		}
	}
	d.rows = append(d.rows, b)
}

func (l *ledger) addDetail(day string, b bucket) {
	if l.details == nil {
		l.details = make(map[string]*detailDay)
	}
	if l.details[day] == nil {
		l.details[day] = &detailDay{}
	}
	d := l.details[day]
	d.add(b)
	d.dirty = true
}

func detailDir(path string, create bool) (string, error) {
	dir := path + ".d"
	if create {
		if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
			return "", err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return "", os.ErrPermission
	}
	return dir, nil
}

// List private history before reading the totals. A live writer always commits
// the totals first, so every date already visible must have a ledger entry.
func detailHistory(path string) ([]string, bool, error) {
	dir, err := detailDir(path, false)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, false, err
	}
	var dates []string
	var activity bool
	for _, file := range files {
		if file.Name() == activityFile {
			activity = true
		}
		day, ok := strings.CutSuffix(file.Name(), ".json")
		if _, err := time.Parse(time.DateOnly, day); ok && err == nil {
			dates = append(dates, day)
		}
	}
	return dates, activity, nil
}

func readDetailFile(dir, name string, dst any) error {
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return os.ErrPermission
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid usage detail file")
	}
	return nil
}

func (c counts) minus(v counts) counts {
	return counts{Calls: c.Calls - v.Calls, Failures: c.Failures - v.Failures,
		Interrupted: c.Interrupted - v.Interrupted, Measured: c.Measured - v.Measured,
		Input: c.Input - v.Input, Output: c.Output - v.Output, Cached: c.Cached - v.Cached, Bytes: c.Bytes - v.Bytes}
}

var errExcessDetails = errors.New("usage breakdown exceeds ledger")

// Reconcile against usage.json instead of guessing the model for calls made
// by an older Host, including after a rollback. Reject a mismatched backup.
func readDay(dir, day string, totals map[string]counts) ([]bucket, map[string]counts, error) {
	var rows []bucket
	err := readDetailFile(dir, day+".json", &rows)
	if os.IsNotExist(err) {
		return nil, totals, nil
	}
	if err != nil || len(rows) == 0 {
		return nil, nil, errors.New("cannot read usage breakdown")
	}
	for _, b := range rows {
		if b.Minute.Format(time.DateOnly) != day || !b.Minute.Equal(b.Minute.Truncate(time.Minute)) ||
			!b.usageKey.valid() || !b.counts.valid() {
			return nil, nil, errors.New("invalid usage breakdown")
		}
	}
	left, err := remainder(rows, totals)
	return rows, left, err
}

func remainder(rows []bucket, totals map[string]counts) (map[string]counts, error) {
	left := maps.Clone(totals)
	for _, b := range rows {
		c := left[b.Vendor].minus(b.counts)
		if c != (counts{}) && !c.valid() {
			return nil, errExcessDetails
		}
		left[b.Vendor] = c
	}
	return left, nil
}

func (l *ledger) saveDetails(current string) error {
	dir, err := detailDir(l.path, true)
	if err != nil {
		return err
	}
	var failed error
	for day, d := range l.details {
		if !d.loaded {
			// Until the first successful load, rows holds only pending deltas.
			before := maps.Clone(l.days[day])
			for _, b := range d.rows {
				before[b.Vendor] = before[b.Vendor].minus(b.counts)
			}
			rows, _, err := readDay(dir, day, before)
			if err != nil {
				failed = err
				continue
			}
			pending := d.rows
			d.rows, d.loaded = rows, true
			for _, b := range pending {
				d.add(b)
			}
		}
		if d.dirty {
			if err := saveJSON(filepath.Join(dir, day+".json"), d.rows); err != nil {
				failed = err
				continue
			}
			d.dirty = false
		}
		if day != current {
			delete(l.details, day)
		}
	}
	return failed
}
