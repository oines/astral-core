package astral

// Frame identifies one message independently of any storage representation.
type Frame struct {
	ID      string  `json:"id"`
	TurnID  string  `json:"turn_id,omitempty"`
	Message Message `json:"message"`
}

type CallState struct {
	Invocation      Invocation    `json:"invocation"`
	Prepared        bool          `json:"prepared,omitempty"`
	Decision        *ToolDecision `json:"decision,omitempty"`
	Started         bool          `json:"started,omitempty"`
	Completed       *ToolResult   `json:"completed,omitempty"`
	Result          *ToolResult   `json:"result,omitempty"`
	Control         *RunEnd       `json:"control,omitempty"`
	NeedsResolution bool          `json:"needs_resolution,omitempty"`
}

func (s CallState) Complete() bool { return s.Result != nil || s.Control != nil }

// ExecutionState is only the current execution boundary, not a history tree.
type ExecutionState struct {
	ID               string
	Configuration    Configuration
	BatchTools       []ToolDefinition
	Last             *Frame
	Calls            map[string]CallState
	LastRunStatus    string
	LastRunEndReason string
	// HasQueuedInputs counts driving inputs only; passive context cannot wake a run.
	HasQueuedInputs bool
	// QueueOnly lets queued input lead after cancellation before model generation.
	QueueOnly bool
}

func (s ExecutionState) Continuable(queued bool) bool {
	if queued {
		return true
	}
	if s.Last == nil {
		return false
	}
	if s.Last.Message.Role == RoleUser {
		return true
	}
	if s.Last.Message.Role != RoleAssistant || s.controlEnd() != nil {
		return false
	}
	if s.LastRunStatus == "completed" {
		return false
	}
	calls := s.Last.Message.ToolCalls()
	if len(calls) == 0 {
		return false
	}
	for _, call := range calls {
		state := s.Calls[call.ID]
		if state.NeedsResolution || state.Result == nil || !state.Result.Terminate {
			return true
		}
	}
	return false
}
func (s ExecutionState) controlEnd() *RunEnd {
	for _, call := range s.Calls {
		if call.Control != nil {
			return call.Control
		}
	}
	return nil
}

func (s *Session) hasQueuedInputsLocked() bool {
	return s.state.PendingInputs[InputSteer]+s.state.PendingInputs[InputFollowUp] > 0
}

func (s *Session) canContinueLocked() bool {
	if s.hasQueuedInputsLocked() {
		return true
	}
	last := s.lastMessageLocked()
	if last == nil || last.Message == nil {
		return false
	}
	if last.Message.Role == RoleUser {
		return true
	}
	if last.Message.Role != RoleAssistant || s.controlEndLocked(last) != nil ||
		(s.state.LastRun != nil && s.state.LastRun.Status == "completed") {
		return false
	}
	for _, part := range last.Message.Content {
		if part.Type != "tool_call" || part.ToolCall == nil {
			continue
		}
		state := s.toolStateLocked(last.ID, part.ToolCall.ID)
		if state.result != nil && (state.result.Tool == nil || state.result.Tool.Result == nil) ||
			state.control != nil && (state.control.Tool == nil || state.control.Tool.Control == nil) {
			return false
		}
		if state.unresolved != nil || state.result == nil || state.result.Tool.NeedsResolution || !state.result.Tool.Result.Terminate {
			return true
		}
	}
	return false
}

func (s *Session) controlEndLocked(last *Entry) *RunEnd {
	if last == nil || last.Message == nil {
		return nil
	}
	for _, part := range last.Message.Content {
		if part.Type == "tool_call" && part.ToolCall != nil {
			if control := s.toolStateLocked(last.ID, part.ToolCall.ID).control; control != nil && control.Tool != nil {
				return control.Tool.Control
			}
		}
	}
	return nil
}

func (s *Session) batchTools() []ToolDefinition {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry := s.lastMessageLocked(); entry != nil && entry.Generation != nil && entry.Generation.Handoff {
		return []ToolDefinition{handoffDefinition("")}
	}
	if i, ok := s.windowIndex[s.state.Branch.BatchConfigurationID]; ok && s.window[i].Configuration != nil {
		if tools := s.window[i].Configuration.Tools; tools != nil {
			return tools
		}
	}
	return s.configurationLocked().Tools
}
