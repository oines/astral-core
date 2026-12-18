package astral

import (
	"context"
	"encoding/json"
	"fmt"
)

// Context is the effective request plus provenance in the active branch. Its
// messages contain only the active window and its provenance.
type Context struct {
	hasOmittedTools   bool
	reminderThreshold float64
	anchor            *contextUsageAnchor
	facts             *requestFacts
	HeadID            string         `json:"head_id"`
	ConfigurationID   string         `json:"configuration_id"`
	Selection         ModelSelection `json:"selection"`
	Request           Request        `json:"request"`
	Sources           []string       `json:"sources"`
	EstimatedInput    int            `json:"estimated_input"`
}

// ReadContext returns the bounded active history projection without resolving a
// model, collecting environment context or estimating tokens. It can be used to
// inspect history or construct an independent model request after a connection
// has been removed. No complete rollout is read into memory.
func (s *Session) ReadContext(ctx context.Context) (Context, error) {
	return s.readContext(ctx, true)
}

func (s *Session) readContext(ctx context.Context, reminders bool) (Context, error) {
	if err := ctx.Err(); err != nil {
		return Context{}, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Context{}, ErrClosed
	}
	// Entries are immutable after confirmation. Own the list while the
	// projection copies its public result outside the session lock.
	path := append([]Entry(nil), s.pathLocked()...)
	s.mu.Unlock()
	view, err := projectPath(path, true, reminders)
	if err != nil {
		return Context{}, err
	}
	return cloneContext(view), nil
}

// InspectContext prepares and estimates the current model's view without
// invoking it. ReadContext is the model-independent history API.
func (s *Session) InspectContext(ctx context.Context) (Context, error) {
	policy, err := s.handoffPolicy(ctx)
	if err != nil {
		return Context{}, err
	}
	view, err := s.readContext(ctx, policy != nil)
	if err != nil {
		return Context{}, err
	}
	model, err := s.resolveModel(ctx, view.Selection)
	if err != nil {
		return Context{}, err
	}
	if policy != nil {
		view.Request.Tools = append(view.Request.Tools, handoffDefinition(policy.ToolDescription))
	}
	view.Request.Options = resolvedOptions(model)
	view, err = s.measureContext(ctx, model, view)
	// The private projection may borrow a model's immutable prepared values.
	// Public inspection still returns an independently mutable context.
	return cloneContext(view), err
}

func resultKey(assistantID, callID string) string { return assistantID + "\x00" + callID }

// project is the only normal history-to-context projection. Tool results are
// emitted in the assistant's call order as one contiguous batch. Context may
// only be committed at a complete batch boundary. Since
// no model request observes a half batch, previously sent prefixes stay stable.
func project(path []Entry) (Context, error) {
	view, err := projectBorrowed(path)
	if err != nil {
		return Context{}, err
	}
	return cloneContext(view), nil
}

// projectBorrowed is private to the request pipeline. The resulting slice
// headers are new, but message/configuration payloads still belong to immutable
// entries. External callbacks and public results must receive owned copies.
func projectBorrowed(path []Entry) (Context, error) {
	return projectPath(path, true, true)
}

// projectPrepared rebuilds Session-owned history whose effective bodies were
// validated on load or admission, plus validated input/collector messages and a
// text-only compaction summary. Timeline and protocol checks still run.
func projectPrepared(path []Entry) (Context, error) {
	return projectPath(path, false, true)
}

func projectPath(path []Entry, validate, reminders bool) (Context, error) {
	configuration, configurationID, err := effectiveConfiguration(path)
	if err != nil {
		return Context{}, err
	}
	view := Context{ConfigurationID: configurationID, Selection: configuration.Selection, Request: Request{ModelID: configuration.Selection.ID, SystemPrompt: configuration.SystemPrompt, Tools: configuration.Tools, Options: configuration.Selection.Options}}
	if configuration.Selection.Reasoning != nil {
		view.Request.Options.Reasoning = *configuration.Selection.Reasoning
	}
	if len(path) > 0 {
		view.HeadID = path[len(path)-1].ID
	}
	start, checkpoint, err := projectionWindowStart(path)
	if err != nil {
		return Context{}, err
	}
	if checkpoint != nil {
		view.Request.Messages = append(view.Request.Messages, Message{Role: RoleUser, ContextKind: "summary", Content: Text(checkpoint.Compaction.Summary)})
		view.Sources = append(view.Sources, checkpoint.ID)
		if checkpoint.Compaction.BoundaryNotice != "" {
			view.Request.Messages = append(view.Request.Messages, Message{Role: RoleUser, ContextKind: "compaction.boundary", Content: Text(checkpoint.Compaction.BoundaryNotice)})
			view.Sources = append(view.Sources, checkpoint.ID)
		}
	}
	visible := path[start:]
	if err := validateToolTimeline(visible); err != nil {
		return Context{}, err
	}
	results := map[string]Entry{}
	assistants := map[string]Entry{}
	controls := map[string]bool{}
	var omitted map[string]string
	for _, e := range visible {
		if e.Kind == EntryCompaction && e.Compaction.OmittedToolBatchID != "" {
			if omitted == nil {
				omitted = make(map[string]string)
			}
			omitted[e.Compaction.OmittedToolBatchID] = e.Compaction.ToolBatchOverflowNotice
		}
		if e.Kind == EntryCompaction && e.Compaction.HandoffID != "" {
			controls[e.Compaction.HandoffID] = true
		}
		if e.Kind == EntryMessage && e.Message.Role == RoleAssistant {
			assistants[e.ID] = e
		}
		if e.Kind == EntryToolResult || e.Kind == EntryToolResolution || e.Kind == EntryToolControl {
			key := resultKey(e.Tool.Invocation.AssistantID, e.Tool.Invocation.Call.ID)
			if prev, ok := results[key]; ok && e.Kind != EntryToolResolution {
				return Context{}, fmt.Errorf("%w: duplicate result for %s (%s)", ErrCorrupt, key, prev.ID)
			}
			results[key] = e
			if e.Kind == EntryToolControl {
				controls[e.Tool.Invocation.AssistantID] = true
			}
		}
	}
	for _, e := range results {
		assistant, ok := assistants[e.Tool.Invocation.AssistantID]
		if !ok {
			return Context{}, fmt.Errorf("%w: result without visible assistant", ErrIncompleteBatch)
		}
		matched := false
		for _, call := range assistant.Message.ToolCalls() {
			if call.ID == e.Tool.Invocation.Call.ID && sameJSON(call, e.Tool.Invocation.Call) {
				matched = true
				break
			}
		}
		if !matched {
			return Context{}, fmt.Errorf("%w: unmatched tool result", ErrIncompleteBatch)
		}
		if e.Kind == EntryToolControl {
			if len(assistant.Message.ToolCalls()) != 1 {
				return Context{}, fmt.Errorf("%w: control in mixed batch", ErrCorrupt)
			}
			for _, part := range assistant.Message.Content {
				if part.Type != "tool_call" && part.Type != "reasoning" {
					return Context{}, fmt.Errorf("%w: control with assistant output", ErrCorrupt)
				}
			}
		}
	}
	add := func(message Message, id string) {
		view.Request.Messages = append(view.Request.Messages, message)
		view.Sources = append(view.Sources, id)
	}
	afterCheckpoint := checkpoint == nil
	for _, e := range visible {
		switch e.Kind {
		case EntryMessage:
			if e.Message.Failed() || controls[e.ID] {
				continue
			}
			if e.Message.Role == RoleTool {
				return Context{}, fmt.Errorf("%w: tool messages require a tool result entry", ErrCorrupt)
			}
			add(*e.Message, e.ID)
			for i, call := range e.Message.ToolCalls() {
				result, ok := results[resultKey(e.ID, call.ID)]
				if !ok {
					return Context{}, fmt.Errorf("%w: %s", ErrIncompleteBatch, call.ID)
				}
				r := result.Tool.Result
				if notice, ok := omitted[e.ID]; ok {
					view.hasOmittedTools = true
					add(omittedToolMessage(call, r, notice, i == 0), result.ID)
					continue
				}
				content := r.Content
				if len(content) == 0 {
					content = Text("")
				}
				add(Message{Role: RoleTool, Content: content, ToolCallID: call.ID, Name: call.Name, IsError: r.IsError}, result.ID)
			}
		case EntryCompaction:
			afterCheckpoint = e.ID == checkpoint.ID
			// The latest checkpoint follows all retained entries and precedes
			// every newly admitted context, including concurrent observations.
			if afterCheckpoint && e.Compaction.HistoryEndNotice != "" && view.Sources[len(view.Sources)-1] != e.ID {
				add(Message{Role: RoleUser, ContextKind: historyEndKind, Content: Text(e.Compaction.HistoryEndNotice)}, e.ID)
			}
		case EntryContext:
			if e.Message.ContextKind == HandoffReminderKind {
				if !reminders || !afterCheckpoint {
					continue
				}
				var meta reminderMetadata
				if json.Unmarshal(e.Message.Metadata, &meta) == nil {
					view.reminderThreshold = max(view.reminderThreshold, meta.Threshold)
				}
			}
			add(*e.Message, e.ID)
		}
	}
	if err = checkProtocol(view.Request.Messages, validate); err != nil {
		return Context{}, err
	}
	view.anchor = contextUsageAnchorFor(path, view.Sources)
	return view, nil
}

func projectionWindowStart(path []Entry) (int, *Entry, error) {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i].Kind != EntryCompaction {
			continue
		}
		checkpoint := &path[i]
		if checkpoint.Compaction != nil {
			for j := range path {
				if path[j].ID == checkpoint.Compaction.ThroughID {
					return j + 1, checkpoint, nil
				}
			}
		}
		return 0, nil, fmt.Errorf("%w: compaction boundary missing", ErrCorrupt)
	}
	return 0, nil, nil
}

// validateWindowBodies admits effective immutable history into a Session. It
// mirrors projectPath's visibility, but deliberately accepts unfinished tool
// batches so OpenSession can recover them. Each request still checks ordering.
func validateWindowBodies(path []Entry) error {
	start, _, err := projectionWindowStart(path)
	if err != nil {
		return err
	}
	visible := path[start:]
	results := map[string]Entry{}
	controls := map[string]bool{}
	for _, e := range visible {
		if e.Kind == EntryToolResult || e.Kind == EntryToolResolution || e.Kind == EntryToolControl {
			if e.Tool == nil {
				return fmt.Errorf("%w: missing tool payload", ErrCorrupt)
			}
			results[resultKey(e.Tool.Invocation.AssistantID, e.Tool.Invocation.Call.ID)] = e
			if e.Kind == EntryToolControl {
				controls[e.Tool.Invocation.AssistantID] = true
			}
		}
	}
	for _, e := range visible {
		if e.Kind != EntryMessage && e.Kind != EntryContext {
			continue
		}
		if e.Message == nil {
			return fmt.Errorf("%w: missing message payload", ErrCorrupt)
		}
		if e.Kind == EntryMessage && (e.Message.Failed() || controls[e.ID]) {
			continue
		}
		if err := validateMessage(*e.Message); err != nil {
			return err
		}
		if e.Kind != EntryMessage {
			continue
		}
		for _, call := range e.Message.ToolCalls() {
			result, ok := results[resultKey(e.ID, call.ID)]
			if !ok { // Recovery may still need to deliver this result.
				continue
			}
			if result.Tool.Result == nil {
				return fmt.Errorf("%w: missing tool result", ErrCorrupt)
			}
			r := result.Tool.Result
			content := r.Content
			if len(content) == 0 {
				content = Text("")
			}
			if err := validateMessage(Message{Role: RoleTool, ToolCallID: call.ID, Name: call.Name, Content: content, IsError: r.IsError}); err != nil {
				return err
			}
		}
	}
	return nil
}

func contextUsageAnchorFor(path []Entry, sources []string) *contextUsageAnchor {
	// Only a successful assistant created after the current compaction
	// may anchor this projection. Summarizer usage never appears here.
	entries := make(map[string]Entry, len(sources))
	for _, entry := range path {
		if entry.Kind == EntryCompaction {
			clear(entries)
			continue
		}
		entries[entry.ID] = entry
	}
	for i := len(sources) - 1; i >= 0; i-- {
		entry := entries[sources[i]]
		if entry.Generation != nil && entry.Message != nil && entry.Message.Role == RoleAssistant && !entry.Message.Failed() &&
			entry.Usage.Available && !entry.Usage.InputMissing && !entry.Usage.OutputMissing &&
			entry.Usage.InputTokens >= 0 && entry.Usage.OutputTokens >= 0 && (entry.Usage.InputTokens > 0 || entry.Usage.OutputTokens > 0) {
			return &contextUsageAnchor{index: i, usage: entry.Usage, generation: *entry.Generation}
		}
	}
	return nil
}

// Results may commit out of order within a batch, but a later message must
// never move ahead of an unfinished batch merely because projection sorts it.
func validateToolTimeline(path []Entry) error {
	pending := map[string]ToolCall{}
	completed := map[string]Entry{}
	for _, e := range path {
		switch e.Kind {
		case EntryMessage, EntryContext:
			if e.Message.Failed() {
				continue
			}
			if len(pending) > 0 {
				return fmt.Errorf("%w: message precedes outstanding tool results", ErrIncompleteBatch)
			}
			for _, call := range e.Message.ToolCalls() {
				pending[resultKey(e.ID, call.ID)] = call
			}
		case EntryToolResult:
			key := resultKey(e.Tool.Invocation.AssistantID, e.Tool.Invocation.Call.ID)
			call, ok := pending[key]
			if !ok || !sameJSON(call, e.Tool.Invocation.Call) || completed[key].Tool != nil {
				return fmt.Errorf("%w: out-of-sequence tool result", ErrIncompleteBatch)
			}
			delete(pending, key)
			completed[key] = e
		case EntryToolControl, EntryToolUnresolved:
			key := resultKey(e.Tool.Invocation.AssistantID, e.Tool.Invocation.Call.ID)
			call, ok := pending[key]
			previous := completed[key]
			if !ok || !sameJSON(call, e.Tool.Invocation.Call) || previous.Tool != nil && (e.Kind != EntryToolControl || previous.Kind != EntryToolUnresolved || !sameJSON(previous.Tool.Invocation, e.Tool.Invocation)) {
				return fmt.Errorf("%w: out-of-sequence control", ErrIncompleteBatch)
			}
			if e.Kind == EntryToolControl {
				delete(pending, key)
			}
			completed[key] = e
		case EntryToolResolution:
			key := resultKey(e.Tool.Invocation.AssistantID, e.Tool.Invocation.Call.ID)
			previous, ok := completed[key]
			if !ok || !previous.Tool.NeedsResolution || !sameJSON(previous.Tool.Invocation, e.Tool.Invocation) {
				return fmt.Errorf("%w: resolution without unresolved result", ErrIncompleteBatch)
			}
			if previous.Kind == EntryToolUnresolved {
				delete(pending, key)
			}
			completed[key] = e
		}
	}
	if len(pending) > 0 {
		return ErrIncompleteBatch
	}
	return nil
}

func validateProtocol(messages []Message) error {
	return checkProtocol(messages, true)
}

// validatePreparedProtocol checks ordering after projectRequest has established
// every output message's validity. It must not be used for unvalidated inputs.
func validatePreparedProtocol(messages []Message) error {
	return checkProtocol(messages, false)
}

func checkProtocol(messages []Message, validate bool) error {
	var pending []ToolCall
	for _, message := range messages {
		if validate {
			if err := validateMessage(message); err != nil {
				return err
			}
		}
		if len(pending) > 0 {
			if message.Role != RoleTool || message.ToolCallID != pending[0].ID {
				return fmt.Errorf("%w: expected result %s", ErrIncompleteBatch, pending[0].ID)
			}
			pending = pending[1:]
			continue
		}
		if message.Role == RoleTool {
			return fmt.Errorf("%w: orphan tool result", ErrIncompleteBatch)
		}
		if message.Role == RoleAssistant {
			pending = message.ToolCalls()
		}
	}
	if len(pending) > 0 {
		return ErrIncompleteBatch
	}
	return nil
}
