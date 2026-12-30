package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const maxObservedBody = 32 << 20

type counts struct{ Calls, Failures, Interrupted, Measured, Input, Output, Cached, Bytes int64 }
type ledger struct {
	sync.Mutex
	path    string
	days    map[string]map[string]counts
	details map[string]*detailDay
	unsaved bool
}

// The Host and CLI surface these errors directly. Keep paths and file
// contents out of them, including failures from the filesystem and decoder.
func openLedger(path string) (*ledger, error) {
	if path == "" {
		path = ".state/usage.json"
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, errors.New("usage directory unavailable")
	}
	return readLedger(path)
}

func readLedger(path string) (*ledger, error) {
	dates, detailErr := detailDates(path)
	l := &ledger{path: path, days: map[string]map[string]counts{}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		// A quota refresh can create the directory before the first call.
		// Do not initialize an empty ledger if history could be missing.
		if detailErr != nil {
			return nil, errors.New("cannot check private usage directory for existing history")
		}
		if len(dates) != 0 {
			return nil, errors.New("missing usage ledger for existing daily aggregates")
		}
		return l, nil
	}
	if err != nil {
		return nil, errors.New("cannot read saved usage")
	}
	// Refuse unknown fields or impossible totals before a later write could
	// silently replace incompatible or damaged history with a partial ledger.
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&l.days) != nil || l.days == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid usage ledger")
	}
	// Existing totals remain available if the private directory is offline.
	// A visible day missing from a partial restore must never be reset.
	for _, day := range dates {
		if l.days[day] == nil {
			return nil, errors.New("usage breakdown has a date missing from the ledger")
		}
	}
	for day, vendors := range l.days {
		if _, err := time.Parse(time.DateOnly, day); err != nil || vendors == nil {
			return nil, errors.New("invalid usage day")
		}
		for vendor, c := range vendors {
			if vendor == "" || !c.valid() {
				return nil, errors.New("invalid usage counts")
			}
		}
	}
	return l, nil
}

func (c counts) valid() bool {
	return c.Calls > 0 && c.Measured >= 0 && c.Measured <= c.Calls &&
		c.Interrupted >= 0 && c.Interrupted <= c.Failures && c.Failures <= c.Calls &&
		c.Cached >= 0 && c.Cached <= c.Input && c.Output >= 0 && c.Bytes >= 0
}

func today() string { return time.Now().Format(time.DateOnly) }

func (l *ledger) snapshot(delta bool) []byte {
	l.Lock()
	defer l.Unlock()
	day := today()
	days := l.days
	if delta {
		rows := days[day]
		if rows == nil {
			rows = map[string]counts{}
		}
		days = map[string]map[string]counts{day: rows}
	}
	var b bytes.Buffer
	json.NewEncoder(&b).Encode(map[string]any{"today": day, "days": days, "unsaved": l.unsaved})
	return b.Bytes()
}

func (l *ledger) writeUsage(w http.ResponseWriter, delta, compress bool) {
	w.Header().Set("Content-Type", "application/json")
	if !delta {
		w.Header().Set("Turngate-Usage-Delta", "today")
		w.Header().Set("Vary", "Accept-Encoding")
	}
	// Never hold the ledger lock for compression or a slow consumer. Only
	// compress aggregate history for a reader that explicitly opted in.
	b := l.snapshot(delta)
	if !delta && compress && len(b) >= 4096 {
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		z.Write(b)
		z.Close()
		return
	}
	w.Write(b)
}

func (l *ledger) record(at time.Time, key usageKey, c counts, stream ...*transfer) string {
	l.Lock()
	defer l.Unlock()
	day := at.Format(time.DateOnly)
	if l.days[day] == nil {
		l.days[day] = map[string]counts{}
	}
	l.days[day][key.Vendor] = l.days[day][key.Vendor].plus(c)
	l.addDetail(day, bucket{at.Truncate(time.Minute), key, c})
	// Commit the backwards-compatible totals first. A crash between renames
	// can leave unattributed usage, never extra calls in a breakdown.
	l.unsaved = true
	if saveJSON(l.path, l.days) != nil {
		return "usage_totals_failed"
	}
	if l.saveDetails(day) != nil {
		return "usage_details_failed"
	}
	l.unsaved = false
	if len(stream) > 0 && stream[0].firstText > 0 && c.Failures == 0 {
		if err := l.recordTiming(day, key.Vendor, c, stream[0], at); err != nil {
			return "usage_timing_failed"
		}
	}
	return ""
}

func (v counts) plus(c counts) counts {
	v.Calls += c.Calls
	v.Failures += c.Failures
	v.Interrupted += c.Interrupted
	v.Input += c.Input
	v.Output += c.Output
	v.Cached += c.Cached
	v.Measured += c.Measured
	v.Bytes += c.Bytes
	return v
}

func saveJSON(path string, data any) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".usage-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(data); err != nil {
		f.Close()
		return err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

type tokens struct {
	In           *int64 `json:"input_tokens"`
	Out          *int64 `json:"output_tokens"`
	Prompt       *int64 `json:"prompt_tokens"`
	Completion   *int64 `json:"completion_tokens"`
	Hit          *int64 `json:"prompt_cache_hit_tokens"`
	InputDetails struct {
		Cached *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	PromptDetails struct {
		Cached *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type responseState uint8

const (
	responseInvalid responseState = iota
	responseOpen
	responseComplete
	responseFailed
)

func terminalEvent(name string) responseState {
	switch name {
	case "response.completed":
		return responseComplete
	case "error", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		return responseFailed
	default:
		return responseOpen
	}
}

// observeUsage inspects one full JSON payload without changing forwarded
// bytes. It may replace the token snapshot or flag a model failure before
// delivery ends. Calls and Bytes belong to the request handler.
type observeUsage func(data []byte, event string, c *counts) responseState

func (x *transfer) observeModelUsage(data []byte, name string, c *counts) responseState {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return responseInvalid
	}
	var e struct {
		Type, Status string
		Delta        json.RawMessage
		Error        *struct{}
		Usage        json.RawMessage
		Choices      []struct {
			Delta  struct{ Content json.RawMessage }
			Finish string `json:"finish_reason"`
		}
		Response struct {
			Usage json.RawMessage
		}
	}
	if json.Unmarshal(data, &e) != nil {
		return responseInvalid
	}
	if x.firstText == 0 && !x.start.IsZero() {
		text := func(b []byte) bool { return len(b) > 2 && b[0] == '"' }
		if (e.Type == "response.output_text.delta" || name == "response.output_text.delta") && text(e.Delta) {
			x.firstText = time.Since(x.start)
		}
		for _, choice := range e.Choices {
			if text(choice.Delta.Content) {
				x.firstText = time.Since(x.start)
				break
			}
		}
	}
	state := terminalEvent(e.Type)
	if name == "error" || state == responseOpen {
		state = terminalEvent(name)
	}
	switch e.Status {
	case "failed", "incomplete", "cancelled", "canceled":
		state = responseFailed
	}
	if e.Error != nil {
		state = responseFailed
	}
	if e.Status == "cancelled" || e.Status == "canceled" || e.Type == "response.cancelled" ||
		e.Type == "response.canceled" || name == "response.cancelled" || name == "response.canceled" {
		c.Interrupted = 1
	}
	// A choice can fail before a separate usage frame and [DONE]. Keep
	// observing the stream without letting a clean EOF erase the failure.
	for _, choice := range e.Choices {
		switch choice.Finish {
		case "network_error", "insufficient_system_resource", "aborted":
			c.Failures, c.Interrupted = 1, 1
		case "content_filter", "sensitive", "model_context_window_exceeded":
			c.Failures = 1
		}
	}
	// Responses deltas can contain tool arguments and other partial objects.
	// Only terminal Responses events carry authoritative usage.
	if (e.Type == "" && (name == "" || name == "message")) || state != responseOpen {
		x.measure(e.Usage, c)
		if state != responseOpen {
			x.measure(e.Response.Usage, c)
		}
	}
	return state
}

func (x *transfer) measure(data json.RawMessage, c *counts) {
	if len(data) == 0 {
		return
	}
	var u tokens
	if json.Unmarshal(data, &u) != nil {
		return
	}
	in, out, cached := u.In, u.Out, u.InputDetails.Cached
	if in == nil || out == nil {
		in, out, cached = u.Prompt, u.Completion, u.Hit
		if cached == nil {
			cached = u.PromptDetails.Cached
		}
	}
	if in == nil || out == nil || *in < 0 || *out < 0 {
		return
	}
	// Usage describes the whole request. Repeated snapshots replace each other.
	c.Measured, c.Input, c.Output, c.Cached = 1, *in, *out, 0
	x.cacheReported = cached != nil && *cached >= 0 && *cached <= *in
	if x.cacheReported {
		c.Cached = *cached
	}
}

func (x *transfer) writeChunk(w http.ResponseWriter, flush *http.ResponseController, b []byte) bool {
	start := time.Now()
	n, err := w.Write(b)
	if flush != nil && err == nil && n == len(b) {
		err = flush.Flush()
		if errors.Is(err, http.ErrNotSupported) {
			err = nil
		}
	}
	end := time.Now()
	x.write += end.Sub(start)
	x.maxWrite = max(x.maxWrite, end.Sub(start))
	x.sent += int64(n)
	if err != nil || n != len(b) {
		x.stage = "write"
		return false
	}
	if n > 0 && x.first == 0 {
		x.first = end.Sub(x.start)
	}
	return true
}

// forward reports whether the response was delivered through a protocol
// terminal event (or a complete non-streaming body). Vendor-declared failures
// can be delivered successfully; counts records the model request's outcome.
func (x *transfer) forward(w http.ResponseWriter, body io.Reader, sse bool, c *counts, observe observeUsage) (delivered bool) {
	c.Failures = 0
	defer func() {
		if !delivered {
			c.Failures = 1
		}
	}()
	if observe == nil {
		observe = x.observeModelUsage
	}
	x.stage = "read"
	if !sse {
		at := time.Now()
		b, err := io.ReadAll(io.LimitReader(body, maxObservedBody+1))
		x.maxRead = time.Since(at)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				x.stage = "read_timeout"
			}
			return false
		}
		if len(b) > maxObservedBody {
			x.stage = "body_limit"
			return false
		}
		state := observe(b, "", c)
		if !x.writeChunk(w, nil, b) {
			return false
		}
		x.stage = "complete"
		if state == responseInvalid {
			x.stage = "invalid_response"
		}
		if state == responseInvalid || state == responseFailed {
			c.Failures = 1
		}
		return true
	}
	var buf [32 << 10]byte
	stream := eventStream{counts: c, observe: observe, firstLine: true, state: responseOpen}
	controller := http.NewResponseController(w)
	for {
		at := time.Now()
		n, err := body.Read(buf[:])
		x.maxRead = max(x.maxRead, time.Since(at))
		if n > 0 {
			chunk := buf[:n]
			ok := x.writeChunk(w, controller, chunk)
			// Vendor-reported usage is still valid if the device has gone away.
			stream.consume(chunk)
			if !ok {
				return false
			}
			if x.firstEvent == 0 && stream.seenEvent {
				x.firstEvent = time.Since(x.start)
			}
		}
		if err == nil {
			continue
		}
		switch {
		case err == io.EOF && stream.state == responseOpen:
			x.stage = "missing_terminal"
			return false
		case err == io.EOF:
			x.stage = "terminal"
		case errors.Is(err, io.ErrUnexpectedEOF) && stream.state != responseOpen:
			// The terminal SSE event was already flushed. Losing the end
			// of the upstream HTTP framing must not abort the reader.
			x.stage = "terminal_unexpected_eof"
		case errors.Is(err, context.Canceled) && stream.state != responseOpen:
			// Native readers can stop at the terminal event before HTTP EOF.
			// Preserve the vendor outcome only after a successful flush.
			x.stage = "terminal_canceled"
		default:
			if errors.Is(err, context.DeadlineExceeded) {
				x.stage = "read_timeout"
			}
			return false
		}
		if stream.state == responseFailed {
			c.Failures = 1
		}
		return true
	}
}

type eventStream struct {
	counts            *counts
	observe           observeUsage
	line, data        []byte
	name              string
	firstLine, skipLF bool
	hasData, overflow bool
	seenEvent         bool
	state             responseState
}

func (s *eventStream) consume(p []byte) {
	for len(p) > 0 && s.state == responseOpen {
		if s.skipLF {
			s.skipLF = false
			if p[0] == '\n' {
				p = p[1:]
				continue
			}
		}
		end := bytes.IndexAny(p, "\r\n")
		if end < 0 {
			s.appendLine(p)
			return
		}
		line := p[:end]
		if len(s.line) != 0 {
			s.appendLine(line)
			line = s.line
		}
		s.consumeLine(line)
		if cap(s.line) > 64<<10 {
			s.line = nil
		}
		s.line = s.line[:0]
		s.skipLF = p[end] == '\r'
		p = p[end+1:]
	}
}

func (s *eventStream) appendLine(p []byte) {
	if len(p) > maxObservedBody-len(s.line) {
		s.overflow = true
		return
	}
	s.line = append(s.line, p...)
}

func (s *eventStream) consumeLine(line []byte) {
	if s.firstLine {
		s.firstLine = false
		line = bytes.TrimPrefix(line, []byte("\ufeff"))
	}
	if len(line) == 0 {
		s.dispatch()
		return
	}
	field, value, _ := bytes.Cut(line, []byte(":"))
	value = bytes.TrimPrefix(value, []byte(" "))
	switch string(field) {
	case "data":
		if len(value) >= maxObservedBody-len(s.data) {
			s.overflow = true
		}
		s.hasData = true
		if !s.overflow {
			s.data = append(s.data, value...)
			s.data = append(s.data, '\n')
		}
	case "event":
		s.name = ""
		if len(value) <= 256 {
			s.name = string(value)
		}
	}
}

func (s *eventStream) dispatch() {
	if s.hasData {
		s.seenEvent = true
		named := terminalEvent(s.name)
		switch {
		case s.overflow:
			// Observation is bounded even when the intact frame is much
			// larger. An explicit SSE event name can still mark its end.
			s.state = named
		case bytes.Equal(bytes.TrimSpace(s.data), []byte("[DONE]")):
			s.state = responseComplete
		default:
			observed := s.observe(s.data, s.name, s.counts)
			if named == responseFailed || observed == responseFailed {
				s.state = responseFailed
			} else if observed == responseComplete || (named == responseComplete && observed != responseInvalid) {
				s.state = responseComplete
			}
		}
	}
	if cap(s.data) > 64<<10 {
		s.data = nil
	}
	s.data = s.data[:0]
	s.name, s.hasData, s.overflow = "", false, false
}
