package gateway

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const batchSize = 64
const queueSize = 1024

type submission struct {
	settlement
	quota   *codexSnapshot
	model   *modelEvent
	receipt *receipt
}

type receipt struct {
	done    chan struct{}
	failure string
}

type modelEvent struct {
	end     time.Time
	group   billing
	outcome string
	status  int
	x       transfer
}

type analysisBatch struct {
	jobs   []submission
	saved  bool
	staged chan struct{}
}

// One usage writer and one ordered analysis consumer per serving generation.
// Only the consumer owns the database and unconfirmed aggregate maps. A failed
// checkpoint may resume the same generation, including its backlog.
type ledgerWriter struct {
	mu    sync.Mutex
	queue chan submission
	last  <-chan struct{}
	done  chan struct{}
	err   error

	db            *sql.DB
	sequence      int64
	saving        activityBatch
	pending       activityBatch
	awaitingUsage bool
	tools, timing bool
	events        *events
}

func (l *ledger) startWriter() {
	w := &l.writer
	if w.queue != nil {
		return
	}
	previous := w.done
	w.queue, w.done = make(chan submission, queueSize), make(chan struct{})
	go func(queue <-chan submission, done chan<- struct{}) {
		// After a timed-out checkpoint, only the consumer waits for its predecessor.
		if previous != nil {
			<-previous
		}
		l.writeLoop(queue, done)
	}(w.queue, w.done)
}

// RecoverAnalysis is for the initial serving process only. A preflight
// worker must not open the database for writing or start a timer.
func (g *gateway) RecoverAnalysis() {
	l := g.stats
	if _, err := os.Lstat(filepath.Join(l.path+".d", activityFile)); os.IsNotExist(err) {
		return
	}
	l.writer.mu.Lock()
	defer l.writer.mu.Unlock()
	l.startWriter()
}

func (l *ledger) enqueue(job submission) *receipt {
	l.writer.mu.Lock()
	defer l.writer.mu.Unlock()
	l.startWriter()
	job.receipt = &receipt{done: make(chan struct{})}
	select {
	case l.writer.queue <- job:
		l.writer.last = job.receipt.done
		return job.receipt
	default:
		return nil
	}
}

// A report can wait for its snapshot without holding up any model POST.
func (l *ledger) catchUp(ctx context.Context) bool {
	l.writer.mu.Lock()
	last := l.writer.last
	l.writer.mu.Unlock()
	if last == nil {
		return true
	}
	select {
	case <-last:
		return true
	case <-ctx.Done():
		return false
	}
}

// Called behind the admission barrier. A successful return leaves no timer,
// database handle or old-generation callback that could mutate the ledger.
func (l *ledger) drain(ctx context.Context) error {
	w := &l.writer
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.done == nil {
		return nil
	}
	if w.queue == nil {
		select {
		case <-w.done:
			if w.err == nil {
				w.done = nil
				return nil
			}
			l.startWriter()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	close(w.queue)
	w.queue = nil
	select {
	case <-w.done:
		if w.err == nil {
			w.done = nil
		}
		return w.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *ledger) writeLoop(queue <-chan submission, done chan<- struct{}) {
	// Slow analysis can delay the writer, never the model handler.
	analysis := make(chan analysisBatch, 8)
	go l.analyze(analysis, done)
	defer close(analysis)
	for first := range queue {
		// Never hold the first settlement for a timer or another POST.
		n := 1 + min(len(queue), batchSize-1)
		batch := make([]submission, 0, n)
		var quotas []submission
		for i := 0; i < n; i++ {
			job := first
			if i > 0 {
				job = <-queue
			}
			if job.quota != nil {
				quotas = append(quotas, job)
			} else {
				batch = append(batch, job)
			}
		}
		if len(quotas) > 0 {
			// Only the most recent successful observation is displayed.
			dir, err := detailDir(l.path, true)
			if err != nil || saveJSON(filepath.Join(dir, "codex.json"), quotas[len(quotas)-1].quota) != nil {
				l.writer.events.add("quota_snapshot_failed", "gpt", 0, 0)
			}
		}
		var staged chan struct{}
		var failure string
		if len(batch) > 0 {
			staged = make(chan struct{})
			l.Lock()
			failure = l.saveUsage(batch)
			l.staged = staged
			l.Unlock()
		}
		for i, job := range batch {
			if m := job.model; m != nil {
				m.x.persist = time.Since(m.end)
				if failure != "" {
					l.writer.events.add(failure, m.group.Vendor, 0, m.x.persist)
				}
				l.writer.events.model(m.outcome, m.status, m.group, m.end.Sub(m.x.start), job.bucket.counts, &m.x)
				batch[i].model = nil
			}
			job.receipt.failure = failure
			close(job.receipt.done)
		}
		for _, job := range quotas {
			close(job.receipt.done)
		}
		if len(batch) > 0 {
			// A crash between this receipt and intake is visible as untracked.
			analysis <- analysisBatch{batch, failure == "", staged}
		}
	}
}

func (l *ledger) analyze(queue <-chan analysisBatch, done chan<- struct{}) {
	defer close(done)
	w := &l.writer
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var n int
	if _, err := os.Lstat(filepath.Join(l.path+".d", activityFile)); !os.IsNotExist(err) {
		w.tools, w.timing = true, true
	}
	for {
		select {
		case <-tick.C:
			l.flushAnalysis()
			n = 0
		case batch, ok := <-queue:
			if !ok {
				w.err = l.flushAnalysis()
				if w.db != nil {
					if w.db.Close() != nil {
						w.err = errors.New("cannot close activity store")
					}
					w.db = nil
				}
				return
			}
			l.accept(batch)
			n += len(batch.jobs)
			if n >= batchSize {
				l.flushAnalysis()
				n = 0
			}
		}
	}
}

func (l *ledger) accept(batch analysisBatch) {
	defer close(batch.staged)
	w := &l.writer
	// A successful absolute save includes all earlier unsaved usage.
	w.awaitingUsage = !batch.saved
	if w.pending == nil {
		w.pending = make(activityBatch)
	}
	for _, job := range batch.jobs {
		if labels := w.pending.add(job.settlement); len(labels) > 0 {
			l.Lock()
			if l.skillLabels == nil {
				l.skillLabels = make(map[[32]byte]string)
			}
			for label := range labels {
				if len(l.skillLabels) < maxSkillLabels {
					l.skillLabels[sha256.Sum256([]byte(label))] = label
				}
			}
			l.Unlock()
		}
	}
	if batch.saved && (w.open(l.path) != nil || w.stage() != nil) {
		w.report("usage_activity_failed")
	}
}

func (w *ledgerWriter) report(event string) {
	if w.events != nil {
		w.events.add(event, "", 0, 0)
	}
}

func (w *ledgerWriter) open(path string) error {
	dir, err := detailDir(path, false)
	if err != nil {
		return err
	}
	if w.db == nil {
		db, err := openActivity(dir, true)
		if err != nil {
			return err
		}
		p, err := readProgress(db)
		if err != nil {
			db.Close()
			return err
		}
		if w.saving == nil {
			w.sequence = p.Usage
		}
		w.db = db
	}
	return nil
}

func (w *ledgerWriter) stage() error {
	for w.saving != nil || len(w.pending) > 0 {
		if w.saving == nil {
			w.saving, w.pending = w.pending, nil
		}
		if err := w.saving.commit(context.Background(), w.db, w.sequence+1); err != nil {
			return err
		}
		w.sequence++
		w.saving = nil
		w.tools, w.timing = true, true
	}
	return nil
}

func (l *ledger) flushAnalysis() error {
	w := &l.writer
	if !w.tools && !w.timing && w.pending == nil && w.saving == nil {
		return nil
	}
	if w.awaitingUsage && !w.tools && !w.timing {
		// Never create an analysis store ahead of the first durable ledger.
		return errors.New("usage not saved")
	}
	if w.open(l.path) != nil {
		w.report("usage_activity_failed")
		return errors.New("activity store unavailable")
	}
	// A failed new intake must not starve either consumer of previously
	// accepted batches. Never stage deltas ahead of their usage receipts.
	unconfirmed := w.awaitingUsage || w.stage() != nil
	if unconfirmed {
		w.report("usage_activity_failed")
	}
	ctx := context.Background()
	if w.tools {
		w.tools = commitTools(ctx, w.db) != nil
		if w.tools {
			w.report("usage_tools_failed")
		}
	}
	if w.timing {
		// Serialize the legacy file replacement with weekly snapshots.
		l.timingMu.Lock()
		w.timing = commitTiming(ctx, w.db, l.path+".d") != nil
		l.timingMu.Unlock()
		if w.timing {
			w.report("usage_timing_failed")
		}
	}
	if unconfirmed || w.tools || w.timing {
		return errors.New("activity batch not saved")
	}
	return nil
}
