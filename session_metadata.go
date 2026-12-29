package astral

import (
	"context"
	"time"
)

// SessionMetadataReader is an optional batch read for a directory page. It
// returns committed facts, not live execution status. Missing IDs are absent,
// invalid sessions carry their own Err, and query failures fail the call.
type SessionMetadataReader interface {
	ReadSessionMetadata(context.Context, []string) (map[string]SessionMetadata, error)
}

// SessionMetadata omits the prompt, tools, message bodies and active context.
type SessionMetadata struct {
	RolloutID, HeadID, ConfigurationID string
	Version                            uint64
	HeadTime                           time.Time
	Selection                          ModelSelection
	LastRun                            *RunRecord
	HasUnresolved, HasPendingApproval  bool
	Err                                error
}

// HasPendingApproval reports an undecided request whose tool is still waiting.
func (s RuntimeState) HasPendingApproval() bool {
	if len(s.Approvals) == 0 {
		return false
	}
	for _, work := range s.Tools {
		if work.Prepared == nil || work.Prepared.Tool == nil || work.Result != nil || work.Control != nil || work.Unresolved != nil {
			continue
		}
		if approval, ok := s.Approvals[work.Prepared.Tool.Invocation.ExecutionID]; ok && approval.Decision == nil {
			return true
		}
	}
	return false
}
