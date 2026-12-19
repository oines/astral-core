package standardtools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	astral "github.com/oines/astral-core"
)

// CommandCompletionKind identifies internal notices, both passive and driving.
const CommandCompletionKind = "command_sessions"

type commandNotification struct {
	session     astral.ToolSession
	executionID string
	wake        bool
}

// The terminal must have yielded a handle, finished both streams of work,
// and escaped collection. A concurrent write_stdin gets first refusal.
func (s *Set) processReady(p *terminal) {
	if len(p.interaction) == 0 {
		// releaseInteraction will recheck after collection.
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.processes[p.id] != p || p.notification == nil || len(p.interaction) == 0 || p.unavailable {
		return
	}
	if !p.finished() {
		return
	}
	if len(s.completions) == 0 {
		s.workers.Add(1)
		// Coalesce a burst of exits without a polling or per-process worker.
		time.AfterFunc(15*time.Millisecond, s.flushCompletions)
	}
	if s.completions == nil {
		s.completions = make(map[int]*terminal)
	}
	s.completions[p.id] = p
}

func (s *Set) releaseInteraction(p *terminal) {
	p.release()
	s.processReady(p)
}

func (s *Set) flushCompletions() {
	defer s.workers.Done()
	// ToolSessionFromContext returns an opaque, comparable handle bound to
	// one Session lifetime. A Set can serve more than one Session.
	type target struct {
		session astral.ToolSession
		wake    bool
	}
	type command struct {
		id        int
		execution string
	}
	groups := make(map[target][]command)
	s.mu.Lock()
	for id, p := range s.completions {
		if s.closed || s.processes[id] != p || p.unavailable || len(p.interaction) == 0 {
			continue
		}
		n := p.notification
		p.notification = nil
		key := target{n.session, n.wake}
		groups[key] = append(groups[key], command{id, n.executionID})
	}
	s.completions = nil
	s.mu.Unlock()

	for dest, commands := range groups {
		sort.Slice(commands, func(i, j int) bool { return commands[i].id < commands[j].id })
		var text strings.Builder
		text.WriteString("<command_sessions>\n")
		for _, cmd := range commands {
			fmt.Fprintf(&text, "%d: exited\n", cmd.id)
		}
		text.WriteString("Use write_stdin to collect any results you haven't already received.\n")
		text.WriteString("</command_sessions>")
		message := astral.User(text.String())
		message.ContextKind = CommandCompletionKind
		input := astral.Input{ID: "command-exit:" + commands[0].execution}
		if dest.wake {
			input.Message = message
		} else {
			input.Contexts = []astral.Message{message}
		}
		// A passive injection may compact its Session. Do not block other owners.
		s.workers.Go(func() {
			s.deliverCompletion(dest.session, input, dest.wake)
		})
	}
}

func (s *Set) deliverCompletion(session astral.ToolSession, input astral.Input, wake bool) {
	// Async delivery runs outside the tool invocation's panic boundary.
	defer func() {
		if recover() != nil {
			slog.Warn("standardtools: command completion callback panicked", "input_id", input.ID)
		}
	}()
	if s.ctx.Err() != nil {
		return
	}
	var err error
	if wake {
		var receipt astral.InputReceipt
		receipt, err = session.Steer(s.ctx, input)
		if err == nil && receipt.State == astral.InputPending {
			// An active Run consumes the queue. If it already finished the
			// input, there may be nothing left to continue.
			_, err = session.Continue(s.ctx)
			if errors.Is(err, astral.ErrBusy) || errors.Is(err, astral.ErrNotContinuable) {
				return
			}
		}
	} else {
		_, err = session.InjectContext(s.ctx, input)
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, astral.ErrClosed) {
		slog.Warn("standardtools: command completion failed", "input_id", input.ID, "error", err)
	}
}
