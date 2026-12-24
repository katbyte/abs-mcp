package tools

import (
	"context"
	"encoding/json"

	mcpregistry "github.com/katbyte/go-kt/mcp/registry"
)

// sayBeforeAsk is a tool's say over one call before the person is asked about it: the call as the registry reads it, given back as it should be.
type sayBeforeAsk = func(context.Context, mcpregistry.AskedCall) (mcpregistry.AskedCall, error)

// beforeAsk gives a tool, already added, its own say over one call before the person is asked about it (--ask).
func (r *registry) beforeAsk(tool string, say sayBeforeAsk) {
	r.queued()
	r.asked[tool] = say
}

// embedAsked has tagging a book's files asked about, and stopping a merge: only a merge into one m4b waits for confirm.
func embedAsked(_ context.Context, call mcpregistry.AskedCall) (mcpregistry.AskedCall, error) {
	var sent struct {
		M4B    bool `json:"m4b"`
		Cancel bool `json:"cancel"`
	}
	call.Preview = call.Preview && json.Unmarshal(call.Arguments, &sent) == nil && sent.M4B && !sent.Cancel

	return call, nil
}

// renameAsked has a rename, a split or a move asked about: only dropping a value waits for confirm.
func renameAsked(_ context.Context, call mcpregistry.AskedCall) (mcpregistry.AskedCall, error) {
	var sent struct {
		Remove bool `json:"remove"`
	}
	call.Preview = call.Preview && json.Unmarshal(call.Arguments, &sent) == nil && sent.Remove

	return call, nil
}
