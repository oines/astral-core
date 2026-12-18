package integration_test

import (
	"context"
	"strings"
	"testing"

	astral "github.com/oines/astral-core"
	"github.com/oines/astral-core/store/memory"
)

func TestCompactionBoundaryEndToEndRebuildAndForcedSecondCompaction(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	m := model(func(_ context.Context, _ int, r astral.Request, _ func(astral.ModelEvent)) (astral.Reply, error) {
		if r.SystemPrompt == "summary" {
			return answer("compacted summary"), nil
		}
		return answer("assistant reply"), nil
	})
	m.estimator = contentEstimate
	m.spec.ContextWindow = 2000
	m.spec.MaxOutputTokens = 200
	c := testConfig(m, store)
	c.Compaction = astral.CompactionPolicy{KeepRecentTokens: 100, OutputTokens: 100, SystemPrompt: "summary"}
	s := newSession(t, newSessions(t, c), astral.SessionOptions{ID: "boundary-e2e"})

	// Build 3 turns and explicitly compact.
	for _, text := range []string{
		"turn one " + strings.Repeat("a", 120),
		"turn two " + strings.Repeat("b", 120),
		"turn three " + strings.Repeat("c", 120),
	} {
		waitOK(t, start(t, s, text))
	}
	rec, err := s.Compact(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.BoundaryNotice != astral.DefaultCompactionBoundaryNotice {
		t.Fatalf("expected default boundary notice on compaction record, got %q", rec.BoundaryNotice)
	}
	view, err := s.InspectContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Request.Messages) < 3 ||
		view.Request.Messages[0].ContextKind != "summary" ||
		view.Request.Messages[1].ContextKind != "compaction.boundary" ||
		view.Request.Messages[1].Content[0].Text != astral.DefaultCompactionBoundaryNotice {
		t.Fatalf("boundary notice not placed directly between summary and retained history: %+v", view.Request.Messages)
	}

	// Run another turn after compaction and verify frozen attempt RebuildRequest succeeds.
	waitOK(t, start(t, s, "post-compaction turn"))
	page, err := s.Attempts().Scan(ctx, astral.AttemptQuery{Limit: 20, MaxBytes: astral.DefaultContextBytes})
	if err != nil || len(page.Attempts) == 0 {
		t.Fatalf("scan attempts: %v", err)
	}
	latest := page.Attempts[len(page.Attempts)-1]
	rebuilt, err := s.Attempts().Request(ctx, latest.ID)
	if err != nil {
		t.Fatalf("RebuildRequest after compaction failed: %v", err)
	}
	if len(rebuilt.Messages) < 3 || rebuilt.Messages[0].ContextKind != "summary" || rebuilt.Messages[1].ContextKind != "compaction.boundary" {
		t.Fatalf("rebuilt post-compaction request missing boundary notice: %+v", rebuilt.Messages)
	}

	// Trigger a second compaction and verify only a single summary + boundary remain (no duplication).
	waitOK(t, start(t, s, "second wave "+strings.Repeat("d", 120)))
	if _, err := s.Compact(ctx, ""); err != nil {
		t.Fatalf("second compaction failed: %v", err)
	}
	view2, err := s.InspectContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(requestText(view2.Request), astral.DefaultHistoryEndNotice) != 1 {
		t.Fatal("expected one closing marker after repeated compaction")
	}
	boundaryCount := 0
	for _, msg := range view2.Request.Messages {
		if msg.ContextKind == "compaction.boundary" {
			boundaryCount++
		}
	}
	if boundaryCount != 1 || view2.Request.Messages[0].ContextKind != "summary" || view2.Request.Messages[1].ContextKind != "compaction.boundary" {
		t.Fatalf("expected exactly one summary + boundary after second compaction, got count=%d msgs=%+v", boundaryCount, view2.Request.Messages)
	}
}
