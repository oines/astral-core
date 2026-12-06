package models_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/oines/astral-core/models"
)

func TestExplicitReasoningMetadataPreservesAPIBindingsAndPresence(t *testing.T) {
	for _, container := range []string{"reasoning", "reasoning_capabilities"} {
		payload := `{"` + container + `":{"supported":true,"toggle":true,"disable":false,"default_on":null,"efforts":[],"default_effort":"vendor-normal","on_effort":"vendor-on","off_effort":"vendor-off","budget":null,"dynamic_budget":false,"min_budget":null,"max_budget":8192}}`
		got, err := models.ParseReasoningMetadata("compatible", json.RawMessage(payload))
		if err != nil {
			t.Fatal(err)
		}
		var record map[string]map[string]json.RawMessage
		_ = json.Unmarshal([]byte(payload), &record)
		if !reflect.DeepEqual(got, record[container]) {
			t.Fatalf("explicit fields lost: %s: %v", container, got)
		}
	}
}

func TestExplicitReasoningMetadataMandatoryAndInvalidTypes(t *testing.T) {
	got, err := models.ParseReasoningMetadata("compatible", json.RawMessage(`{"reasoning":{"supported":true,"mandatory":true,"efforts":["minimal","high"],"dynamic_budget":null}}`))
	if err != nil || string(got["toggle"]) != "false" || string(got["disable"]) != "false" || string(got["default_on"]) != "true" || string(got["dynamic_budget"]) != "null" {
		t.Fatalf("mandatory not preserved: %v %v", got, err)
	}
	for _, data := range []string{`{"toggle":"yes"}`, `{"efforts":[""]}`, `{"efforts":[" high"]}`, `{"budget":12}`, `{"dynamic_budget":[]}`, `{"on_effort":false}`, `{"mandatory":"always"}`} {
		if _, err := models.ParseReasoningMetadata("compatible", json.RawMessage(`{"reasoning":`+data+`}`)); err == nil {
			t.Fatalf("invalid metadata accepted: %s", data)
		}
	}
}

func TestOpenCodeReasoningMetadata(t *testing.T) {
	for _, test := range []struct{ name, input, output string }{
		{"max budget and effort default", `{"supported":true,"toggle":true,"budget":{"max":262144},"effort":["low","high","max"],"default":{"type":"effort","value":"max"}}`, `{"supported":true,"toggle":true,"budget":true,"max_budget":262144,"efforts":["low","high","max"],"default_effort":"max"}`},
		{"min budget", `{"budget":{"min":1024}}`, `{"budget":true,"min_budget":1024}`},
		{"empty budget", `{"budget":{}}`, `{"budget":true}`},
		{"invalid bounds", `{"budget":{"min":-1,"max":1.5}}`, `{"budget":true}`},
		{"zero minimum", `{"budget":{"min":0,"max":null}}`, `{"budget":true,"min_budget":0}`},
		{"boolean budget", `{"budget":false}`, `{"budget":false}`},
		{"null budget", `{"budget":null}`, `{"budget":null}`},
		{"explicit canonical fields", `{"budget":{"min":1024,"max":8192},"min_budget":null,"max_budget":4096,"effort":["max"],"efforts":[],"default":{"type":"effort","value":"max"},"default_effort":null}`, `{"budget":true,"min_budget":null,"max_budget":4096,"efforts":[],"default_effort":null}`},
		{"unrecognized aliases", `{"effort":"max","default":{"type":"budget","value":"max"}}`, `{}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload := json.RawMessage(`{"capabilities":{"reasoning":` + test.input + `}}`)
			got, err := models.ParseReasoningMetadata("opencode-go", payload)
			if err != nil {
				t.Fatal(err)
			}
			var want map[string]json.RawMessage
			if err := json.Unmarshal([]byte(test.output), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				actual, _ := json.Marshal(got)
				t.Fatalf("reasoning=%s, want %s", actual, test.output)
			}
		})
	}
	for _, input := range []string{`{"effort":[""]}`, `{"effort":[" high"]}`, `{"default":{"type":"effort","value":"max "}}`} {
		if _, err := models.ParseReasoningMetadata("opencode", json.RawMessage(`{"reasoning":`+input+`}`)); err == nil {
			t.Errorf("accepted invalid effort alias %s", input)
		}
	}
}
