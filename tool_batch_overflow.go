package astral

import (
	"context"
	"errors"
	"strings"
)

const DefaultToolBatchOverflowNotice = "The combined tool output exceeded the context window. The results were saved in session history and their contents were omitted here. Check each execution status before taking further action. Do not repeat completed actions with side effects. If needed, request less data or make fewer calls at once."

func omittedToolMessage(call ToolCall, result *ToolResult, notice string, first bool) Message {
	text := "Output omitted. Execution outcome: " + string(result.Outcome) + "."
	if result.Artifact != "" {
		text += " Artifact: " + result.Artifact
	}
	if first {
		text += "\n" + notice
	}
	return Message{Role: RoleTool, ToolCallID: call.ID, Name: call.Name, IsError: true, Content: Text(text)}
}

// A later checkpoint can retain an earlier omission. Freeze the accurate
// boundary text alongside the summary and budget exactly what will be sent.
func markOmittedOutputs(view Context, summary *CompactionRecord) {
	if summary.HandoffID != "" {
		summary.BoundaryNotice = strings.TrimSuffix(summary.BoundaryNotice, handoffRecentBoundary) + " The following messages are recent history from before the handoff."
	} else {
		summary.BoundaryNotice = strings.TrimSuffix(summary.BoundaryNotice, recentBoundary) + "The conversation continues below with recent messages."
	}
	summary.BoundaryNotice += " Omitted tool outputs are marked in place."
	view.Request.Messages[1].Content = Text(summary.BoundaryNotice)
}

// Reuse the already collected, pre-projection candidate. Its message slice is
// private to this preparation. Only the result envelopes change; retained
// history, collected environment, and queued inputs keep their original IDs.
func (s *Session) fitCompactedContext(ctx context.Context, model Model, view Context, generation bool, path []Entry, summary *CompactionRecord) (Context, error) {
	if view.hasOmittedTools {
		markOmittedOutputs(view, summary)
	}
	fitted, err := s.fitContext(ctx, model, view, generation)
	if !errors.Is(err, ErrBudget) || s.config.MaxParallelTools < 2 {
		return fitted, err
	}
	i := len(view.Request.Messages) - 1
	for i >= 0 && view.Request.Messages[i].Role != RoleAssistant {
		i--
	}
	if i < 0 {
		return fitted, err
	}
	calls := view.Request.Messages[i].ToolCalls()
	if len(calls) < 2 {
		return fitted, err
	}
	for _, def := range s.batchTools() {
		if def.Sequential || def.MayEndRun {
			for _, call := range calls {
				if call.Name == def.Name {
					return fitted, err
				}
			}
		}
	}
	// Results can commit out of order. Sources identify the exact result
	// (including a later resolution) for each position in call order.
	id := view.Sources[i]
	results := make(map[string]*ToolResult, len(calls))
	for j := len(path) - 1; j >= 0 && path[j].ID != id; j-- {
		entry := path[j]
		if entry.Kind == EntryCompaction && entry.Compaction.OmittedToolBatchID == id {
			return fitted, err
		}
		if (entry.Kind == EntryToolResult || entry.Kind == EntryToolResolution) && entry.Tool.Invocation.AssistantID == id {
			results[entry.ID] = entry.Tool.Result
		}
	}
	notice := s.config.Compaction.ToolBatchOverflowNotice
	if strings.TrimSpace(notice) == "" {
		notice = DefaultToolBatchOverflowNotice
	}
	for j, call := range calls {
		at := i + 1 + j
		r := results[view.Sources[at]]
		if r == nil {
			return Context{}, ErrIncompleteBatch
		}
		view.Request.Messages[at] = omittedToolMessage(call, r, notice, j == 0)
	}
	if !view.hasOmittedTools {
		markOmittedOutputs(view, summary)
	}
	fitted, err = s.fitContext(ctx, model, view, generation)
	if err == nil {
		summary.OmittedToolBatchID, summary.ToolBatchOverflowNotice = id, notice
	}
	return fitted, err
}
