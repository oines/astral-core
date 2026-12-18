package astral

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Compact reserves an idle session and commits one prepared summary/context
// boundary. It never consumes driving inputs or starts ordinary generation.
func (s *Session) Compact(ctx context.Context, instructions string) (CompactionRecord, error) {
	ctx, finish, err := s.beginMaintenance(ctx)
	if err != nil {
		return CompactionRecord{}, err
	}
	defer finish()
	_, record, err := s.prepareStep(ctx, prepareOptions{passiveOnly: true, compact: true, instructions: instructions, reason: "compact"})
	s.mu.Lock()
	s.operationError = errorText(err)
	s.attempt = nil
	s.mu.Unlock()
	return record, err
}
func (s *Session) draftCompaction(ctx context.Context, instructions string, normalModel Model, path []Entry, keepTokens int, force bool, runID, turnID string) (CompactionRecord, error) {
	base, err := projectBorrowed(path)
	if err != nil {
		return CompactionRecord{}, err
	}
	// Freeze against the same canonical history used by RebuildRequest.
	// Reminders are omitted only from the selected summary input.
	view := base
	if base.reminderThreshold > 0 {
		view, err = projectPath(path, false, false)
		if err != nil {
			return CompactionRecord{}, err
		}
	}
	groups := contextGroups(view.Request.Messages)
	if len(groups) < 2 {
		return CompactionRecord{}, ErrCompactionNoProgress
	}
	keepStart, err := s.recentStart(ctx, normalModel, view.Request.Messages, groups, keepTokens)
	if err != nil {
		return CompactionRecord{}, err
	}
	indices := map[string]int{}
	for i, e := range path {
		indices[e.ID] = i
	}
	previousThrough := -1
	summaryID := ""
	for _, e := range path {
		if e.Kind == EntryCompaction {
			previousThrough = indices[e.Compaction.ThroughID]
			summaryID = e.ID
		}
	}
	if keepStart == 0 && force {
		if summaryID == "" {
			keepStart = groups[len(groups)/2].start
		} else {
			nonSummary := 0
			for nonSummary < len(groups) && view.Sources[groups[nonSummary].start] == summaryID {
				nonSummary++
			}
			if rem := len(groups) - nonSummary; rem >= 2 {
				keepStart = groups[nonSummary+rem/2].start
			}
		}
	}
	if keepStart == 0 {
		return CompactionRecord{}, ErrCompactionNoProgress
	}
	through := previousThrough
	for _, source := range view.Sources[:keepStart] {
		if source == summaryID {
			continue
		}
		if idx := indices[source]; idx > through {
			through = idx
		}
	}
	if through <= previousThrough || through < 0 {
		return CompactionRecord{}, ErrCompactionNoProgress
	}
	// Select every message covered by the complete history boundary.
	var selected []Message
	var selectedSources []string
	for i, message := range view.Request.Messages {
		source := view.Sources[i]
		// The previous end marker belongs to the history preceding it. It
		// cannot close a partial selection that ends before that history does.
		if source == summaryID && message.ContextKind == historyEndKind && len(selected) != i {
			continue
		}
		if source == summaryID || indices[source] <= through {
			selected = append(selected, message)
			selectedSources = append(selectedSources, source)
		}
	}
	if len(selected) == 0 {
		return CompactionRecord{}, ErrCompactionNoProgress
	}
	if err = validateProtocol(selected); err != nil {
		return CompactionRecord{}, err
	}
	summaryModel := normalModel
	summaryOptions := s.config.Compaction.Options
	if id := s.config.Compaction.ModelID; id != "" {
		summaryModel, err = s.resolveModel(ctx, ModelSelection{ID: id, Options: s.config.Compaction.Options})
		if err != nil {
			return CompactionRecord{}, err
		}
		summaryOptions = resolvedOptions(summaryModel)
	} else if summaryOptions.Reasoning == (ReasoningOptions{}) {
		summaryOptions.Reasoning = resolvedOptions(normalModel).Reasoning
	}
	// A newer ordinary reply may be in the retained tail. Only usage whose
	// complete prefix is selected for this summary can anchor its estimate.
	source := view
	source.Request.Messages = selected
	source.Sources = selectedSources
	source.anchor = nil
	if normalModel.Spec() == summaryModel.Spec() {
		source.anchor = contextUsageAnchorFor(path, selectedSources)
		if source.anchor != nil && source.anchor.generation.Model == normalModel.Spec() {
			source.Request.ModelID, source.Request.ModelRevision = normalModel.Spec().ID, normalModel.Spec().Revision
			source.Request.MaxOutputTokens = outputReservation(s.config.Budget.OutputTokens, normalModel.Spec())
			source.Request.Options = resolvedOptions(normalModel)
			source.Request, err = projectRequest(ctx, normalModel, source.Request)
			if err != nil {
				return CompactionRecord{}, err
			}
			if !sameRequestMessages(source.Request.Messages, selected) {
				selection := selectRequestMessages(selected, source.Request.Messages)
				source.anchor = remapContextUsageAnchor(source.anchor, selected, source.Request.Messages, selection)
			}
		} else {
			source.anchor = nil
		}
	}
	if hasReportedContextUsage(source, normalModel.Spec()) {
		// Source is fixed throughout the candidate search. Retain this exact
		// usage-prefix digest instead of re-reading its payload for every cap.
		source.facts, err = measureRequestFacts(source.Request, source.anchor.index)
		if err != nil {
			return CompactionRecord{}, err
		}
	}
	summaryModelID := summaryModel.Spec().ID
	spec := summaryModel.Spec()
	output := outputReservation(s.config.Compaction.OutputTokens, spec)
	baseRequest := Request{ModelID: summaryModelID, ModelRevision: summaryModel.Spec().Revision, SystemPrompt: s.config.Compaction.SystemPrompt, MaxOutputTokens: output, Options: summaryOptions}
	build := func(messages []Message) (Request, error) {
		candidate := baseRequest
		candidate.Messages = summaryMessages(messages, instructions)
		return projectRequest(ctx, summaryModel, candidate)
	}
	check := func(request *Request) (int, error) {
		tokens, err := estimateCompaction(ctx, summaryModel, source, *request)
		if err != nil {
			return 0, err
		}
		// Bound the output only after estimating the complete native input.
		room := spec.ContextWindow - s.config.Budget.SafetyMargin
		if tokens >= room {
			return tokens, &BudgetError{Input: tokens, Output: 1, Margin: s.config.Budget.SafetyMargin, Window: spec.ContextWindow}
		}
		request.MaxOutputTokens = min(output, room-tokens)
		return tokens, s.checkEstimatedRequestBudget(ctx, summaryModel, *request, tokens)
	}
	request, err := build(selected)
	if err != nil {
		return CompactionRecord{}, err
	}
	inputTokens, fitErr := check(&request)
	// First try the entire input. Only copies of tool-result text are reduced,
	// and only if the independent summarizer's window actually requires it.
	if errors.Is(fitErr, ErrBudget) {
		cap := 0
		for _, message := range selected {
			if message.Role == RoleTool {
				for _, part := range message.Content {
					if n := utf8.RuneCountInString(part.Text); n > cap {
						cap = n
					}
				}
			}
		}
		for cap > 0 && errors.Is(fitErr, ErrBudget) {
			cap /= 2
			trimmed := shortenedToolMessages(selected, cap)
			request, err = build(trimmed)
			if err != nil {
				return CompactionRecord{}, err
			}
			inputTokens, fitErr = check(&request)
		}
	}
	if fitErr != nil {
		if errors.Is(fitErr, ErrBudget) {
			return CompactionRecord{}, fmt.Errorf("%w: %v", ErrCompactionInputTooLarge, fitErr)
		}
		return CompactionRecord{}, fitErr
	}
	reply, err := s.callModel(ctx, summaryModel, request, modelCall{runID: runID, turnID: turnID, purpose: "compaction", base: base})
	if err != nil {
		return CompactionRecord{}, err
	}
	var pieces []string
	for _, part := range reply.Message.Content {
		if part.Type == "reasoning" {
			continue
		}
		if part.Type != "text" {
			return CompactionRecord{}, fmtInvalid("summary contains a non-text part")
		}
		pieces = append(pieces, part.Text)
	}
	summary := strings.TrimSpace(strings.Join(pieces, "\n"))
	if summary == "" {
		return CompactionRecord{}, fmtInvalid("empty summary")
	}
	record := CompactionRecord{HistoryEndNotice: s.config.Compaction.historyEndNotice(), FinishReason: reply.Message.FinishReason, AttemptID: reply.attemptID, ThroughID: path[through].ID, Summary: summary, BoundaryNotice: DefaultCompactionBoundaryNotice, ModelID: summaryModelID, ModelRevision: request.ModelRevision, Options: request.Options, InputTokens: inputTokens, Usage: reply.Usage, Instructions: instructions}
	if record.FinishReason == FinishLength {
		record.BoundaryNotice = truncatedSummaryBoundary
	}
	return record, nil
}

// Candidates borrow immutable payloads. Only the message/content containers
// containing shortened text are copied; frozen images never move per round.
func shortenedToolMessages(messages []Message, limit int) []Message {
	trimmed := append([]Message(nil), messages...)
	for i, message := range messages {
		if message.Role != RoleTool {
			continue
		}
		copied := false
		for j, part := range message.Content {
			if utf8.RuneCountInString(part.Text) <= limit {
				continue
			}
			if !copied {
				trimmed[i].Content = append([]Content(nil), message.Content...)
				copied = true
			}
			cut := len(part.Text)
			count := 0
			for at := range part.Text {
				if count == limit {
					cut = at
					break
				}
				count++
			}
			prefix := part.Text[:cut]
			if !utf8.ValidString(prefix) {
				prefix = string([]rune(part.Text)[:limit])
			}
			trimmed[i].Content[j].Text = prefix + "\n[tool output shortened for summary; original preserved in history]"
		}
	}
	return trimmed
}

type messageGroup struct{ start, end int }

func contextGroups(messages []Message) []messageGroup {
	var groups []messageGroup
	for i := 0; i < len(messages); {
		end := i + 1 + len(messages[i].ToolCalls())
		// Never retain a synthetic closing marker on its own.
		if end < len(messages) && messages[end].ContextKind == historyEndKind && messages[end].Role == RoleUser {
			end++
		}
		groups = append(groups, messageGroup{i, end})
		i = end
	}
	return groups
}

func (s *Session) recentStart(ctx context.Context, normalModel Model, messages []Message, groups []messageGroup, keepTokens int) (int, error) {
	keepStart := len(messages)
	for i := len(groups) - 1; i >= 0; i-- {
		keepStart = groups[i].start
		request := Request{ModelID: normalModel.Spec().ID, ModelRevision: normalModel.Spec().Revision, Messages: messages[keepStart:], MaxOutputTokens: outputReservation(s.config.Budget.OutputTokens, normalModel.Spec())}
		request, err := projectRequest(ctx, normalModel, request)
		if err != nil {
			return 0, err
		}
		count, err := estimate(ctx, normalModel, request)
		if err != nil {
			return 0, err
		}
		if count >= keepTokens {
			break
		}
	}
	return keepStart, nil
}
