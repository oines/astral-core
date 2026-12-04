package astral

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"
)

func (s *Session) appendLocked(ctx context.Context, drafts ...Entry) error {
	return s.commitLocked(ctx, drafts, nil)
}

func (s *Session) commitLocked(ctx context.Context, drafts []Entry, attempts []AttemptMutation) error {
	_, err := s.commitEntriesLocked(ctx, drafts, attempts)
	return err
}

func (s *Session) commitEntriesLocked(ctx context.Context, drafts []Entry, attempts []AttemptMutation) ([]Entry, error) {
	var entries []Entry
	var err error
	if len(drafts) > 0 {
		entries, err = s.prepareEntriesLocked(drafts)
	}
	if err != nil {
		return nil, err
	}
	for i := range attempts {
		if attempts[i].Create != nil {
			attempts[i].Create = clone(attempts[i].Create)
			attempts[i].Create.Version = s.state.Version + 1
		}
	}
	commit := Commit{ID: newID(), ExpectedVersion: s.state.Version, Entries: entries, Attempts: attempts}
	digest, err := commit.Digest()
	if err != nil {
		return nil, err
	}
	receipt, commitErr := s.config.Store.Commit(ctx, s.id, commit)
	if commitErr != nil {
		check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		receipt, err = s.config.Store.LookupCommit(check, s.id, commit.ID)
		cancel()
		if err != nil {
			return nil, commitErr
		}
	}
	if receipt.CommitID != commit.ID || receipt.Digest != digest || receipt.Version != s.state.Version+1 {
		return nil, fmt.Errorf("%w: commit receipt mismatch", ErrCorrupt)
	}
	if receipt.CurrentVersion != s.state.Version+1 {
		return nil, fmt.Errorf("%w: another owner advanced this session", ErrConflict)
	}
	confirmed, err := commit.Confirmed(receipt)
	if err != nil {
		return nil, err
	}
	next, records, err := ReduceBorrowed(s.state, confirmed)
	if err != nil {
		return nil, err
	}
	entries = confirmed.Entries
	s.state = next
	if s.rolloutID == "" {
		s.rolloutID = next.RolloutID
	}
	compacting := false
	addedBytes := 0
	for _, record := range records {
		e := record.Entry
		if e.IsHistory() {
			s.windowIndex[e.ID] = len(s.window)
			s.window = append(s.window, e)
			// Only confirmed entries have their final Store-assigned sequence.
			b, _ := json.Marshal(e)
			addedBytes += len(b)
		}
		compacting = compacting || e.Kind == EntryCompaction
	}
	if compacting {
		s.pruneWindow()
	} else {
		s.windowBytes += addedBytes
	}
	close(s.changed)
	s.changed = make(chan struct{})
	for _, e := range entries {
		s.publishLocked(Event{Type: EventCommitted, EntryID: e.ID, RunID: e.RunID, TurnID: e.TurnID})
		if e.Kind == EntryContext {
			s.publishLocked(Event{Type: EventContextApplied, EntryID: e.ID, InputID: e.InputID, RunID: e.RunID, Message: e.Message})
		}
		if e.Kind == EntryToolResult || e.Kind == EntryToolControl || e.Kind == EntryToolUnresolved {
			s.publishLocked(Event{Type: EventToolEnd, EntryID: e.ID, RunID: e.RunID, TurnID: e.TurnID, ToolCallID: e.Tool.Invocation.Call.ID, ExecutionID: e.Tool.Invocation.ExecutionID})
		}
	}
	return entries, nil
}

// prepareEntriesLocked admits a draft without mutating state or writing it.
// Steering uses the same envelope sizing as the eventual atomic append.
func (s *Session) prepareEntriesLocked(drafts []Entry) ([]Entry, error) {
	if len(drafts) == 0 {
		return nil, fmtInvalid("empty commit")
	}
	entries, err := copyJSON(drafts)
	if err != nil {
		return nil, err
	}
	head := s.state.Branch.HeadID
	for i := range entries {
		e := &entries[i]
		if e.ID == "" {
			e.ID = newID()
		}
		if e.Time.IsZero() {
			e.Time = time.Now().UTC()
		}
		e.Sequence = 0
		e.SessionID = s.id
		e.Version = s.state.Version + 1
		if e.IsHistory() {
			e.ParentID = head
			head = e.ID
		} else {
			e.ParentID = ""
		}
	}
	// Context memory is independent of archived history. Reject oversized new
	// messages before model-declared tools can execute; bounded result admission
	// handles delivery after an actual tool execution separately.
	added := 0
	compacting := false
	for _, e := range entries {
		if e.IsHistory() {
			e.Sequence = math.MaxInt64 // conservative size before the Store assigns order
			b, _ := json.Marshal(e)
			added += len(b)
		}
		compacting = compacting || e.Kind == EntryCompaction
	}
	if !compacting && s.windowBytes+added > 2*s.config.MaxContextBytes {
		return nil, &BudgetError{Input: s.windowBytes + added, Window: 2 * s.config.MaxContextBytes}
	}
	return entries, nil
}
func (s *Session) append(ctx context.Context, entries ...Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendLocked(ctx, entries...)
}
func (s *Session) setWindow(entries []Entry, size int) {
	s.window = entries
	s.windowBytes = size
	s.windowIndex = make(map[string]int, len(entries))
	for i, e := range entries {
		s.windowIndex[e.ID] = i
	}
}
func (s *Session) pruneWindow() {
	p := s.state.Branch
	if p.ThroughID == "" {
		return
	}
	through, ok := s.windowIndex[p.ThroughID]
	if !ok {
		panic("missing committed context boundary")
	}
	keep := map[string]bool{p.ConfigurationID: true, p.CompactionID: true, p.ThroughID: true, p.LastMessageID: true, p.BatchConfigurationID: true}
	out := make([]Entry, 0, len(s.window)-through+len(keep))
	for _, id := range p.ToolEntries {
		keep[id] = true
	}
	for i, e := range s.window {
		if i > through || keep[e.ID] {
			out = append(out, e)
		}
	}
	s.setWindow(out, encodedEntriesSize(out))
}
func (s *Session) loadWindow(ctx context.Context, state RuntimeState) ([]Entry, int, error) {
	entries, size, err := loadContextWindow(ctx, s.config.Store, state.RolloutID, state.Branch, s.config.MaxContextBytes)
	if err == nil {
		err = validateWindowBodies(entries)
	}
	return entries, size, err
}

// ReadContext projects one immutable node's bounded context, independent of a
// live Session head. Attempts and branch clones share this reference contract.
func ReadContext(ctx context.Context, store Store, rolloutID, headID string, maxBytes int) (Context, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultContextBytes
	}
	head, err := store.Get(ctx, rolloutID, headID)
	if err != nil {
		return Context{}, err
	}
	if head.Projection == nil || head.Projection.HeadID != headID {
		return Context{}, fmt.Errorf("%w: context head is not a history node", ErrCorrupt)
	}
	entries, _, err := loadContextWindow(ctx, store, rolloutID, *head.Projection, maxBytes)
	if err != nil {
		return Context{}, err
	}
	return project(entries)
}

// A Store with encoded records can report their size when decoding them. Other
// Stores keep the same byte budget by measuring the entries once after reading.
type sizedEntryStore interface {
	GetSized(context.Context, string, string) (Record, int, error)
	ScanSized(context.Context, string, Query) (Page, int, error)
}

func encodedEntrySize(entry Entry) int {
	data, _ := json.Marshal(entry)
	return len(data)
}

func encodedEntriesSize(entries []Entry) int {
	var size int
	for _, entry := range entries {
		size += encodedEntrySize(entry)
	}
	return size
}

func loadContextWindow(ctx context.Context, store Store, rolloutID string, p Projection, maxBytes int) ([]Entry, int, error) {
	if p.HeadID == "" {
		return nil, 0, nil
	}
	sized, _ := store.(sizedEntryStore)
	seen := map[string]bool{}
	var entries []Entry
	size := 0
	cursor := ""
	for {
		query := Query{PathHead: p.HeadID, StopID: p.ThroughID, Cursor: cursor, Limit: DefaultPageSize, MaxBytes: 2 * maxBytes}
		var page Page
		var pageBytes int
		var err error
		if sized != nil {
			page, pageBytes, err = sized.ScanSized(ctx, rolloutID, query)
		} else {
			page, err = store.Scan(ctx, rolloutID, query)
			for _, record := range page.Records {
				pageBytes += encodedEntrySize(record.Entry)
			}
		}
		if err != nil {
			return nil, 0, err
		}
		size += pageBytes
		if size > 2*maxBytes {
			return nil, 0, ErrBudget
		}
		for _, r := range page.Records {
			entries = append(entries, r.Entry)
			seen[r.Entry.ID] = true
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	references := []string{p.ConfigurationID, p.CompactionID, p.ThroughID, p.LastMessageID, p.BatchConfigurationID}
	for _, id := range p.ToolEntries {
		references = append(references, id)
	}
	for _, id := range references {
		if id == "" || seen[id] {
			continue
		}
		var r Record
		var entryBytes int
		var err error
		if sized != nil {
			r, entryBytes, err = sized.GetSized(ctx, rolloutID, id)
		} else {
			r, err = store.Get(ctx, rolloutID, id)
			entryBytes = encodedEntrySize(r.Entry)
		}
		if err != nil {
			return nil, 0, err
		}
		size += entryBytes
		if size > 2*maxBytes {
			return nil, 0, ErrBudget
		}
		entries = append(entries, r.Entry)
		seen[id] = true
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Sequence < entries[j].Sequence })
	return entries, size, nil
}

// State returns the exact bounded checkpoint, not a model-generated summary.
func (s *Session) State() RuntimeState { s.mu.Lock(); defer s.mu.Unlock(); return clone(s.state) }

// Statistics reports retained working data without reading archived history.
type Statistics struct {
	ContextEntries int
	ContextBytes   int
	ToolCalls      int
	Approvals      int
}

func (s *Session) Stats() Statistics {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Statistics{ContextEntries: len(s.window), ContextBytes: s.windowBytes, ToolCalls: len(s.state.Tools), Approvals: len(s.state.Approvals)}
}

// Reload requires the host to re-establish exclusive execution ownership first.
func (s *Session) Reload(ctx context.Context) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if s.busyLocked() {
		return ErrBusy
	}
	state, err := s.config.Store.LoadState(ctx, s.id)
	if err != nil {
		return err
	}
	window, size, err := s.loadWindow(ctx, state)
	if err != nil {
		return err
	}
	s.state = state
	s.setWindow(window, size)
	close(s.changed)
	s.changed = make(chan struct{})
	return nil
}
