package integration_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	core "github.com/oines/astral-core"
)

type batchCrashStore struct {
	core.Store
	phase string
}

func (s batchCrashStore) Commit(ctx context.Context, id string, c core.Commit) (core.Receipt, error) {
	for _, e := range c.Entries {
		if e.Compaction == nil || e.Compaction.OmittedToolBatchID == "" {
			continue
		}
		// Simulate process death on either side of the atomic SQLite write.
		// Intentionally skip all deferred cleanup and acknowledgement handling.
		if s.phase == "before" {
			os.Exit(93)
		}
		if _, err := s.Store.Commit(ctx, id, c); err != nil {
			return core.Receipt{}, err
		}
		os.Exit(93)
	}
	return s.Store.Commit(ctx, id, c)
}

func TestParallelBatchOmissionCrash(t *testing.T) {
	if phase := os.Getenv("ASTRAL_BATCH_CRASH_PHASE"); phase != "" {
		st, closeStore := durableStore(t, "sqlite", os.Getenv("ASTRAL_BATCH_CRASH_DIR"))
		defer closeStore()
		cfg, m := batchPressureConfig(batchCrashStore{st, phase}, 3200)
		cfg.Compaction.ToolBatchOverflowNotice = "original notice"
		s := newSession(t, newSessions(t, cfg), core.SessionOptions{ID: "batch-crash"})
		generate := m.generate
		m.generate = func(ctx context.Context, n int, r core.Request, emit func(core.ModelEvent)) (core.Reply, error) {
			if n == 1 {
				if _, err := s.Steer(ctx, core.Input{ID: "steer", Message: core.User("preserve steering")}); err != nil {
					return core.Reply{}, err
				}
			}
			return generate(ctx, n, r, emit)
		}
		waitOK(t, start(t, s, "read files"))
		t.Fatal("missed batch commit")
	}
	for _, phase := range []string{"before", "after"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			dir := t.TempDir()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestParallelBatchOmissionCrash$")
			cmd.Env = append(os.Environ(), "ASTRAL_BATCH_CRASH_DIR="+dir, "ASTRAL_BATCH_CRASH_PHASE="+phase)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 93 {
				t.Fatalf("expected crash, got %v: %s", err, out)
			}
			st, closeStore := durableStore(t, "sqlite", dir)
			defer closeStore()
			cfg, m := batchPressureConfig(st, 3200)
			cfg.Compaction.ToolBatchOverflowNotice = "new notice"
			m.generate = func(context.Context, int, core.Request, func(core.ModelEvent)) (core.Reply, error) {
				return answer("finished"), nil
			}
			s, err := newSessions(t, cfg).OpenSession(ctx, "batch-crash")
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := s.LookupInput(ctx, "steer")
			if err != nil {
				t.Fatal(err)
			}
			state := s.State()
			wantNotice, wantCalls := "new notice", 2
			if phase == "before" {
				if receipt.State != core.InputPending || state.Branch.CompactionID != "" || state.CurrentAttemptID != "" {
					t.Fatal("partial write before commit")
				}
			} else {
				if receipt.State != core.InputApplied || state.Branch.CompactionID == "" || state.CurrentAttemptID == "" {
					t.Fatal("partial write after commit")
				}
				wantNotice, wantCalls = "original notice", 1
			}
			run, err := s.Continue(ctx)
			if err != nil {
				t.Fatal(err)
			}
			waitOK(t, run)
			requests := m.observed()
			if len(requests) != wantCalls || len(toolResults(s)) != 3 {
				t.Fatalf("replayed tool or model work: %d calls", len(requests))
			}
			text := requestText(requests[len(requests)-1])
			if strings.Count(text, "preserve steering") != 1 || strings.Count(text, wantNotice) != 1 {
				t.Fatalf("recovery lost the chosen input and notice: %s", text)
			}
		})
	}
}
