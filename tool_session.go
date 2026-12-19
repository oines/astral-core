package astral

import (
	"context"
	"errors"
)

// ToolSession is the subset of a Session available to an executing tool.
// Steer and FollowUp only enqueue input. Continue explicitly asks to run.
// A handle survives a natural Run end, but not cancellation or Session closure.
type ToolSession interface {
	InjectContext(context.Context, Input) (InputReceipt, error)
	Steer(context.Context, Input) (InputReceipt, error)
	FollowUp(context.Context, Input) (InputReceipt, error)
	Continue(context.Context) (*Run, error)
}

type toolSessionKey struct{}

// ToolSessionFromContext returns the invoking Session's restricted handle.
// Obtain it in Execute. For later delivery retain the handle, not the call
// context or progress callback. Use a fresh context with an appropriate limit.
func ToolSessionFromContext(ctx context.Context) (ToolSession, bool) {
	view, ok := ctx.Value(toolSessionKey{}).(*toolSession)
	if !ok || view == nil {
		return nil, false
	}
	return view, true
}

// Keep the concrete Session out of the interface, including via type assertion.
// A single scope covers tools across turns up to the next explicit stop.
type toolSession struct {
	owner  *Session
	target ToolSession
	life   context.Context
	cancel context.CancelFunc
}

func (s *Session) toolContext(ctx context.Context) context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || ctx.Err() != nil || s.toolTarget == nil {
		return ctx
	}
	if s.toolView == nil {
		life, cancel := context.WithCancel(s.lifetime)
		s.toolView = &toolSession{owner: s, target: s.toolTarget, life: life, cancel: cancel}
	}
	return context.WithValue(ctx, toolSessionKey{}, s.toolView)
}

func (s *Session) cancelToolInputsLocked() {
	if s.toolView != nil {
		s.toolView.cancel()
		s.toolView = nil
	}
}

// A stop can release the admission lock before its AfterFunc runs. Make the
// lock holder see cancellation immediately, while preserving caller values.
type toolOperation struct {
	context.Context
	life   context.Context
	cancel context.CancelFunc
}

func (op toolOperation) Err() error {
	if op.life.Err() != nil {
		op.cancel()
	}
	return op.Context.Err()
}

// Link outstanding admissions to Stop without tying them to the original Run.
func (v *toolSession) operation(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if v.life.Err() != nil {
		if v.owner.lifetime.Err() != nil {
			return nil, nil, ErrClosed
		}
		return nil, nil, context.Canceled
	}
	op, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(v.life, cancel)
	return toolOperation{op, v.life, cancel}, func() { stop(); cancel() }, nil
}

func (v *toolSession) InjectContext(ctx context.Context, input Input) (InputReceipt, error) {
	ctx, done, err := v.operation(ctx)
	if err != nil {
		return InputReceipt{}, err
	}
	defer done()
	return v.target.InjectContext(ctx, input)
}

func (v *toolSession) Steer(ctx context.Context, input Input) (InputReceipt, error) {
	ctx, done, err := v.operation(ctx)
	if err != nil {
		return InputReceipt{}, err
	}
	defer done()
	return v.target.Steer(ctx, input)
}

func (v *toolSession) FollowUp(ctx context.Context, input Input) (InputReceipt, error) {
	ctx, done, err := v.operation(ctx)
	if err != nil {
		return InputReceipt{}, err
	}
	defer done()
	return v.target.FollowUp(ctx, input)
}

func (v *toolSession) Continue(ctx context.Context) (*Run, error) {
	ctx, done, err := v.operation(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	for {
		run, err := v.target.Continue(ctx)
		if !errors.Is(err, ErrBusy) || v.owner.config.ToolSession != nil {
			return run, err
		}
		// An active Run drains its queue. Standalone maintenance has no
		// such loop. Wait for its boundary only on an explicit Continue.
		s := v.owner
		s.mu.Lock()
		maintenance, active, queued := s.maintenanceDone, s.active != nil, s.hasQueuedInputsLocked()
		s.mu.Unlock()
		if active || !queued {
			return nil, err
		}
		if maintenance != nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-maintenance:
			}
		}
	}
}
