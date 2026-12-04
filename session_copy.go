package astral

import (
	"bytes"
	"slices"
)

func copyPointerValue[T any](value *T) *T {
	if value == nil {
		return nil
	}
	owned := *value
	return &owned
}

func cloneToolCall(call ToolCall) ToolCall {
	call.Arguments = bytes.Clone(call.Arguments)
	call.Metadata = bytes.Clone(call.Metadata)
	return call
}

func cloneInvocation(inv Invocation) Invocation {
	inv.Call = cloneToolCall(inv.Call)
	inv.Binding = bytes.Clone(inv.Binding)
	return inv
}

func cloneContent(content []Content) []Content {
	out := slices.Clone(content)
	for i := range out {
		part := &out[i]
		part.Data = bytes.Clone(part.Data)
		part.Metadata = bytes.Clone(part.Metadata)
		if part.ToolCall != nil {
			call := cloneToolCall(*part.ToolCall)
			part.ToolCall = &call
		}
	}
	return out
}

func cloneToolRecord(tool ToolRecord) ToolRecord {
	tool.Invocation = cloneInvocation(tool.Invocation)
	tool.Decision = copyPointerValue(tool.Decision)
	tool.Control = copyPointerValue(tool.Control)
	if tool.Result != nil {
		result := *tool.Result
		result.Content = cloneContent(result.Content)
		result.Details = bytes.Clone(result.Details)
		tool.Result = &result
	}
	return tool
}

func cloneToolEntry(entry *Entry) *Entry {
	if entry == nil {
		return nil
	}
	// Stored checkpoints can contain an entry outside the usual tool-only
	// shape. Use the general copy so those payloads remain independently owned.
	if entry.Generation != nil || entry.Created != nil || entry.Configuration != nil || entry.Message != nil ||
		entry.Approval != nil || entry.Input != nil || entry.Compaction != nil || entry.Clear != nil || entry.Run != nil {
		return clone(entry)
	}
	out := *entry
	if entry.Tool != nil {
		tool := cloneToolRecord(*entry.Tool)
		out.Tool = &tool
	}
	out.Usage.CachedInputTokens = copyPointerValue(entry.Usage.CachedInputTokens)
	out.Usage.CacheWriteTokens = copyPointerValue(entry.Usage.CacheWriteTokens)
	out.Usage.ReasoningTokens = copyPointerValue(entry.Usage.ReasoningTokens)
	return &out
}

// Copy the tool payloads in the projection's already-owned maps.
func cloneProjectionToolPayloads(projection *Projection) {
	for id, call := range projection.PendingCalls {
		projection.PendingCalls[id] = cloneToolCall(call)
	}
	for id, tool := range projection.Unresolved {
		projection.Unresolved[id] = cloneToolRecord(tool)
	}
}

func clonePublicState(state RuntimeState) RuntimeState {
	state = cloneRuntimeState(state)
	cloneProjectionToolPayloads(&state.Branch)
	if state.Creation.Projection != nil {
		projection := cloneProjection(*state.Creation.Projection)
		cloneProjectionToolPayloads(&projection)
		state.Creation.Projection = &projection
	}
	state.LastRun = copyPointerValue(state.LastRun)
	for id, approval := range state.Approvals {
		approval.Request.Details = bytes.Clone(approval.Request.Details)
		approval.Decision = copyPointerValue(approval.Decision)
		state.Approvals[id] = approval
	}
	for id, tool := range state.Tools {
		state.Tools[id] = ToolState{
			Prepared: cloneToolEntry(tool.Prepared), Authorized: cloneToolEntry(tool.Authorized),
			Started: cloneToolEntry(tool.Started), Completed: cloneToolEntry(tool.Completed),
			Result: cloneToolEntry(tool.Result), Control: cloneToolEntry(tool.Control),
			Unresolved: cloneToolEntry(tool.Unresolved),
		}
	}
	return state
}

func cloneConfiguration(configuration Configuration) Configuration {
	configuration.Selection = clone(configuration.Selection)
	configuration.Tools = slices.Clone(configuration.Tools)
	for i := range configuration.Tools {
		configuration.Tools[i].Parameters = bytes.Clone(configuration.Tools[i].Parameters)
	}
	return configuration
}
