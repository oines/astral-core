package astral

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestSnapshotHandlesIncompleteStoredToolEntries(t *testing.T) {
	tokens := 4
	last := Entry{ID: "assistant", Message: &Message{Role: RoleAssistant, Content: []Content{{
		Type: "tool_call", ToolCall: &ToolCall{ID: "call", Name: "read", Arguments: json.RawMessage(`{}`)},
	}}}}
	for _, tc := range []struct {
		name        string
		entry       ToolState
		continuable bool
	}{
		{"approval", ToolState{Prepared: &Entry{Kind: EntryToolPrepared, Usage: Usage{ReasoningTokens: &tokens}}}, true},
		{"result without tool", ToolState{Result: &Entry{Kind: EntryToolResult}}, false},
		{"tool without result", ToolState{Result: &Entry{Kind: EntryToolResult, Tool: &ToolRecord{}}}, false},
		{"control without tool", ToolState{Control: &Entry{Kind: EntryToolControl}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := Session{
				window:      []Entry{last},
				windowIndex: map[string]int{last.ID: 0},
				state: RuntimeState{
					Branch:    Projection{LastMessageID: last.ID},
					Tools:     map[string]ToolState{"call": tc.entry},
					Approvals: map[string]ApprovalRecord{"execution": {ID: "approval"}},
				},
			}
			snapshot := session.Snapshot()
			got := snapshot.State.Tools["call"]
			if !reflect.DeepEqual(got, tc.entry) || len(snapshot.Approvals) != 0 || snapshot.CanContinue != tc.continuable {
				t.Fatalf("snapshot changed stored tool facts or advertised invalid work: %+v", snapshot)
			}
			if got.Prepared != nil {
				*got.Prepared.Usage.ReasoningTokens = 7
				if tokens != 4 {
					t.Fatal("snapshot retained an alias to entry usage")
				}
			}
		})
	}
}

func TestSnapshotOwnsNonToolPayloadsAndBranchToolData(t *testing.T) {
	call := ToolCall{ID: "call", Name: "read", Arguments: json.RawMessage(`{}`)}
	tool := ToolRecord{Invocation: Invocation{Call: call}, Result: &ToolResult{Content: Text("result")}}
	projection := Projection{PendingCalls: map[string]ToolCall{"call": call}, Unresolved: map[string]ToolRecord{"call": tool}}
	otherPayload := User("retained payload")
	session := Session{state: RuntimeState{
		Branch:   projection,
		Creation: CreationRecord{Projection: &projection},
		Tools:    map[string]ToolState{"call": {Result: &Entry{Tool: &tool, Message: &otherPayload}}},
	}}
	snapshot := session.Snapshot()
	snapshot.State.Branch.PendingCalls["call"].Arguments[0] = '['
	snapshot.State.Branch.Unresolved["call"].Result.Content[0].Text = "branch mutation"
	snapshot.State.Creation.Projection.PendingCalls["call"].Arguments[0] = '\''
	snapshot.State.Creation.Projection.Unresolved["call"].Result.Content[0].Text = "creation mutation"
	snapshot.State.Tools["call"].Result.Message.Content[0].Text = "entry mutation"
	if string(call.Arguments) != `{}` || tool.Result.Content[0].Text != "result" || otherPayload.Content[0].Text != "retained payload" {
		t.Fatal("snapshot exposed mutable checkpoint payloads")
	}
}
