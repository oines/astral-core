package astral

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

type batchOutcome struct {
	Natural bool
	EndRun  *RunEnd
}

func (a *Session) executeBatch(ctx context.Context, run *Run, assistant Frame) (batchOutcome, error) {
	definitions := map[string]ToolDefinition{}
	for _, d := range a.batchTools() {
		definitions[d.Name] = d
	}
	calls := assistant.Message.ToolCalls()
	if rejected := batchRejection(assistant.Message, calls, definitions); rejected != nil {
		return batchOutcome{}, a.rejectBatch(ctx, run, assistant, calls, rejected)
	}
	sequential := false
	for _, c := range calls {
		sequential = sequential || definitions[c.Name].Sequential || definitions[c.Name].MayEndRun
	}
	results := make([]ToolResult, len(calls))
	errs := make([]error, len(results))
	if sequential {
		interrupted := false
		for i, c := range calls {
			if interrupted {
				results[i], errs[i] = a.executeTool(ctx, run, assistant, c, definitions[c.Name], true, false)
			} else {
				results[i], errs[i] = a.executeTool(ctx, run, assistant, c, definitions[c.Name], false, false)
			}
			interrupted = interrupted || errs[i] != nil
		}
	} else {
		// Preflight every call in source order before dispatching any parallel effect.
		for i, c := range calls {
			results[i], errs[i] = a.executeTool(ctx, run, assistant, c, definitions[c.Name], false, true)
		}
		if err := errors.Join(errs...); err != nil {
			return batchOutcome{}, err
		}
		var wg sync.WaitGroup
		jobs := make(chan int)
		for n := 0; n < min(len(results), a.config.MaxParallelTools); n++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					c := calls[i]
					results[i], errs[i] = a.executeTool(ctx, run, assistant, c, definitions[c.Name], false, false)
				}
			}()
		}
		for i := range results {
			jobs <- i
		}
		close(jobs)
		wg.Wait()
	}
	// A committed control is the terminal fact. A concurrent cancellation cannot
	// turn that completed Run into a cancelled one.
	a.mu.Lock()
	end := a.controlEndLocked(a.lastMessageLocked())
	a.mu.Unlock()
	if end != nil {
		return batchOutcome{Natural: true, EndRun: end}, nil
	}
	if err := errors.Join(append(errs, ctx.Err())...); err != nil {
		return batchOutcome{}, err
	}
	terminate := len(results) > 0
	for _, r := range results {
		terminate = terminate && r.Terminate
	}
	return batchOutcome{Natural: terminate}, nil
}
func (a *Session) executeTool(ctx context.Context, run *Run, assistant Frame, call ToolCall, definition ToolDefinition, skip, preflight bool) (result ToolResult, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("tool pipeline panicked: %v", p)
		}
	}()
	a.mu.Lock()
	state := a.toolStateLocked(assistant.ID, call.ID)
	a.mu.Unlock()
	if state.control != nil {
		return ToolResult{}, nil
	}
	if state.unresolved != nil {
		return ToolResult{}, &UnknownOutcomeError{ExecutionID: state.unresolved.Tool.Invocation.ExecutionID}
	}
	if state.result != nil {
		result = *state.result.Tool.Result
		if state.result.Tool.NeedsResolution {
			return result, &UnknownOutcomeError{ExecutionID: state.result.Tool.Invocation.ExecutionID}
		}
		return result, nil
	}
	inv := Invocation{SessionID: a.id, RunID: run.id, TurnID: assistant.TurnID, AssistantID: assistant.ID, ExecutionID: newID(), Call: clone(call)}
	if state.prepared != nil {
		inv = cloneInvocation(state.prepared.Tool.Invocation)
	}
	if state.started != nil {
		return ToolResult{}, &UnknownOutcomeError{ExecutionID: state.started.Tool.Invocation.ExecutionID}
	}
	if skip {
		return a.commitToolResult(ctx, inv, toolFailure("batch_interrupted", "The batch stopped before this call was executed.", OutcomeNotExecuted), false)
	}
	if ctx.Err() != nil {
		return a.commitToolResult(ctx, inv, toolFailure("cancelled", "Cancelled before tool execution.", OutcomeNotExecuted), false)
	}
	if definition.Name == "" {
		return a.commitToolResult(ctx, inv, toolFailure("tool_not_found", "This tool is not declared in the request.", OutcomeNotExecuted), false)
	}
	registered, err := a.toolFor(definition)
	if err != nil {
		return a.commitToolResult(ctx, inv, toolFailure("tool_unavailable", err.Error(), OutcomeNotExecuted), false)
	}
	effective, err := prepareToolArguments(registered.tool, inv)
	if err != nil {
		return a.commitToolResult(ctx, inv, toolFailure("invalid_arguments", err.Error(), OutcomeNotExecuted), false)
	}
	arguments, err := decodeJSON(effective.Call.Arguments)
	if err == nil {
		err = registered.schema.Validate(arguments)
	}
	if err != nil {
		return a.commitToolResult(ctx, inv, toolFailure("invalid_arguments", err.Error(), OutcomeNotExecuted), false)
	}
	if state.prepared == nil {
		if targeted, ok := registered.tool.(TargetedTool); ok {
			binding, bindErr := bindTool(ctx, targeted, effective)
			if bindErr != nil {
				return a.commitToolResult(ctx, inv, toolFailure("target_unavailable", bindErr.Error(), OutcomeNotExecuted), false)
			}
			inv.Binding = binding
			effective.Binding = binding
		}
		if err = a.commitTool(ctx, EntryToolPrepared, inv, nil, nil, false); err != nil {
			return ToolResult{}, err
		}
	}
	decision := ToolDecision{}
	if state.authorized != nil {
		decision = *state.authorized.Tool.Decision
	} else {
		if a.config.BeforeToolCall != nil {
			decision, err = beforeTool(ctx, a.config.BeforeToolCall, ToolContext{Invocation: clone(effective), awaitApproval: func(ctx context.Context, request ApprovalRequest) (ApprovalDecision, error) {
				return a.awaitApproval(ctx, inv, request)
			}})
			if err != nil {
				return a.commitToolResult(ctx, inv, toolFailure("before_tool_failed", "Tool was not executed: "+err.Error(), OutcomeNotExecuted), false)
			}
		}
		if err = a.commitTool(ctx, EntryToolAuthorized, inv, &decision, nil, false); err != nil {
			return ToolResult{}, err
		}
	}
	if decision.Block {
		r := toolFailure("blocked", decision.Reason, OutcomeNotExecuted)
		r.Terminate = decision.Terminate
		return a.commitToolResult(ctx, inv, r, false)
	}
	if preflight {
		return ToolResult{}, nil
	}
	if ctx.Err() != nil {
		return a.commitToolResult(ctx, inv, toolFailure("cancelled", "Cancelled before tool execution.", OutcomeNotExecuted), false)
	}
	// There is no external effect to dispatch or reconcile. The checkpoint
	// and next request are committed together by prepareCandidate.
	if nativeHandoff(definition) {
		if _, argErr := readHandoff(inv.Call); argErr != nil {
			return a.commitToolResult(ctx, inv, toolFailure("invalid_arguments", argErr.Error(), OutcomeNotExecuted), false)
		}
		return a.commitToolResult(ctx, inv, ToolResult{Content: Text("Handoff staged. If you see this receipt, the context was not replaced.")}, false)
	}
	if err = a.commitTool(ctx, EntryToolStarted, inv, nil, nil, false); err != nil {
		return ToolResult{}, err
	}
	if ctx.Err() != nil {
		return a.commitToolResult(ctx, inv, toolFailure("cancelled", "Cancelled before dispatch.", OutcomeNotExecuted), false)
	}
	a.publish(Event{Type: EventToolStart, RunID: run.id, TurnID: inv.TurnID, ToolCallID: call.ID, ExecutionID: inv.ExecutionID})
	execution, executeErr := invokeTool(a.toolContext(ctx), registered.tool, effective, func(p ToolProgress) {
		a.publish(Event{Type: EventToolUpdate, RunID: run.id, TurnID: inv.TurnID, ToolCallID: call.ID, ExecutionID: inv.ExecutionID, Progress: &p})
	})
	if execution.Result != nil {
		result = *execution.Result
	}
	if executeErr == nil {
		if invalid := execution.Validate(); invalid != nil {
			result = toolFailure("invalid_tool_execution", invalid.Error(), OutcomeUnknown)
		} else if execution.EndRun != nil {
			if !definition.MayEndRun {
				result = toolFailure("invalid_tool_execution", "Tool returned EndRun without declaring MayEndRun.", OutcomeUnknown)
			} else {
				return ToolResult{}, a.commitToolControl(ctx, run.id, inv, *execution.EndRun)
			}
		}
	}
	if executeErr != nil {
		outcome := OutcomeFailed
		code := "tool_error"
		if isCancelled(executeErr) || result.Outcome == OutcomeUnknown {
			outcome = OutcomeUnknown
		}
		var classified *ToolError
		if errors.As(executeErr, &classified) {
			outcome = classified.Outcome
			if classified.Code != "" {
				code = classified.Code
			}
		}
		if result.Outcome != "" {
			outcome = result.Outcome
		}
		message := executeErr.Error()
		if outcome != OutcomeNotExecuted && (classified == nil || classified.Message == "") {
			message = "Tool call ended with an error; partial effects may have occurred: " + message
		}
		result = ToolResult{Content: Text(message), IsError: true, Code: code, Outcome: outcome, Artifact: result.Artifact}
	}
	result = normalizeResult(result)
	if validateToolResult(result) != nil {
		result = toolFailure("invalid_tool_result", "Tool returned an invalid result; effects require host reconciliation.", OutcomeUnknown)
	}
	if definition.MayEndRun && result.Outcome == OutcomeUnknown {
		return ToolResult{}, a.commitToolUnresolved(ctx, inv)
	}
	fact := ToolResult{Outcome: result.Outcome, Artifact: result.Artifact, Terminate: result.Terminate}
	cleanup, cancel := persistContext(ctx)
	err = a.commitTool(cleanup, EntryToolCompleted, inv, nil, &fact, false)
	cancel()
	if err != nil {
		return ToolResult{}, err
	}
	actualOutcome := result.Outcome
	if a.config.AfterToolCall != nil {
		patch, hookErr := afterTool(ctx, a.config.AfterToolCall, effective, result)
		if hookErr != nil {
			result.IsError = true
			result.Code = "after_tool_failed"
			result.Content = append(result.Content, Content{Type: "text", Text: "Tool execution already finished; result processing failed: " + hookErr.Error()})
		} else {
			result = applyToolPatch(result, patch)
		}
		result.Outcome = actualOutcome
	}
	result = normalizeResult(result)
	if validateToolResult(result) != nil {
		result = toolFailure("after_tool_failed", "Tool execution finished, but its processed result is invalid. Do not repeat the operation to retrieve output.", actualOutcome)
	}
	return a.commitToolResult(ctx, inv, result, result.Outcome == OutcomeUnknown)
}

func (s *Session) commitToolControl(ctx context.Context, runID string, inv Invocation, end RunEnd) error {
	cleanup, cancel := persistContext(ctx)
	defer cancel()
	err := s.append(cleanup, Entry{Kind: EntryToolControl, RunID: runID, TurnID: inv.TurnID, Tool: &ToolRecord{Invocation: inv, Control: &end}}, Entry{Kind: EntryRun, RunID: runID, Run: &RunRecord{ID: runID, Status: "completed", EndReason: end.Reason}})
	return err
}
func (s *Session) commitToolUnresolved(ctx context.Context, inv Invocation) error {
	cleanup, cancel := persistContext(ctx)
	defer cancel()
	err := s.append(cleanup, Entry{Kind: EntryToolUnresolved, RunID: inv.RunID, TurnID: inv.TurnID, Tool: &ToolRecord{Invocation: inv, NeedsResolution: true}})
	if err == nil {
		return &UnknownOutcomeError{ExecutionID: inv.ExecutionID}
	}
	return err
}
func (s *Session) commitTool(ctx context.Context, kind EntryKind, inv Invocation, decision *ToolDecision, result *ToolResult, needs bool) error {
	err := s.append(ctx, Entry{Kind: kind, RunID: inv.RunID, TurnID: inv.TurnID, Tool: &ToolRecord{Invocation: inv, Decision: decision, Result: result, NeedsResolution: needs}})
	return err
}
func (s *Session) commitToolResult(ctx context.Context, inv Invocation, result ToolResult, needs bool) (ToolResult, error) {
	cleanup, cancel := persistContext(ctx)
	defer cancel()
	result = normalizeResult(result)
	bounded, budgetErr := s.boundResult(cleanup, inv, result)
	err := s.commitTool(cleanup, EntryToolResult, inv, nil, &bounded, needs)
	if err == nil && needs {
		err = &UnknownOutcomeError{ExecutionID: inv.ExecutionID}
	}
	return bounded, errors.Join(budgetErr, err)
}
