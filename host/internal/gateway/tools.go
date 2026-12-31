package gateway

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

// Observe borrows the current frame. Aggregate runs once after the request
// ends. Neither protocol reads tool arguments, results or input history.
type toolParser interface {
	observe(*responseFrame, string)
	aggregate() toolResult
}

const (
	maxToolItems = 128
	maxNameBytes = 64
)

type toolResult struct {
	seen, partial bool
	calls         map[int]int64
}

// Append only: the index is the stored category. Zero denotes a request
// metric. Never let arbitrary vendor strings or private MCP names reach disk.
var toolNames = [...]string{
	"", "other", "read", "glob", "grep", "shell", "bash", "patch", "apply_patch", "edit", "write",
	"question", "webfetch", "websearch", "skill", "subagent", "task", "todowrite", "execute",
}

func (r *toolResult) add(name string) {
	if name == "" || len(name) > maxNameBytes {
		r.partial = true
		return
	}
	if r.calls == nil {
		r.calls = make(map[int]int64)
	}
	class := slices.Index(toolNames[:], strings.TrimPrefix(name, "functions."))
	r.calls[max(1, class)]++
}

// An item can contain megabytes of arguments. Select only routing metadata
// and stop before building an unbounded list, even for a non-streaming reply.
type toolItem struct {
	Type, Name, Status string
	Index              *int
	Function           struct{ Name string }
}

func (r *toolResult) items(raw []byte, consume func(int, toolItem)) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('[') {
		r.partial = true
		return
	}
	for i := 0; dec.More(); i++ {
		var item toolItem
		if i >= maxToolItems || dec.Decode(&item) != nil {
			r.partial = true
			return
		}
		consume(i, item)
	}
}

func toolIndex(raw []byte, fallback int) int {
	if len(raw) == 0 {
		return fallback
	}
	var index *int
	if json.Unmarshal(raw, &index) != nil || index == nil || *index < 0 {
		return -1
	}
	return *index
}

type chatSlot struct{ choice, index int }
type chatName struct {
	parts   []string
	invalid bool
}

type chatTools struct {
	toolResult
	names     map[chatSlot]chatName
	finished  map[int]bool
	fragments int
}

func (t *chatTools) observe(e *responseFrame, _ string) {
	for i, c := range e.Choices {
		t.seen = true
		if len(c.Delta.Calls) == 0 && len(c.Message) == 0 && c.Finish != "tool_calls" {
			continue
		}
		choice := toolIndex(c.Index, i)
		if choice < 0 {
			t.partial = true
			continue
		}
		if t.finished[choice] {
			continue
		}
		if t.names == nil {
			t.names = make(map[chatSlot]chatName)
			t.finished = make(map[int]bool)
		}
		calls := c.Delta.Calls
		snapshot := len(c.Message) > 0 && !bytes.Equal(c.Message, []byte("null"))
		if snapshot {
			var m struct {
				Calls json.RawMessage `json:"tool_calls"`
			}
			if json.Unmarshal(c.Message, &m) != nil {
				t.partial = true
				continue
			}
			calls = m.Calls
		}
		before := len(t.names)
		t.items(calls, func(pos int, item toolItem) {
			if item.Index != nil {
				pos = *item.Index
			} else if !snapshot {
				// A stream can interleave parallel calls in any order.
				t.partial = true
				return
			}
			if pos < 0 {
				t.partial = true
				return
			}
			key := chatSlot{choice, pos}
			entry, exists := t.names[key]
			if entry.invalid || !exists && len(t.names) >= maxToolItems {
				t.partial = true
				return
			}
			name := item.Function.Name
			if item.Type != "" && item.Type != "function" || len(name) > maxNameBytes || name != "" && t.fragments >= 4*maxToolItems {
				// Once a fragment is lost, neither the prefix nor a later
				// suffix identifies a reliable tool.
				t.names[key] = chatName{invalid: true}
				t.partial = true
				return
			}
			if name != "" {
				if snapshot {
					entry.parts = nil
				}
				entry.parts = append(entry.parts, name)
				t.fragments++
			}
			t.names[key] = entry
		})
		if c.Finish == "tool_calls" || snapshot && len(t.names) > before && (c.Finish == "" || c.Finish == "stop") {
			if len(t.finished) >= maxToolItems {
				t.partial = true
				continue
			}
			t.finished[choice] = true
		}
	}
}

func (t *chatTools) aggregate() toolResult {
	r := t.toolResult
	observed := map[int]bool{}
	for slot, entry := range t.names {
		if entry.invalid || !t.finished[slot.choice] {
			r.partial = true
			continue
		}
		observed[slot.choice] = true
		r.add(strings.Join(entry.parts, ""))
	}
	if len(observed) < len(t.finished) {
		r.partial = true
	}
	return r
}

type responseCall struct {
	name          string
	done, invalid bool
}

type responsesTools struct {
	toolResult
	callsByIndex map[int]responseCall
}

func (t *responsesTools) item(index int, item toolItem, done bool) {
	switch item.Type {
	case "function_call", "custom_tool_call":
		t.track(index, item.Name, done && (item.Status == "" || item.Status == "completed"))
	case "message", "reasoning", "compaction":
	default:
		t.partial = true
	}
}

func (t *responsesTools) track(index int, name string, done bool) {
	if t.callsByIndex == nil {
		t.callsByIndex = make(map[int]responseCall)
	}
	prev, exists := t.callsByIndex[index]
	if index < 0 || !exists && len(t.callsByIndex) >= maxToolItems {
		t.partial = true
		return
	}
	if len(name) > maxNameBytes || name != "" && prev.name != "" && name != prev.name {
		t.callsByIndex[index] = responseCall{invalid: true}
		t.partial = true
		return
	}
	if name != "" {
		prev.name = name
	}
	prev.done = prev.done || done
	t.callsByIndex[index] = prev
}

func (t *responsesTools) observe(e *responseFrame, event string) {
	switch event {
	case "response.function_call_arguments.delta", "response.function_call_arguments.done",
		"response.custom_tool_call_input.delta", "response.custom_tool_call_input.done":
		// Keep only the slot. A later completed item may resolve it.
		t.seen = true
		t.track(toolIndex(e.OutputIndex, -1), "", false)
	case "response.output_item.added", "response.output_item.done":
		t.seen = true
		var item toolItem
		if json.Unmarshal(e.Item, &item) != nil {
			t.partial = true
			return
		}
		t.item(toolIndex(e.OutputIndex, -1), item, event == "response.output_item.done")
	case "response.completed", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		t.snapshot(e.Response.Output, event == "response.completed")
	case "", "message":
		t.snapshot(e.Output, e.Status == "completed" || e.Status == "")
	}
}

func (t *responsesTools) snapshot(output []byte, complete bool) {
	// A usage-only terminal frame tells us nothing about the output items.
	if len(output) == 0 || bytes.Equal(output, []byte("null")) {
		return
	}
	t.seen = true
	t.items(output, func(i int, item toolItem) {
		t.item(i, item, complete || item.Status == "completed")
	})
}

func (t *responsesTools) aggregate() toolResult {
	r := t.toolResult
	for _, call := range t.callsByIndex {
		if call.done && !call.invalid {
			r.add(call.name)
		} else {
			r.partial = true
		}
	}
	return r
}
