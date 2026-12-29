package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ChangeHow/turngate/host/internal/diagnostics"
)

const maxObservedBody = 32 << 20

type counts struct{ Calls, Failures, Interrupted, Measured, Input, Output, Cached, Bytes int64 }
type ledger struct {
	sync.Mutex
	path    string
	days    map[string]map[string]counts
	unsaved bool
}

func openLedger(path string) (*ledger, error) {
	if path == "" {
		path = ".state/usage.json"
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	return readLedger(path)
}

func readLedger(path string) (*ledger, error) {
	l := &ledger{path: path, days: map[string]map[string]counts{}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	// Refuse unknown fields or impossible totals before a later write could
	// silently replace incompatible or damaged history with a partial ledger.
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&l.days) != nil || l.days == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid usage ledger")
	}
	for day, vendors := range l.days {
		if _, err := time.Parse(time.DateOnly, day); err != nil || vendors == nil {
			return nil, errors.New("invalid usage day")
		}
		for vendor, c := range vendors {
			if vendor == "" || c.Calls < 1 || c.Measured < 0 || c.Measured > c.Calls ||
				c.Interrupted < 0 || c.Interrupted > c.Failures || c.Failures > c.Calls ||
				c.Cached < 0 || c.Cached > c.Input || c.Output < 0 || c.Bytes < 0 {
				return nil, errors.New("invalid usage counts")
			}
		}
	}
	return l, nil
}

func today() string { return time.Now().Format(time.DateOnly) }
func (l *ledger) snapshot() any {
	l.Lock()
	defer l.Unlock()
	b, _ := json.Marshal(map[string]any{"today": today(), "days": l.days, "unsaved": l.unsaved})
	return json.RawMessage(b)
}
func (l *ledger) record(id string, c counts) {
	l.Lock()
	defer l.Unlock()
	day := today()
	if l.days[day] == nil {
		l.days[day] = map[string]counts{}
	}
	l.days[day][id] = l.days[day][id].plus(c)
	l.unsaved = l.persist() != nil
	if l.unsaved {
		diagnostics.Log.Print("usage persistence failed")
	}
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

func (l *ledger) persist() error {
	dir := filepath.Dir(l.path)
	f, err := os.CreateTemp(dir, ".usage-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(l.days); err != nil {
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
	if err := os.Rename(f.Name(), l.path); err != nil {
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

func observeModelUsage(data []byte, name string, c *counts) responseState {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return responseInvalid
	}
	var e struct {
		Type, Status string
		Error        *struct{}
		Usage        json.RawMessage
		Choices      []struct {
			Finish string `json:"finish_reason"`
		}
		Response struct {
			Usage json.RawMessage
		}
	}
	if json.Unmarshal(data, &e) != nil {
		return responseInvalid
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
		c.measure(e.Usage)
		if state != responseOpen {
			c.measure(e.Response.Usage)
		}
	}
	return state
}

func (c *counts) measure(data json.RawMessage) {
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
	if cached != nil && *cached >= 0 && *cached <= *in {
		c.Cached = *cached
	}
}

// forward reports whether the response was delivered through a protocol
// terminal event (or a complete non-streaming body). Vendor-declared failures
// can be delivered successfully; counts records the model request's outcome.
// The optional observer replaces the default model usage parser.
func forward(w http.ResponseWriter, body io.Reader, sse bool, c *counts, observers ...observeUsage) (delivered bool) {
	c.Failures = 0
	defer func() {
		if !delivered {
			c.Failures = 1
		}
	}()
	observe := observeModelUsage
	if len(observers) != 0 && observers[0] != nil {
		observe = observers[0]
	}
	if !sse {
		b, err := io.ReadAll(io.LimitReader(body, maxObservedBody+1))
		if err != nil || len(b) > maxObservedBody {
			return false
		}
		state := observe(b, "", c)
		n, err := w.Write(b)
		if err != nil || n != len(b) {
			return false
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
		n, err := body.Read(buf[:])
		if n > 0 {
			chunk := buf[:n]
			written, writeErr := w.Write(chunk)
			if writeErr == nil && written == n {
				writeErr = controller.Flush()
				if errors.Is(writeErr, http.ErrNotSupported) {
					writeErr = nil
				}
			}
			// Vendor-reported usage is still valid if the device has gone away.
			stream.consume(chunk)
			if writeErr != nil || written != n {
				return false
			}
		}
		if err != nil {
			if err != io.EOF || stream.state == responseOpen {
				return false
			}
			if stream.state == responseFailed {
				c.Failures = 1
			}
			return true
		}
	}
}

type eventStream struct {
	counts            *counts
	observe           observeUsage
	line, data        []byte
	name              string
	firstLine, skipLF bool
	hasData, overflow bool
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
