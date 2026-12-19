package astral

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ContextReminder fires once per compaction cycle at a fraction of the
// active compaction threshold. Prompt can use the placeholders in contracts.md.
type ContextReminder struct {
	Threshold float64
	Prompt    string
}

// HandoffPolicy enables a native exclusive tool. A nil Reminders slice
// selects the default reminder, an empty slice suppresses reminders.
type HandoffPolicy struct {
	ToolDescription string
	Reminders       []ContextReminder
	BoundaryNotice  string
}

const defaultHandoffHistoryEnd = "End of retained history. Your handoff has already completed successfully. Continue from the current state without repeating it."

const (
	HandoffReminderKind       = "handoff.reminder"
	handoffVersion            = "core.handoff.v1"
	defaultHandoffDescription = `Hand off your work to your future self.

Use this tool to clear your active context window and continue in
the same session and run. Your summary and any recent messages you
choose to keep will become your working context.

Consider a handoff at a natural transition in your work, when earlier
details are no longer useful, or before requesting large tool results.

Write a self-contained summary. Start with what you are trying to
accomplish, where things stand, and what to do next. Preserve the
user's constraints and corrections, key decisions and their rationale,
confirmed results, and anything still unresolved. Distinguish completed
actions from plans and uncertain outcomes.

After a successful handoff, you will automatically continue from your
summary. This tool does not delegate work or end the current run.`
	handoffRecentBoundary  = " The following messages are verbatim recent history from before the handoff."
	defaultHandoffBoundary = "You cleared your context window using handoff. You wrote the preceding summary to carry your work forward. You are continuing the same task in the same session and run. Continue from that state, taking into account any subsequent messages."
	defaultReminder        = `<context_status>
Context usage: {{used_tokens}} / {{context_window}} tokens ({{usage_percent}}%).
Tokens until automatic compaction: {{tokens_until_compaction}}.
Consider using handoff at a natural transition to preserve the current state and free space. If you can finish the current task directly, finish normally.
</context_status>`
)

func (s *Session) handoffPolicy(ctx context.Context) (policy *HandoffPolicy, err error) {
	policy = s.config.Compaction.Handoff
	if resolve := s.config.Compaction.ResolveHandoff; resolve != nil {
		defer func() {
			if cause := recover(); cause != nil {
				policy = nil
				err = fmt.Errorf("handoff policy resolver panicked: %v", cause)
			}
		}()
		policy, err = resolve(ctx)
		if err != nil {
			return nil, err
		}
	}
	if policy != nil {
		if _, exists := s.tools["handoff"]; exists {
			return nil, fmtInvalid("native handoff conflicts with host tool")
		}
		for _, r := range policy.Reminders {
			if !(r.Threshold > 0 && r.Threshold <= 1) || strings.TrimSpace(r.Prompt) == "" {
				return nil, fmtInvalid("invalid handoff reminder")
			}
		}
	}
	return policy, nil
}

func handoffDefinition(description string) ToolDefinition {
	if description == "" {
		description = defaultHandoffDescription
	}
	return ToolDefinition{
		Name: "handoff", Version: handoffVersion, Description: description, Exclusive: true, Sequential: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string","minLength":1,"description":"Write the summary your future self will need to continue the work accurately."},"keep_recent":{"type":"boolean","default":true,"description":"Keep recent messages and tool results alongside your summary. Set to false to continue from the summary alone and free more space."}},"required":["summary"],"additionalProperties":false}`),
	}
}

func nativeHandoff(d ToolDefinition) bool { return d.Name == "handoff" && d.Version == handoffVersion }

type handoffArgs struct {
	Summary    string `json:"summary"`
	KeepRecent *bool  `json:"keep_recent"`
}

func readHandoff(call ToolCall) (handoffArgs, error) {
	var args handoffArgs
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		return args, err
	}
	args.Summary = strings.TrimSpace(args.Summary)
	if args.Summary == "" {
		return args, fmtInvalid("handoff requires a nonempty summary")
	}
	return args, nil
}

// Only a complete, successful, exclusive invocation from a frozen request
// offering the native tool can change the window. A checkpoint consumes it.
func pendingHandoff(path []Entry, runID string) *Entry {
	for i := len(path) - 1; i >= 0; i-- {
		e := &path[i]
		switch e.Kind {
		case EntryCompaction, EntryMessage:
			return nil
		case EntryToolResult:
			if e.RunID != runID || e.Tool.Invocation.Call.Name != "handoff" || e.Tool.Result.IsError || e.Tool.Result.Outcome != OutcomeSucceeded {
				return nil
			}
			for j := i - 1; j >= 0; j-- {
				if path[j].ID == e.Tool.Invocation.AssistantID && path[j].Generation != nil && path[j].Generation.Handoff {
					return e
				}
			}
			return nil
		}
	}
	return nil
}

func (s *Session) draftHandoff(ctx context.Context, model Model, path []Entry, receipt *Entry, policy *HandoffPolicy, keepTokens int) (CompactionRecord, error) {
	inv := receipt.Tool.Invocation
	args, err := readHandoff(inv.Call)
	if err != nil {
		return CompactionRecord{}, err
	}
	notice := defaultHandoffBoundary
	if policy != nil && policy.BoundaryNotice != "" {
		notice = policy.BoundaryNotice
	}
	record := CompactionRecord{HandoffID: inv.AssistantID, ThroughID: receipt.ID, Summary: args.Summary, BoundaryNotice: notice, ModelID: model.Spec().ID, ModelRevision: model.Spec().Revision}
	if args.KeepRecent != nil && !*args.KeepRecent {
		return record, nil
	}

	// Select complete groups from what the agent actually saw. The staged
	// assistant/receipt pair is hidden by this checkpoint, even on replay.
	end := slices.IndexFunc(path, func(e Entry) bool { return e.ID == inv.AssistantID })
	view, err := projectPath(path[:end], false, false)
	if err != nil {
		return CompactionRecord{}, err
	}
	groups := contextGroups(view.Request.Messages)
	start, err := s.recentStart(ctx, model, view.Request.Messages, groups, keepTokens)
	if err != nil {
		return CompactionRecord{}, err
	}
	for start < len(view.Sources) {
		idx := slices.IndexFunc(path, func(e Entry) bool { return e.ID == view.Sources[start] })
		if idx < 1 {
			return CompactionRecord{}, ErrCorrupt
		}
		if path[idx].Kind != EntryCompaction {
			record.ThroughID = path[idx-1].ID
			record.BoundaryNotice += handoffRecentBoundary
			record.HistoryEndNotice = s.config.Compaction.HistoryEndNotice
			if strings.TrimSpace(record.HistoryEndNotice) == "" {
				record.HistoryEndNotice = defaultHandoffHistoryEnd
			}
			break
		}
		start++
	}
	return record, nil
}

type reminderMetadata struct {
	Threshold float64 `json:"threshold"`
}

func (p *HandoffPolicy) reminder(used, window, trigger int, previous float64) *Message {
	if trigger <= 0 {
		return nil
	}
	reminders := p.Reminders
	if reminders == nil {
		reminders = []ContextReminder{{0.8, defaultReminder}}
	}
	var selected ContextReminder
	for _, r := range reminders {
		if r.Threshold > previous && r.Threshold > selected.Threshold && float64(used)/float64(trigger) >= r.Threshold {
			selected = r
		}
	}
	if selected.Threshold == 0 {
		return nil
	}
	body := strings.NewReplacer(
		"{{used_tokens}}", strconv.Itoa(used),
		"{{context_window}}", strconv.Itoa(window),
		"{{usage_percent}}", fmt.Sprintf("%.1f", 100*float64(used)/float64(window)),
		"{{remaining_tokens}}", strconv.Itoa(window-used),
		"{{compaction_threshold}}", strconv.Itoa(trigger),
		"{{tokens_until_compaction}}", strconv.Itoa(trigger-used),
	).Replace(selected.Prompt)
	meta, _ := json.Marshal(reminderMetadata{selected.Threshold})
	return &Message{Role: RoleUser, ContextKind: HandoffReminderKind, Metadata: meta, Content: Text(body)}
}
