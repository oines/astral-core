package astral

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

func (s *Session) generate(ctx context.Context, run *Run, turnID string, step preparedStep) (Frame, error) {
	s.publish(Event{Type: EventMessageStart, RunID: run.id, TurnID: turnID})
	reply, err := s.callModel(ctx, step.model, step.view.Request, modelCall{runID: run.id, turnID: turnID, purpose: "generation", base: step.base, attempt: step.attempt, execution: step.execution, executionPrepared: step.executionPrepared, facts: step.view.facts})
	frame := Frame{}
	if err == nil {
		frame = Frame{ID: reply.entryID, TurnID: turnID, Message: reply.Message}
	}
	event := Event{Type: EventMessageEnd, RunID: run.id, TurnID: turnID, Error: errorText(err)}
	if err == nil {
		event.EntryID, event.Message, event.Status = frame.ID, &frame.Message, string(frame.Message.FinishReason)
	}
	s.publish(event)
	return frame, err
}

type modelCall struct {
	runID, turnID, purpose string
	base                   Context
	attempt                *ModelAttempt
	execution              RequestExecution
	executionPrepared      bool
	facts                  *requestFacts
}

type modelResult struct {
	Reply
	entryID, attemptID string
}

// callModel owns the complete attempt policy for both generation and summaries.
// Each ordinary retry uses this frozen request. A single bounded repair may
// replace only a private request copy, within the same total attempt budget.
func (s *Session) callModel(ctx context.Context, model Model, request Request, call modelCall) (modelResult, error) {
	policy := s.config.Retry
	// This private prepared input is read-only. Legacy Stream still receives
	// an isolated request at its public callback boundary.
	frozen := request
	execution := call.execution
	repaired := false
	var input RequestInput
	var previous *ModelAttempt
	if call.attempt != nil {
		input = call.attempt.Input
	} else {
		var err error
		input, err = freezeModelRequest(s.rolloutID, call.base, frozen, model, nil)
		if err != nil {
			return modelResult{}, err
		}
	}
	if !call.executionPrepared {
		var err error
		execution, err = prepareRequestExecution(ctx, model, frozen)
		if err != nil {
			return modelResult{}, err
		}
	}
	for attempt := 1; attempt <= policy.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return modelResult{}, err
		}
		var current ModelAttempt
		if attempt == 1 && call.attempt != nil {
			current = *call.attempt
		} else {
			var err error
			current, err = s.createAttempt(ctx, input, call, attempt, previous)
			if err != nil {
				return modelResult{}, err
			}
		}
		attemptID := current.ID
		status := AttemptStatus{RunID: call.runID, TurnID: call.turnID, AttemptID: attemptID, Purpose: call.purpose, Attempt: attempt, MaxAttempts: policy.MaxAttempts, State: "running"}
		s.publishAttempt(EventAttemptStart, status)
		requestCtx, idleWatchdog, cancel := newAttemptContext(ctx, policy.RequestTimeout, policy.IdleTimeout)
		streamModel, streamInput := model, frozen
		if execution != nil {
			streamModel, streamInput = preparedExecutionModel{Model: model, execution: execution}, Request{}
		}
		reply, err := stream(requestCtx, streamModel, streamInput, func(event ModelEvent) {
			idleWatchdog.touch()
			if call.purpose == "generation" {
				s.publish(Event{Type: EventMessageUpdate, RunID: call.runID, TurnID: call.turnID, AttemptID: attemptID, Model: &event})
			}
		})
		idleWatchdog.stop()
		err = requestError(ctx, requestCtx, err)
		if ctx.Err() == nil && errors.Is(requestCtx.Err(), context.DeadlineExceeded) {
			if reply.Message.FinishReason == FinishCancelled {
				reply.Message.FinishReason = FinishError
			}
		} else if reply.Message.FinishReason == FinishCancelled {
			err = errors.Join(err, context.Canceled)
		}
		cancel()
		if err == nil {
			if call.purpose == "compaction" && usablePartialSummary(reply.Message) {
				err = validateMessage(reply.Message)
			} else {
				err = validateReply(reply)
			}
		}
		if err == nil {
			err = validateToolBatch(reply.Message, frozen.Tools)
		}
		if err == nil && call.purpose == "compaction" && len(reply.Message.ToolCalls()) != 0 {
			err = fmtInvalid("summarizer returned tool calls")
		}
		if err == nil {
			err = ctx.Err()
		}
		outcome := AttemptOutcome{Status: "failed", FinishedAt: time.Now().UTC(), Reply: &reply, Usage: reply.Usage, Error: errorText(err)}
		var entries []Entry
		entryID := ""
		if err == nil {
			outcome.Status = "completed"
			if call.purpose == "generation" {
				entryID = newID()
				generation := generationProvenanceWithFacts(current, frozen, reply.Message, call.facts)
				for _, part := range reply.Message.Content {
					if part.ToolCall != nil && part.ToolCall.Name == "handoff" {
						generation.Handoff = slices.ContainsFunc(frozen.Tools, nativeHandoff)
						break
					}
				}
				entries = []Entry{{Kind: EntryMessage, ID: entryID, RunID: call.runID, TurnID: call.turnID, Message: &reply.Message, Usage: reply.Usage, Generation: &generation}}
				outcome.EntryID, outcome.Reply = entryID, nil
			}
		}
		cleanup, finish := persistContext(ctx)
		commitCtx := cleanup
		if err == nil {
			commitCtx = ctx
		}
		s.mu.Lock()
		recordErr := s.commitLocked(commitCtx, entries, []AttemptMutation{{ID: attemptID, Finish: &outcome}})
		s.mu.Unlock()
		finish()
		if recordErr != nil {
			return modelResult{}, errors.Join(err, recordErr)
		}
		if err == nil {
			status.State = "completed"
			s.publishAttempt(EventAttemptEnd, status)
			result := modelResult{Reply: reply, entryID: entryID, attemptID: attemptID}
			return result, nil
		}
		current.Outcome = &outcome
		previous = &current
		status.State, status.Error = "failed", safeModelError(err)
		s.publishAttempt(EventAttemptFailed, status)
		if ctx.Err() != nil {
			return modelResult{}, ctx.Err()
		}
		if errors.Is(err, context.Canceled) || attempt == policy.MaxAttempts {
			return modelResult{}, err
		}
		var classified *ModelError
		retryable := errors.As(err, &classified) && classified.Transient
		if classified != nil && classified.ContextOverflow {
			return modelResult{}, err
		}
		var retryAfter time.Duration
		if classified != nil {
			retryAfter = classified.RetryAfter
		}
		if !repaired {
			candidate, ok, repairErr := RecoverModelRequest(ctx, model, frozen, err)
			if repairErr != nil {
				return modelResult{}, errors.Join(err, repairErr)
			}
			if ok {
				// No preparation callbacks, input selection, compaction or tool execution.
				// Validate the repaired wire request without changing conversation history.
				if _, budgetErr := s.checkRequestBudget(ctx, model, candidate); budgetErr != nil {
					return modelResult{}, budgetErr
				}
				if protocolErr := validateProtocol(candidate.Messages); protocolErr != nil {
					return modelResult{}, protocolErr
				}
				frozen, repaired, retryable = candidate, true, true
				execution, repairErr = prepareRequestExecution(ctx, model, frozen)
				if repairErr != nil {
					return modelResult{}, repairErr
				}
				input, repairErr = freezeModelRequest(s.rolloutID, call.base, frozen, model, nil)
				if repairErr != nil {
					return modelResult{}, repairErr
				}
			}
		}
		if !retryable {
			return modelResult{}, err
		}
		delay := policy.InitialBackoff
		for n := 1; n < attempt && delay < policy.MaxBackoff; n++ {
			if delay > policy.MaxBackoff/2 {
				delay = policy.MaxBackoff
			} else {
				delay *= 2
			}
		}
		if delay > policy.MaxBackoff {
			delay = policy.MaxBackoff
		}
		if retryAfter > delay {
			delay = retryAfter
		}
		status.State, status.NextRetryAt = "retrying", time.Now().UTC().Add(delay)
		s.publishAttempt(EventRetry, status)
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return modelResult{}, ctx.Err()
		}
	}
	return modelResult{}, ErrIncompleteResponse
}

type timeoutCauseContext struct {
	context.Context
}

func (c timeoutCauseContext) Err() error {
	if err := c.Context.Err(); err != nil {
		if errors.Is(context.Cause(c.Context), context.DeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return err
	}
	return nil
}

type idleWatchdog struct {
	started    time.Time
	limit      time.Duration
	lastActive atomic.Int64
	cancel     context.CancelCauseFunc
	mu         sync.Mutex
	stopped    bool
	timer      *time.Timer
}

func (w *idleWatchdog) touch() {
	if w != nil {
		w.lastActive.Store(int64(time.Since(w.started)))
	}
}

func (w *idleWatchdog) check() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return
	}
	last := time.Duration(w.lastActive.Load())
	idle := time.Since(w.started) - last
	if remaining := w.limit - idle; remaining > 0 {
		w.timer.Reset(remaining)
		return
	}
	w.stopped = true
	w.cancel(context.DeadlineExceeded)
}

func (w *idleWatchdog) stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.stopped = true
	if w.timer != nil {
		w.timer.Stop()
	}
	w.mu.Unlock()
}

func newAttemptContext(parent context.Context, total, idle time.Duration) (context.Context, *idleWatchdog, func()) {
	totalCtx, cancelTotal := context.WithTimeout(parent, total)
	if idle <= 0 || idle >= total {
		return totalCtx, nil, cancelTotal
	}
	idleCtx, cancelIdle := context.WithCancelCause(totalCtx)
	watchdog := &idleWatchdog{started: time.Now(), limit: idle, cancel: cancelIdle}
	watchdog.mu.Lock()
	watchdog.timer = time.AfterFunc(idle, watchdog.check)
	watchdog.mu.Unlock()
	return timeoutCauseContext{Context: idleCtx}, watchdog, func() {
		watchdog.stop()
		cancelIdle(nil)
		cancelTotal()
	}
}

func requestError(parent, request context.Context, err error) error {
	if parent.Err() != nil {
		return parent.Err()
	}
	if errors.Is(request.Err(), context.DeadlineExceeded) {
		return &ModelError{Code: "request_timeout", Transient: true, Cause: context.DeadlineExceeded}
	}
	return err
}
func safeModelError(err error) string {
	var modelError *ModelError
	if errors.As(err, &modelError) && modelError.Code != "" {
		code := modelError.Code
		if len(code) <= 64 {
			valid := true
			for _, c := range code {
				valid = valid && (c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.')
			}
			if valid {
				return code
			}
		}
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if errors.Is(err, ErrIncompleteResponse) {
		return "incomplete_response"
	}
	return "model_request_failed"
}
func (s *Session) publishAttempt(kind EventType, status AttemptStatus) {
	s.mu.Lock()
	s.attempt = &status
	s.publishLocked(Event{Type: kind, RunID: status.RunID, TurnID: status.TurnID, AttemptID: status.AttemptID, Attempt: &status, Error: status.Error})
	s.mu.Unlock()
}

// Recovery belongs to the complete turn boundary, outside the HTTP retry loop.
// The failed generation has committed no assistant/tool calls. Already executed
// tools and consumed inputs remain committed and are never executed again.
func (s *Session) generateWithRecovery(ctx context.Context, run *Run, turnID string, step *preparedStep) (Frame, error) {
	frame, err := s.generate(ctx, run, turnID, *step)
	// The caller can wait for tools, and overflow recovery prepares another
	// request. Release the old request and its encoded body before either.
	*step = preparedStep{}
	var failure *ModelError
	if s.config.Compaction.Disabled || !errors.As(err, &failure) || !failure.ContextOverflow || ctx.Err() != nil {
		return frame, err
	}
	recovered, _, compactErr := s.prepareStep(ctx, prepareOptions{runID: run.id, turnID: turnID, compact: true, noInputs: true, overflow: true, reason: "context_overflow", generation: true})
	if compactErr != nil {
		return Frame{}, errors.Join(err, compactErr)
	}
	return s.generate(ctx, run, turnID, recovered)
}
