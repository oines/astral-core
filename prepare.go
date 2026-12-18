package astral

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

type prepareOptions struct {
	runID, turnID, reason, instructions        string
	passiveOnly, natural, compact, skipCollect bool
	noInputs, overflow                         bool
	generation                                 bool
}
type preparedStep struct {
	model             Model
	view              Context
	driven            bool
	base              Context
	attempt           *ModelAttempt
	execution         RequestExecution
	executionPrepared bool
}

var errQueueRevised = errors.New("selected queue input was revised")

func (s *Session) prepareStep(ctx context.Context, options prepareOptions) (preparedStep, CompactionRecord, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return preparedStep{}, CompactionRecord{}, ErrClosed
	}
	if s.preparing {
		s.mu.Unlock()
		return preparedStep{}, CompactionRecord{}, ErrBusy
	}
	s.preparing = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.preparing = false
		s.mu.Unlock()
	}()
	if options.generation && !options.compact {
		s.mu.Lock()
		pending := s.state.CurrentAttemptID
		s.mu.Unlock()
		if pending != "" {
			step, err := s.resumeGeneration(ctx, pending, options)
			return step, CompactionRecord{}, err
		}
	}
	for {
		step, summary, err := s.prepareCandidate(ctx, options)
		if !errors.Is(err, errQueueRevised) {
			return step, summary, err
		}
	}
}

// prepareCandidate does all external work on immutable snapshots. Only the final
// commit is locked; audit records and newly accepted queue entries can advance
// the store version without changing this finite boundary's selected inputs.
func (s *Session) prepareCandidate(ctx context.Context, options prepareOptions) (preparedStep, CompactionRecord, error) {
	var summary CompactionRecord
	s.mu.Lock()
	if !s.state.Branch.Complete() {
		s.mu.Unlock()
		return preparedStep{}, summary, ErrIncompleteBatch
	}
	path := append([]Entry(nil), s.pathLocked()...)
	head := s.state.Branch.HeadID
	var selected []Record
	var err error
	if !options.noInputs {
		selected, err = s.selectedInputsLocked(ctx, options.passiveOnly, options.natural)
	}
	s.mu.Unlock()
	if err != nil {
		return preparedStep{}, summary, err
	}
	var policy *HandoffPolicy
	var handoff *Entry
	if options.generation {
		policy, err = s.handoffPolicy(ctx)
		if err != nil {
			return preparedStep{}, summary, err
		}
		if !options.compact {
			handoff = pendingHandoff(path, options.runID)
		}
	}
	old, err := projectPath(path, false, policy != nil)
	if err != nil {
		return preparedStep{}, summary, err
	}
	model, err := s.resolveModel(ctx, old.Selection)
	if err != nil {
		return preparedStep{}, summary, err
	}
	if err = s.validateConfiguration(ctx, Configuration{SystemPrompt: old.Request.SystemPrompt, Selection: old.Selection, Tools: old.Request.Tools}); err != nil {
		return preparedStep{}, summary, err
	}
	old.Request.ModelID, old.Request.ModelRevision = model.Spec().ID, model.Spec().Revision
	old.Request.Options = resolvedOptions(model)
	driving := false
	for _, record := range selected {
		driving = driving || record.Entry.Input.Kind != InputContext
	}
	// Collect fresh environment before the first decision, then rebuild it
	// after a summary. No draft becomes history until the final check passes.
	var messageAt, draftAt int
	build := func(base Context, compactionID string) (Context, []Entry, error) {
		view := base
		if policy != nil {
			view.Request.Tools = append(slices.Clip(view.Request.Tools), handoffDefinition(policy.ToolDescription))
		}
		// Appending to this candidate must not overwrite the base projection.
		// Payloads stay borrowed until PrepareRequest's isolated boundary.
		view.Request.Messages = append([]Message(nil), base.Request.Messages...)
		view.Sources = append([]string(nil), base.Sources...)
		view.Request.ModelID, view.Request.ModelRevision = model.Spec().ID, model.Spec().Revision
		view.Request.Options = resolvedOptions(model)
		var entries []Entry
		add := func(entry Entry) {
			if entry.ID == "" {
				entry.ID = newID()
			}
			entries = append(entries, entry)
			if entry.Message != nil {
				view.Request.Messages = append(view.Request.Messages, *entry.Message)
				view.Sources = append(view.Sources, entry.ID)
			}
		}
		for _, record := range selected {
			item := record.Entry.Input
			if item.Kind == InputContext {
				for _, entry := range contextEntries(item.Contexts, options.runID, item.ID) {
					add(entry)
				}
				add(Entry{Kind: EntryInputConsumed, RunID: options.runID, Input: &InputRecord{ID: item.ID, Kind: item.Kind}})
			}
		}
		// Idle passive injection avoids an ordinary scan, but a compaction
		// always needs a fresh snapshot for its newly constructed context.
		if (!options.skipCollect || compactionID != "") && (s.config.CollectContext != nil || s.config.CollectContextReadOnly != nil) {
			reason := options.reason
			if compactionID != "" {
				reason = "after_compact"
			}
			batch, err := collectContext(ctx, s.config, ContextBoundary{SessionID: s.id, Reason: reason, CompactionID: compactionID, Context: view})
			if err != nil {
				return Context{}, nil, err
			}
			for _, message := range batch {
				if err := message.ValidateContext(); err != nil {
					return Context{}, nil, err
				}
			}
			for _, entry := range contextEntries(batch, options.runID, "") {
				add(entry)
			}
		}
		messageAt, draftAt = len(view.Request.Messages), len(entries)
		for _, record := range selected {
			item := record.Entry.Input
			if item.Kind == InputContext {
				continue
			}
			for _, entry := range contextEntries(item.Contexts, options.runID, item.ID) {
				add(entry)
			}
			add(Entry{Kind: EntryMessage, RunID: options.runID, InputID: item.ID, Message: item.Message})
			add(Entry{Kind: EntryInputConsumed, RunID: options.runID, Input: &InputRecord{ID: item.ID, Kind: item.Kind}})
		}
		return view, entries, nil
	}
	var candidate Context
	var drafts []Entry
	budget := s.compactionBudget(model)
	keepTokens := budget.KeepRecentTokens
	needsCompact := options.compact || handoff != nil
	var budgetErr error
	// A forced compaction discards this candidate. Only automatic compaction
	// needs its budget to decide whether to summarize and how much to retain.
	if options.compact {
		if _, _, err = build(old, ""); err != nil {
			return preparedStep{}, summary, err
		}
	}
	if !needsCompact {
		raw, initial, buildErr := build(old, "")
		if buildErr != nil {
			return preparedStep{}, summary, buildErr
		}
		drafts = initial
		incomingMessages := raw.Request.Messages[len(old.Request.Messages):]
		candidate, budgetErr = s.fitContext(ctx, model, raw, options.generation)
		if budgetErr != nil && !errors.Is(budgetErr, ErrBudget) {
			return preparedStep{}, summary, budgetErr
		}
		window := model.Spec().ContextWindow
		trigger := window - budget.ReserveTokens
		needsCompact = !s.config.Compaction.Disabled && (budgetErr != nil || candidate.EstimatedInput > trigger)
		if policy != nil && !needsCompact && budgetErr == nil {
			if reminder := policy.reminder(candidate.EstimatedInput, window, trigger, old.reminderThreshold); reminder != nil {
				entry := Entry{ID: newID(), Kind: EntryContext, RunID: options.runID, Message: reminder}
				raw.Request.Messages = slices.Insert(slices.Clip(raw.Request.Messages), messageAt, *reminder)
				raw.Sources = slices.Insert(slices.Clip(raw.Sources), messageAt, entry.ID)
				withReminder, fitErr := s.fitContext(ctx, model, raw, true)
				if fitErr != nil && !errors.Is(fitErr, ErrBudget) {
					return preparedStep{}, summary, fitErr
				}
				if fitErr == nil && withReminder.EstimatedInput <= trigger {
					candidate = withReminder
					drafts = slices.Insert(drafts, draftAt, entry)
				} else {
					needsCompact = !s.config.Compaction.Disabled
				}
			}
		}
		if needsCompact {
			incoming := old
			incoming.Request.Tools = raw.Request.Tools
			incoming.anchor = nil
			incoming.Request.Messages = clone(incomingMessages)
			incoming, incomingErr := s.fitContext(ctx, model, incoming, false)
			if incomingErr != nil {
				return preparedStep{}, summary, incomingErr
			}
			limit := model.Spec().ContextWindow - s.config.Budget.SafetyMargin - 1
			if maxInput := model.Spec().MaxInputTokens; maxInput > 0 {
				limit = min(limit, maxInput)
			}
			keepTokens = min(keepTokens, max(1, (limit-incoming.EstimatedInput)/2))
		}
	}
	if needsCompact {
		if handoff != nil {
			summary, err = s.draftHandoff(ctx, model, path, handoff, policy, keepTokens)
		} else {
			summary, err = s.draftCompaction(ctx, options.instructions, model, path, keepTokens, options.overflow, options.runID, options.turnID)
		}
		if err != nil {
			if options.compact || budgetErr != nil || !errors.Is(err, ErrCompactionNoProgress) {
				return preparedStep{}, summary, err
			}
		} else {
			compactionID := newID()
			compaction := Entry{ID: compactionID, Kind: EntryCompaction, RunID: options.runID, TurnID: options.turnID, Compaction: &summary}
			base, projectErr := projectBorrowed(append(append([]Entry(nil), path...), compaction))
			if projectErr != nil {
				return preparedStep{}, summary, projectErr
			}
			candidate, drafts, err = build(base, compactionID)
			if err != nil {
				return preparedStep{}, summary, err
			}
			drafts = append([]Entry{compaction}, drafts...)
			candidate, err = s.fitCompactedContext(ctx, model, candidate, options.generation, path, &summary)
			if err != nil {
				return preparedStep{}, summary, err
			}
		}
	} else if budgetErr != nil {
		return preparedStep{}, summary, budgetErr
	}
	if err = ctx.Err(); err != nil {
		return preparedStep{}, summary, err
	}
	var execution RequestExecution
	if options.generation {
		execution, candidate.facts, err = prepareGenerationExecution(ctx, model, candidate.Request, candidate.facts)
		if err != nil {
			return preparedStep{}, summary, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Branch.HeadID != head {
		return preparedStep{}, summary, ErrConflict
	}
	for _, record := range selected {
		current, err := s.config.Store.Pending(ctx, s.id, PendingQuery{Kind: EntryInputQueued, InputID: record.Entry.Input.ID, Limit: 1, MaxBytes: 2 * s.config.MaxContextBytes})
		if err != nil {
			return preparedStep{}, summary, err
		}
		if len(current.Records) == 0 {
			return preparedStep{}, summary, ErrConflict
		}
		// Editing/reordering keeps the input identity and acceptance digest, but
		// replaces its immutable queue record. Rebuild against that new selection
		// rather than consuming a draft prepared before the owner's change.
		if current.Records[0].Entry.ID != record.Entry.ID {
			return preparedStep{}, summary, errQueueRevised
		}
	}
	var mutations []AttemptMutation
	for _, draft := range drafts {
		if draft.Compaction != nil && draft.Compaction.AttemptID != "" {
			mutations = append(mutations, AttemptMutation{ID: draft.Compaction.AttemptID, AdoptEntryID: draft.ID})
		}
	}
	canonicalPath := append([]Entry(nil), path...)
	for _, draft := range drafts {
		if draft.IsHistory() {
			canonicalPath = append(canonicalPath, draft)
		}
	}
	// path was checked above; drafts contain only admitted inputs, validated
	// collector context and the generated text summary. Recheck their ordering.
	base, err := projectPrepared(canonicalPath)
	if err != nil {
		return preparedStep{}, summary, err
	}
	var attempt *ModelAttempt
	if options.generation {
		input, err := freezeModelRequest(s.rolloutID, base, candidate.Request, model, candidate.facts)
		if err != nil {
			return preparedStep{}, summary, err
		}
		a := s.newAttempt(input, modelCall{runID: options.runID, turnID: options.turnID, purpose: "generation"}, 1, "")
		a.Version = s.state.Version + 1
		attempt = &a
		mutations = append(mutations, AttemptMutation{ID: a.ID, Create: &a})
	}
	if len(drafts)+len(mutations) > 0 {
		err := s.commitLocked(ctx, drafts, mutations)
		if err != nil {
			return preparedStep{}, summary, err
		}
		candidate.HeadID = s.state.Branch.HeadID
	}
	return preparedStep{model: model, view: candidate, base: base, attempt: attempt, execution: execution, executionPrepared: options.generation, driven: driving}, summary, nil
}
func (s *Session) measureContext(ctx context.Context, model Model, view Context) (Context, error) {
	view.facts = nil
	view.Request.ModelID, view.Request.ModelRevision = model.Spec().ID, model.Spec().Revision
	view.Request.MaxOutputTokens = outputReservation(s.config.Budget.OutputTokens, model.Spec())
	request, err := projectRequest(ctx, model, view.Request)
	if err != nil {
		return view, err
	}
	if !sameRequestMessages(view.Request.Messages, request.Messages) {
		selection := selectRequestMessages(view.Request.Messages, request.Messages)
		sources := make([]string, len(selection))
		for i, at := range selection {
			if at >= 0 && at < len(view.Sources) {
				sources[i] = view.Sources[at]
			}
		}
		view.Sources = sources
		view.anchor = remapContextUsageAnchor(view.anchor, view.Request.Messages, request.Messages, selection)
	}
	view.Request = request
	if err = validatePreparedProtocol(request.Messages); err != nil {
		return view, err
	}
	if hasReportedContextUsage(view, model.Spec()) {
		// Count this prepared body and capture both SHA prefixes in one pass.
		// Final output digits are corrected only after the token estimate below.
		view.facts, err = measureRequestFacts(request, view.anchor.index)
		if err != nil {
			return view, err
		}
	}
	view.EstimatedInput, err = s.estimateContext(ctx, model, view)
	if err != nil {
		return view, err
	}
	available := 0
	room := model.Spec().ContextWindow - s.config.Budget.SafetyMargin
	if view.EstimatedInput < room {
		available = room - view.EstimatedInput
	}
	view.Request.MaxOutputTokens = min(view.Request.MaxOutputTokens, available)
	return view, nil
}

func (s *Session) fitContext(ctx context.Context, model Model, view Context, generation bool) (Context, error) {
	view, err := s.measureContext(ctx, model, view)
	if err != nil {
		return view, err
	}
	spec, margin := model.Spec(), s.config.Budget.SafetyMargin
	if view.Request.MaxOutputTokens < 1 {
		return view, &BudgetError{Input: view.EstimatedInput, Output: 1, Margin: margin, Window: spec.ContextWindow}
	}
	if err := checkTokenBudget(view.EstimatedInput, spec, view.Request.MaxOutputTokens, margin); err != nil {
		return view, err
	}
	if err := ValidateRequest(ctx, model, view.Request); err != nil {
		return view, err
	}
	facts := view.facts
	if facts == nil || !facts.matches(view.Request) {
		if generation {
			facts, err = measureGenerationRequest(view.Request)
		} else {
			facts, err = measurePreparedRequest(view.Request)
		}
		if err != nil {
			return view, err
		}
	}
	bytes := facts.sizeForOutput(view.Request.MaxOutputTokens)
	if bytes > s.config.MaxContextBytes {
		return view, &BudgetError{Input: bytes, Window: s.config.MaxContextBytes}
	}
	view.facts = facts
	return view, nil
}

func (s *Session) checkRequestBudget(ctx context.Context, model Model, request Request) (int, error) {
	tokens, err := estimate(ctx, model, request)
	if err != nil {
		return tokens, err
	}
	return tokens, s.checkEstimatedRequestBudget(ctx, model, request, tokens)
}

func (s *Session) checkEstimatedRequestBudget(ctx context.Context, model Model, request Request, tokens int) error {
	if err := checkTokenBudget(tokens, model.Spec(), request.MaxOutputTokens, s.config.Budget.SafetyMargin); err != nil {
		return err
	}
	if err := ValidateRequest(ctx, model, request); err != nil {
		return err
	}
	return s.checkRequestBytes(request)
}

func (s *Session) checkRequestBytes(request Request) error {
	n, err := typedRequestSize(request)
	if err == nil && n > s.config.MaxContextBytes {
		err = &BudgetError{Input: n, Window: s.config.MaxContextBytes}
	}
	return err
}

func collectContext(ctx context.Context, config Config, boundary ContextBoundary) (messages []Message, err error) {
	collect := config.CollectContextReadOnly
	if collect == nil {
		collect = config.CollectContext
		boundary.Context = cloneContext(boundary.Context)
	}
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("context collector panicked: %v", p)
		}
	}()
	messages, err = collect(ctx, boundary)
	if err == nil {
		messages, err = copyJSON(messages)
	}
	return
}
