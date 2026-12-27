// Package branchdelete plans backend-independent Rollout branch maintenance.
package branchdelete

import (
	"fmt"
	"sort"

	core "github.com/oines/astral-core"
)

type Node struct {
	ID, ParentID, SessionID string
	History                 bool
}

type Plan struct {
	RolloutID string
	Entire    bool
	Entries   map[string]bool
	Sessions  map[string]bool
}

func Validate(request core.BranchDeleteRequest) error {
	if request.SessionID == "" && request.RolloutID == "" || request.SessionID != "" && (request.RolloutID != "" || request.EntryID != "") {
		return core.ErrInvalid
	}
	return nil
}

// Build sees only one Rollout's metadata, with no conversation bodies loaded.
func Build(request core.BranchDeleteRequest, rollout string, states map[string]core.RuntimeState, nodes []Node) (Plan, error) {
	plan := Plan{RolloutID: rollout, Entries: map[string]bool{}, Sessions: map[string]bool{}}
	if err := Validate(request); err != nil {
		return plan, err
	}
	children := map[string][]string{}
	byID := make(map[string]Node, len(nodes))
	for _, node := range nodes {
		byID[node.ID] = node
		if node.History {
			children[node.ParentID] = append(children[node.ParentID], node.ID)
		}
	}
	var queue []string
	if request.SessionID != "" {
		state, ok := states[request.SessionID]
		if !ok {
			return plan, nil
		}
		plan.Sessions[request.SessionID] = true
		plan.Entire = state.Creation.Projection == nil || state.Creation.ForkMode != core.ForkShared
		if !plan.Entire {
			for _, node := range nodes {
				if node.History && node.SessionID == request.SessionID {
					queue = append(queue, node.ID)
				}
			}
		}
	} else if request.EntryID == "" {
		plan.Entire = true
	} else {
		node, ok := byID[request.EntryID]
		if !ok {
			return plan, nil
		}
		if !node.History {
			return plan, fmt.Errorf("%w: branch root must be a history node", core.ErrInvalid)
		}
		plan.Entire = node.ParentID == ""
		queue = append(queue, node.ID)
	}
	if plan.Entire {
		for id := range states {
			plan.Sessions[id] = true
		}
		for _, node := range nodes {
			plan.Entries[node.ID] = true
		}
		return plan, nil
	}
	for len(queue) > 0 {
		id := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if plan.Entries[id] {
			continue
		}
		plan.Entries[id] = true
		queue = append(queue, children[id]...)
	}
	for id, state := range states {
		if plan.Entries[state.Branch.HeadID] || plan.Entries[state.Creation.ForkEntryID] {
			plan.Sessions[id] = true
		}
	}
	// Operational entries have no tree parent and are owned by their Session.
	// Earlier history by the same writer may be shared by surviving branches.
	for _, node := range nodes {
		if !node.History && plan.Sessions[node.SessionID] {
			plan.Entries[node.ID] = true
		}
	}
	return plan, nil
}

func (p Plan) Result() core.BranchDeleteResult {
	result := core.BranchDeleteResult{RolloutID: p.RolloutID, SessionIDs: []string{}}
	for id := range p.Sessions {
		result.SessionIDs = append(result.SessionIDs, id)
	}
	sort.Strings(result.SessionIDs)
	return result
}

func (p Plan) References(ids ...string) error {
	for _, id := range ids {
		if id != "" && p.Entries[id] {
			return fmt.Errorf("%w: surviving data references branch entry %s", core.ErrConflict, id)
		}
	}
	return nil
}

type references func(...string) error

func (p references) projection(value core.Projection) error {
	if err := p(value.HeadID, value.ConfigurationID, value.CompactionID, value.ThroughID, value.LastMessageID, value.BatchConfigurationID); err != nil {
		return err
	}
	for _, id := range value.ToolEntries {
		if err := p(id); err != nil {
			return err
		}
	}
	for _, tool := range value.Unresolved {
		if err := p(tool.Invocation.AssistantID); err != nil {
			return err
		}
	}
	return nil
}

func (p references) entry(entry core.Entry) error {
	if err := p(entry.ParentID); err != nil {
		return err
	}
	if entry.Created != nil {
		if err := p(entry.Created.ForkEntryID); err != nil {
			return err
		}
		if entry.Created.Projection != nil {
			if err := p.projection(*entry.Created.Projection); err != nil {
				return err
			}
		}
	}
	if entry.Generation != nil {
		if err := p(entry.Generation.ConfigurationID); err != nil {
			return err
		}
	}
	if entry.Compaction != nil {
		if err := p(entry.Compaction.ThroughID); err != nil {
			return err
		}
	}
	if entry.Tool != nil {
		return p(entry.Tool.Invocation.AssistantID)
	}
	return nil
}

func (p references) record(record core.Record) error {
	if err := p.entry(record.Entry); err != nil {
		return err
	}
	if record.Projection != nil {
		return p.projection(*record.Projection)
	}
	return nil
}

// These IDs are the complete set of immutable dependencies inspected by
// Record. Indexed stores can persist them at write time and avoid re-reading
// surviving conversation bodies while planning a deletion.
func RecordLinks(record core.Record) []string {
	ids := []string{}
	collect := references(func(values ...string) error {
		for _, id := range values {
			if id != "" {
				ids = append(ids, id)
			}
		}
		return nil
	})
	_ = collect.record(record)
	return ids
}

func (p Plan) Record(record core.Record) error {
	return references(p.References).record(record)
}

func (p Plan) State(state core.RuntimeState) error {
	if err := references(p.References).projection(state.Branch); err != nil {
		return err
	}
	if err := p.References(state.Creation.ForkEntryID); err != nil {
		return err
	}
	if state.Creation.Projection != nil {
		if err := references(p.References).projection(*state.Creation.Projection); err != nil {
			return err
		}
	}
	for _, tool := range state.Tools {
		for _, entry := range []*core.Entry{tool.Prepared, tool.Authorized, tool.Started, tool.Completed, tool.Result, tool.Control, tool.Unresolved} {
			if entry != nil {
				if err := p.References(entry.ID); err != nil {
					return err
				}
				if err := references(p.References).entry(*entry); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func AttemptLinks(attempt core.ModelAttempt, rollout string) []string {
	ids := []string{}
	if attempt.Input.RolloutID == rollout {
		ids = append(ids, attempt.Input.HeadID, attempt.Input.ConfigurationID)
	}
	if attempt.Outcome != nil && attempt.Outcome.EntryID != "" {
		ids = append(ids, attempt.Outcome.EntryID)
	}
	return ids
}
func (p Plan) Attempt(attempt core.ModelAttempt) error {
	return p.References(AttemptLinks(attempt, p.RolloutID)...)
}
