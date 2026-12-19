package astral

import (
	"context"
	"fmt"
)

// Reject the whole batch before any binding, approval, or execution, including
// on recovery. The model receives one matching error for every call.
func batchRejection(message Message, calls []ToolCall, tools map[string]ToolDefinition) *ToolResult {
	for _, call := range calls {
		d := tools[call.Name]
		if (d.Exclusive || d.MayEndRun) && len(calls) != 1 {
			text := fmt.Sprintf("Tool %q must be called alone.\nNo tools ran.", call.Name)
			result := toolFailure("invalid_tool_batch", text, OutcomeNotExecuted)
			return &result
		}
		if d.MayEndRun || nativeHandoff(d) {
			for _, part := range message.Content {
				if part.Type != "tool_call" && part.Type != "reasoning" {
					text := fmt.Sprintf("Tool %q permits only its call and optional reasoning.\nNo tools ran.", call.Name)
					result := toolFailure("invalid_tool_batch", text, OutcomeNotExecuted)
					return &result
				}
			}
		}
	}
	return nil
}

// No tool ran. Commit the short protocol errors together, without resolving a
// model and measuring the same batch once per call. Admission still enforces
// the history byte limit and the next request checks the full model budget.
func (s *Session) rejectBatch(ctx context.Context, run *Run, assistant Frame, calls []ToolCall, result *ToolResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := make([]Entry, 0, len(calls))
	for _, call := range calls {
		state := s.toolStateLocked(assistant.ID, call.ID)
		if state.result != nil {
			if state.result.Tool.NeedsResolution {
				return &UnknownOutcomeError{ExecutionID: state.result.Tool.Invocation.ExecutionID}
			}
			continue
		}
		if state != (toolState{}) {
			// A rejected batch cannot have reached preparation or dispatch.
			return ErrCorrupt
		}
		inv := Invocation{SessionID: s.id, RunID: run.id, TurnID: assistant.TurnID, AssistantID: assistant.ID, ExecutionID: newID(), Call: call}
		entries = append(entries, Entry{Kind: EntryToolResult, RunID: run.id, TurnID: assistant.TurnID, Tool: &ToolRecord{Invocation: inv, Result: result}})
	}
	if len(entries) == 0 {
		return nil
	}
	return s.appendLocked(ctx, entries...)
}
