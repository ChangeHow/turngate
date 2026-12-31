package gateway

import (
	"bytes"
	"cmp"
	"encoding/json"
	"net/http"
	"time"
)

// One observer per submitted POST. Only the synchronous protocol decision
// affects forwarding; the completed observation owns no request/response bytes.
type observation struct {
	group   billing
	stream  *transfer
	custom  observeUsage
	tools   toolParser
	invalid bool
}

type observeUsage func(data []byte, event string, c *counts) responseState

// Optional tool fields are decoded separately so a bad tool cannot invalidate
// a usage snapshot or change how a terminal event is forwarded.
type responseFrame struct {
	Type, Status string
	Delta        json.RawMessage
	Arguments    argumentFragment
	Error        *struct{}
	Usage        json.RawMessage
	Plan         json.RawMessage `json:"plan_type"`
	OutputIndex  json.RawMessage `json:"output_index"`
	Item, Output json.RawMessage
	Choices      []struct {
		Index json.RawMessage
		Delta struct {
			Content json.RawMessage
			Calls   json.RawMessage `json:"tool_calls"`
		}
		Message json.RawMessage
		Finish  string `json:"finish_reason"`
	}
	Response struct {
		Usage, Output json.RawMessage
	}
}

func (r *routing) begin(p *plan, id, tier string, req *http.Request, x *transfer) *observation {
	o := &observation{group: r.billingFor(p, id, tier, req), stream: x, custom: p.observe}
	switch p.protocol {
	case "/responses":
		o.tools = &responsesTools{}
	case "/chat/completions":
		o.tools = &chatTools{}
	}
	return o
}

func (o *observation) Observe(data []byte, name string, c *counts) responseState {
	var frame responseFrame
	b := bytes.TrimSpace(data)
	if len(b) == 0 || b[0] != '{' || json.Unmarshal(b, &frame) != nil {
		o.invalid = true
	} else {
		event := cmp.Or(frame.Type, name)
		if o.group.Provider == "codex" && event == "codex.rate_limits" {
			var plan string
			if json.Unmarshal(frame.Plan, &plan) == nil {
				o.group.reportedPlan(plan, "event")
			}
		}
		if o.tools != nil {
			o.tools.observe(&frame, event)
		}
		if o.custom == nil {
			return o.stream.observeFrame(&frame, name, c)
		}
	}
	if o.custom != nil {
		return o.custom(data, name, c)
	}
	return responseInvalid
}

// Only bounded, independently owned metadata crosses into the writer.
type settlement struct {
	bucket
	firstText, generation time.Duration
	tools                 toolParser
	partial               bool
}

func (o *observation) Finish(end time.Time, usage counts) settlement {
	s := settlement{
		bucket: bucket{end.Truncate(time.Minute), o.group.usageKey, usage},
		tools:  o.tools, partial: o.invalid || o.stream.skipped || usage.Failures != 0,
	}
	if usage.Failures == 0 && o.stream.firstText > 0 {
		s.firstText = o.stream.firstText
		s.generation = end.Sub(o.stream.start) - s.firstText
	}
	return s
}
