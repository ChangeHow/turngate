package gateway

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const activityFile = "activity.sqlite"

// Existing Hosts must still be able to read and extend usage.json and its
// minute files after a rollback. Only the new analysis cohorts live here.
// A bucket is a Host-local minute and a published billing key, never a device,
// session, tool call, request or individual response.
const activitySchema = `
CREATE TABLE progress (
  state INTEGER PRIMARY KEY CHECK (state = 1),
  usage INTEGER NOT NULL, tools INTEGER NOT NULL, timing INTEGER NOT NULL
) STRICT;
INSERT INTO progress VALUES (1, 0, 0, 0);
CREATE TABLE minutes (
  id INTEGER PRIMARY KEY, day TEXT NOT NULL, minute INTEGER NOT NULL,
  vendor TEXT NOT NULL, provider TEXT NOT NULL, plan TEXT NOT NULL, model TEXT NOT NULL, tier TEXT NOT NULL,
  calls INTEGER NOT NULL CHECK(calls > 0), timed INTEGER NOT NULL CHECK(timed BETWEEN 0 AND calls),
  UNIQUE(day, minute, vendor, provider, plan, model, tier)
) STRICT;
CREATE TABLE pending_tools (
  bucket INTEGER NOT NULL REFERENCES minutes(id),
  coverage TEXT NOT NULL CHECK(coverage IN ('complete','partial','unavailable','unsupported')),
  metric TEXT NOT NULL CHECK(metric IN ('requests','with_tools','multiple','calls')),
  tool INTEGER NOT NULL CHECK((metric='calls')=(tool>0)), n INTEGER NOT NULL CHECK(n > 0),
  PRIMARY KEY(bucket, coverage, metric, tool)
) STRICT, WITHOUT ROWID;
CREATE TABLE tools (
  bucket INTEGER NOT NULL REFERENCES minutes(id), coverage TEXT NOT NULL,
  metric TEXT NOT NULL, tool INTEGER NOT NULL, n INTEGER NOT NULL CHECK(n > 0),
  PRIMARY KEY(bucket, coverage, metric, tool)
) STRICT, WITHOUT ROWID;
CREATE TABLE pending_timing (
  day TEXT NOT NULL, vendor TEXT NOT NULL, millis INTEGER NOT NULL CHECK(millis >= 0),
  samples INTEGER NOT NULL CHECK(samples > 0),
  tokens INTEGER NOT NULL CHECK(tokens >= 0), micros INTEGER NOT NULL CHECK(micros >= 0),
  PRIMARY KEY(day, vendor, millis)
) STRICT, WITHOUT ROWID;
CREATE TABLE timing_export (day TEXT PRIMARY KEY, histogram BLOB NOT NULL) STRICT;
PRAGMA user_version = 1;`

type progress struct {
	Usage, Tools, Timing int64
}

func readProgress(db *sql.DB) (progress, error) {
	var p progress
	err := db.QueryRow("SELECT usage, tools, timing FROM progress WHERE state=1").Scan(&p.Usage, &p.Tools, &p.Timing)
	if err == nil && (p.Tools < 0 || p.Timing < 0 || p.Tools > p.Usage || p.Timing > p.Usage) {
		err = errors.New("invalid activity progress")
	}
	return p, err
}

func connectActivity(path string, write bool) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path}
	u.RawQuery = "mode=ro&_pragma=busy_timeout(100)"
	if write {
		u.RawQuery = "mode=rw&_pragma=busy_timeout(100)&_pragma=foreign_keys(ON)&_pragma=synchronous(FULL)"
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// A CLI reader can race the first POST. Publish a fully initialized, closed
// database without ever replacing an existing (possibly damaged) store.
func createActivity(path string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".activity-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Close(); err != nil {
		return err
	}
	db, err := connectActivity(f.Name(), true)
	if err != nil {
		return err
	}
	var mode string
	if db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode) != nil || mode != "wal" {
		db.Close()
		return errors.New("cannot initialize activity journal")
	}
	err = transaction(context.Background(), db, func(tx *sql.Tx) error {
		_, err := tx.Exec(activitySchema)
		return err
	})
	if err = errors.Join(err, db.Close()); err != nil {
		return err
	}
	if err := os.Link(f.Name(), path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func openActivity(dir string, write bool) (*sql.DB, error) {
	path, err := filepath.Abs(filepath.Join(dir, activityFile))
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) && write {
		if err = createActivity(path); err != nil {
			return nil, err
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, os.ErrPermission
	}
	db, err := connectActivity(path, write)
	if err != nil {
		return nil, err
	}
	var version int
	if db.QueryRow("PRAGMA user_version").Scan(&version) != nil || version != 1 {
		db.Close()
		return nil, errors.New("unsupported activity version")
	}
	if write {
		if _, err := db.Exec(categorySchema + reportTimingSchema); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

func transaction(ctx context.Context, db *sql.DB, apply func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := apply(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type minuteKey struct {
	Day    string
	Minute int64
	usageKey
}

type toolMetric struct {
	coverage, metric string
	tool             int
}

type activityDelta struct {
	calls, timed int64
	tools        map[toolMetric]int64
	labels       map[string]int64
	timing       map[int64]timeDelta
}

type timeDelta struct{ samples, tokens, micros int64 }

type activityBatch map[minuteKey]*activityDelta

func (batch activityBatch) add(s settlement) map[string]int64 {
	k := minuteKey{s.Minute.Format(time.DateOnly), s.Minute.Unix(), s.usageKey}
	d := batch[k]
	if d == nil {
		d = &activityDelta{tools: make(map[toolMetric]int64), timing: make(map[int64]timeDelta)}
		batch[k] = d
	}
	d.calls += s.Calls
	labels := d.addTools(s)
	if s.firstText > 0 {
		ms := s.firstText.Milliseconds()
		t := d.timing[ms]
		t.samples++
		if us := s.generation.Microseconds(); us > 0 && s.Measured > 0 && s.Output > 0 {
			t.tokens += s.Output
			t.micros += us
		}
		d.timing[ms] = t
		d.timed++
	}
	return labels
}

func (d *activityDelta) addTools(s settlement) map[string]int64 {
	result := toolResult{}
	if s.tools != nil {
		result = s.tools.aggregate()
	}
	coverage := "complete"
	switch {
	case !result.seen && s.Failures > 0:
		coverage = "unavailable"
	case s.tools == nil || !result.seen && !result.partial && !s.partial:
		coverage = "unsupported"
	case s.partial || result.partial:
		coverage = "partial"
	}
	d.tools[toolMetric{coverage, "requests", 0}] += s.Calls
	var n int64
	for class, count := range result.calls {
		d.tools[toolMetric{coverage, "calls", class}] += count
		n += count
	}
	if n > 0 {
		d.tools[toolMetric{coverage, "with_tools", 0}]++
	}
	if n > 1 {
		d.tools[toolMetric{coverage, "multiple", 0}]++
	}
	if coverage != "complete" || len(result.skills) == 0 {
		return nil
	}
	if d.labels == nil {
		d.labels = make(map[string]int64)
	}
	for label, count := range result.skills {
		d.labels[label] += count
	}
	return result.skills
}

// Only daily category digests and counts reach disk. The label dictionary
// lives in this Host process and is repopulated by subsequent calls.
const categorySchema = `CREATE TABLE IF NOT EXISTS categories (
 day TEXT NOT NULL, digest BLOB NOT NULL, n INTEGER NOT NULL DEFAULT 0,
 pending INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(day,digest)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS category_pending ON categories(day) WHERE pending>0;`

// Stage only aggregate counters. A committed intake can be drained after a
// crash without replaying a model request or saving an event log.
func (batch activityBatch) commit(ctx context.Context, db *sql.DB, sequence int64) error {
	return transaction(ctx, db, func(tx *sql.Tx) error {
		var previous int64
		if err := tx.QueryRow("SELECT usage FROM progress WHERE state=1").Scan(&previous); err != nil {
			return err
		}
		if previous == sequence {
			return nil // Lost COMMIT acknowledgement; this batch is already durable.
		}
		if previous != sequence-1 {
			return errors.New("activity sequence changed")
		}
		for k, d := range batch {
			for label, count := range d.labels {
				digest := sha256.Sum256([]byte(label))
				if _, err := tx.Exec(`INSERT INTO categories(day,digest,pending) VALUES (?,?,?)
					ON CONFLICT DO UPDATE SET pending=pending+excluded.pending`, k.Day, digest[:], count); err != nil {
					return err
				}
			}
			var id int64
			err := tx.QueryRow(`INSERT INTO minutes(day,minute,vendor,provider,plan,model,tier,calls,timed)
				VALUES (?,?,?,?,?,?,?,?,?) ON CONFLICT DO UPDATE SET calls=calls+excluded.calls,timed=timed+excluded.timed
				RETURNING id`, k.Day, k.Minute, k.Vendor, k.Provider, k.Plan, k.Model, k.Tier, d.calls, d.timed).Scan(&id)
			if err != nil {
				return err
			}
			for m, n := range d.tools {
				if _, err := tx.Exec(`INSERT INTO pending_tools VALUES (?,?,?,?,?)
					ON CONFLICT DO UPDATE SET n=n+excluded.n`, id, m.coverage, m.metric, m.tool, n); err != nil {
					return err
				}
			}
			for ms, t := range d.timing {
				if _, err := tx.Exec(`INSERT INTO pending_timing VALUES (?,?,?,?,?,?)
					ON CONFLICT DO UPDATE SET samples=samples+excluded.samples,tokens=tokens+excluded.tokens,
					micros=micros+excluded.micros`, k.Day, k.Vendor, ms, t.samples, t.tokens, t.micros); err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO report_timing VALUES (?,?,?,?,?,?,?,?)
					ON CONFLICT DO UPDATE SET samples=samples+excluded.samples,tokens=tokens+excluded.tokens,
					micros=micros+excluded.micros`, k.Day, k.Vendor, k.Model, k.Minute/900*900, ms, t.samples, t.tokens, t.micros); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec("DELETE FROM report_timing WHERE day<?", time.Now().AddDate(0, 0, -7).Format(time.DateOnly)); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE progress SET usage=? WHERE state=1", sequence)
		return err
	})
}

// Moving the counters and acknowledging them in one transaction makes a
// retry safe even if the previous COMMIT result was ambiguous.
func commitTools(ctx context.Context, db *sql.DB) error {
	return transaction(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			UPDATE categories SET n=n+pending,pending=0 WHERE pending>0;
			INSERT INTO tools SELECT * FROM pending_tools WHERE true
			ON CONFLICT DO UPDATE SET n=n+excluded.n;
			DELETE FROM pending_tools;
			UPDATE progress SET tools=usage WHERE state=1;`)
		return err
	})
}
