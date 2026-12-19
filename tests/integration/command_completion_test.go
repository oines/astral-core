package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	core "github.com/oines/astral-core"
	"github.com/oines/astral-core/standardtools"
	"github.com/oines/astral-core/store/memory"
)

// Only the backend is simulated. The real exec_command and write_stdin tools
// run through the Session, including the per-invocation ToolSession handle.
type completionBackend struct {
	done chan struct{}
	exit func()
	code int
}

func (p *completionBackend) FileSystem(context.Context, core.Invocation) (standardtools.FileSystem, error) {
	return nil, errors.New("unexpected filesystem request")
}
func (p *completionBackend) StartProcess(context.Context, core.Invocation, standardtools.ProcessRequest) (standardtools.Process, error) {
	return p, nil
}
func (p *completionBackend) Output() io.ReadCloser {
	<-p.done
	return io.NopCloser(strings.NewReader("private output"))
}
func (p *completionBackend) Wait() (int, error)                  { <-p.done; return p.code, nil }
func (p *completionBackend) Write(context.Context, []byte) error { p.exit(); return nil }
func (p *completionBackend) Interrupt(context.Context) error     { p.exit(); return nil }
func (p *completionBackend) Terminate(context.Context) error     { p.exit(); return nil }

func completionSession(t *testing.T, m *testModel, code int) (*core.Session, func()) {
	t.Helper()
	done := make(chan struct{})
	exit := sync.OnceFunc(func() { close(done) })
	set, err := standardtools.New(&completionBackend{done: done, exit: exit, code: code})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := set.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	cfg := testConfig(m, memory.New())
	cfg.Tools = set.Tools()
	return newSession(t, newSessions(t, cfg), core.SessionOptions{}), exit
}

func commandResultAt(t *testing.T, s *core.Session, index int) standardtools.CommandResult {
	t.Helper()
	results := toolResults(s)
	var result standardtools.CommandResult
	if len(results) <= index || results[index].IsError || json.Unmarshal(results[index].Details, &result) != nil {
		t.Fatalf("missing or invalid command result %d in %+v", index, results)
	}
	return result
}

func TestCommandCompletion(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wake, busy bool
		code       int
	}{
		{name: "passive"},
		{name: "idle", wake: true},
		{name: "idle-failure", wake: true, code: 7},
		{name: "busy", wake: true, busy: true},
		{name: "busy-failure", wake: true, busy: true, code: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ready, resume := make(chan struct{}), make(chan struct{})
				var id int
				m := model(func(ctx context.Context, n int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
					switch n {
					case 1:
						args := `{"cmd":"test","yield_time_ms":250}`
						if tc.wake {
							args = `{"cmd":"test","yield_time_ms":250,"wake_on_exit":true}`
						}
						return calls(call("launch", "exec_command", args)), nil
					case 2:
						if tc.busy {
							close(ready)
							select {
							case <-resume:
							case <-ctx.Done():
								return core.Reply{}, ctx.Err()
							}
						}
					case 3:
						return calls(call("collect", "write_stdin", fmt.Sprintf(`{"session_id":%d,"chars":""}`, id))), nil
					}
					return answer("done"), nil
				})
				s, exit := completionSession(t, m, tc.code)
				run := start(t, s, "launch")
				if tc.busy {
					signal(t, ready)
				} else {
					waitOK(t, run)
				}
				id = commandResultAt(t, s, 0).SessionID
				if id == 0 {
					t.Fatal("command did not yield a session")
				}
				exit()
				// Advance virtual time past the completion batching interval.
				time.Sleep(time.Second)
				if tc.busy {
					close(resume)
					waitOK(t, run)
				}
				if !tc.wake {
					if len(m.observed()) != 2 || s.Snapshot().Running {
						t.Fatal("default completion started model work")
					}
					waitOK(t, start(t, s, "check"))
				}
				time.Sleep(time.Second)
				reqs := m.observed()
				if len(reqs) != 4 || s.Snapshot().Running {
					t.Fatalf("got %d model requests, want 4", len(reqs))
				}
				want := fmt.Sprintf("%d: exited", id)
				text := requestText(reqs[2])
				if strings.Count(text, want) != 1 || !strings.Contains(text, "write_stdin") || strings.Contains(text, "private output") {
					t.Fatalf("unexpected command notice: %q", text)
				}
				var notices int
				for _, e := range entries(s) {
					if e.Message == nil || e.Message.ContextKind != standardtools.CommandCompletionKind {
						continue
					}
					notices++
					if e.Message.Role != core.RoleUser || (tc.wake && e.Kind != core.EntryMessage) || (!tc.wake && e.Kind != core.EntryContext) {
						t.Fatalf("unexpected notice %s: %+v", e.Kind, e.Message)
					}
					if tc.wake && (e.RunID == run.ID()) != tc.busy {
						t.Fatalf("completion delivered to wrong run: %q, original %q", e.RunID, run.ID())
					}
				}
				got := commandResultAt(t, s, 1)
				if notices != 1 || got.ExitCode == nil || *got.ExitCode != tc.code || got.Output != "private output" {
					t.Fatalf("notices=%d, collected %+v", notices, got)
				}
			})
		})
	}
}

func TestCommandCompletionSuppressed(t *testing.T) {
	for _, mode := range []string{"synchronous", "polling", "collected", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var id int
				m := model(func(_ context.Context, n int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
					switch n {
					case 1:
						return calls(call("launch", "exec_command", `{"cmd":"test","yield_time_ms":250,"wake_on_exit":true}`)), nil
					case 3:
						return calls(call("manual", "write_stdin", fmt.Sprintf(`{"session_id":%d,"chars":""}`, id))), nil
					}
					return answer("done"), nil
				})
				s, exit := completionSession(t, m, 0)
				if mode == "synchronous" {
					exit()
				}
				waitOK(t, start(t, s, "launch"))
				got := commandResultAt(t, s, 0)
				id = got.SessionID
				if (mode == "synchronous") != (id == 0) {
					t.Fatalf("unexpected launch result %+v", got)
				}
				wantRequests := 2
				switch mode {
				case "polling", "collected":
					// Either finish while a poll is waiting, or collect a finished
					// command before the pending batch timer can fire.
					if mode == "collected" {
						exit()
						synctest.Wait()
					}
					poll := start(t, s, "poll")
					synctest.Wait()
					exit()
					waitOK(t, poll)
					got = commandResultAt(t, s, 1)
					wantRequests = 4
				case "canceled":
					s.Cancel()
					exit()
				}
				if mode != "canceled" && (got.ExitCode == nil || *got.ExitCode != 0 || got.Output != "private output") {
					t.Fatalf("expected direct collection, got %+v", got)
				}
				time.Sleep(time.Second)
				if n := len(m.observed()); n != wantRequests {
					t.Fatalf("unexpected activation: %d requests, want %d", n, wantRequests)
				}
				for _, e := range entries(s) {
					if e.Message != nil && e.Message.ContextKind == standardtools.CommandCompletionKind {
						t.Fatalf("unexpected completion: %+v", e.Message)
					}
				}
			})
		})
	}
}

func TestCommandCompletionCoalescesSimultaneousExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := model(func(_ context.Context, n int, _ core.Request, _ func(core.ModelEvent)) (core.Reply, error) {
			if n == 1 {
				const args = `{"cmd":"test","yield_time_ms":250,"wake_on_exit":true}`
				return calls(call("first", "exec_command", args), call("second", "exec_command", args)), nil
			}
			return answer("done"), nil
		})
		s, exit := completionSession(t, m, 0)
		initial := waitOK(t, start(t, s, "launch both"))
		first, second := commandResultAt(t, s, 0).SessionID, commandResultAt(t, s, 1).SessionID
		if first == 0 || second == 0 || first == second {
			t.Fatalf("expected distinct running sessions, got %d and %d", first, second)
		}
		// Both backend processes share the exit gate and finish at the same virtual instant.
		exit()
		time.Sleep(time.Second)
		reqs := m.observed()
		if len(reqs) != 3 || s.Snapshot().Running {
			t.Fatalf("expected one additional model request, got %d total", len(reqs))
		}
		var wakes, notices int
		for _, e := range entries(s) {
			if e.Kind == core.EntryRun && e.Run.Status == "started" && e.Run.ID != initial.RunID {
				wakes++
			}
			if e.Kind == core.EntryMessage && e.Message.ContextKind == standardtools.CommandCompletionKind {
				notices++
			}
		}
		if wakes != 1 || notices != 1 {
			t.Fatalf("got %d new runs and %d notices, want one each", wakes, notices)
		}
		text := requestText(reqs[2])
		for _, id := range []int{first, second} {
			if strings.Count(text, fmt.Sprintf("\n%d: exited\n", id)) != 1 {
				t.Fatalf("expected a single exit for session %d in %q", id, text)
			}
		}
	})
}
