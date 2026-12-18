package astral

import (
	"testing"
)

func TestCompactionBoundaryProjectionAndValidation(t *testing.T) {
	// 1. Legacy CompactionRecord (BoundaryNotice == "") projects identically without a boundary message.
	legacyPath := []Entry{
		{ID: "cfg", Kind: EntryConfiguration, Configuration: &Configuration{Selection: ModelSelection{ID: "m"}}},
		{ID: "u1", Kind: EntryMessage, Message: &Message{Role: RoleUser, Content: Text("old message")}},
		{ID: "u2", Kind: EntryMessage, Message: &Message{Role: RoleUser, Content: Text("retained message")}},
		{ID: "c1", Kind: EntryCompaction, Compaction: &CompactionRecord{ThroughID: "u1", Summary: "legacy summary", ModelID: "m"}},
	}
	legacyView, err := project(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(legacyView.Request.Messages) != 2 || legacyView.Request.Messages[0].ContextKind != "summary" || legacyView.Request.Messages[1].Content[0].Text != "retained message" {
		t.Fatalf("legacy compaction projection changed: %+v", legacyView.Request.Messages)
	}

	// 2. New CompactionRecord (BoundaryNotice != "") projects the neutral truncation
	// notice directly between [0] summary and the retained verbatim history.
	modernPath := []Entry{
		{ID: "cfg", Kind: EntryConfiguration, Configuration: &Configuration{Selection: ModelSelection{ID: "m"}}},
		{ID: "u1", Kind: EntryMessage, Message: &Message{Role: RoleUser, Content: Text("old message")}},
		{ID: "u2", Kind: EntryMessage, Message: &Message{Role: RoleUser, Content: Text("retained message")}},
		{ID: "c2", Kind: EntryCompaction, Compaction: &CompactionRecord{ThroughID: "u1", Summary: "new summary", BoundaryNotice: DefaultCompactionBoundaryNotice, ModelID: "m"}},
	}
	modernView, err := project(modernPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(modernView.Request.Messages) != 3 ||
		modernView.Request.Messages[0].ContextKind != "summary" ||
		modernView.Request.Messages[0].Content[0].Text != "new summary" ||
		modernView.Request.Messages[1].ContextKind != "compaction.boundary" ||
		modernView.Request.Messages[1].Content[0].Text != DefaultCompactionBoundaryNotice ||
		modernView.Request.Messages[2].Content[0].Text != "retained message" {
		t.Fatalf("modern compaction projection mismatch: %+v", modernView.Request.Messages)
	}
	if len(modernView.Sources) != 3 || modernView.Sources[0] != "c2" || modernView.Sources[1] != "c2" || modernView.Sources[2] != "u2" {
		t.Fatalf("modern compaction sources mismatch: %+v", modernView.Sources)
	}

	// 3. Invalid UTF-8 BoundaryNotice is rejected by envelope validation.
	bad := modernPath[3]
	badComp := *bad.Compaction
	badComp.BoundaryNotice = "bad\xff"
	bad.Compaction = &badComp
	if err := validateEnvelope(bad); err == nil {
		t.Fatal("expected invalid UTF-8 boundary_notice to fail validation")
	}
}

func TestCompactionReserveFollowsCurrentModelAndOverrides(t *testing.T) {
	var s Session
	s.config.Compaction.ModelBudgets = map[string]CompactionBudget{"custom": {ReserveTokens: 7000, KeepRecentTokens: 2400}}
	for _, tt := range []struct {
		id           string
		window, want int
	}{
		{"small", 16384, 2457},
		{"medium", 128000, 19200},
		{"large", 384000, 32768},
		{"million", 1000000, 32768},
		{"custom", 384000, 7000},
	} {
		model := ModelFunc{Specification: ModelSpec{ID: tt.id, ContextWindow: tt.window}}
		if got := s.compactionBudget(model).ReserveTokens; got != tt.want {
			t.Errorf("%s reserve = %d, want %d", tt.id, got, tt.want)
		}
	}
	s.config.Compaction.ReserveTokens = 10000
	if got := s.compactionBudget(ModelFunc{Specification: ModelSpec{ID: "other", ContextWindow: 128000}}).ReserveTokens; got != 10000 {
		t.Fatalf("explicit reserve = %d", got)
	}
}
