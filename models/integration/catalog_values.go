package integration

import (
	"bytes"
	"encoding/json"
)

type catalogValueState uint8

const (
	catalogMissing catalogValueState = iota
	catalogNull
	catalogPresent
	catalogNegativeZero
	catalogFalse
	catalogTrue
)

type catalogNumber[T int | float64] struct {
	value T
	state catalogValueState
}

type catalogValues struct {
	context, input, output  catalogNumber[int]
	inputPrice, outputPrice catalogNumber[float64]
	toolCalling, images     catalogValueState
	reasoning               *catalogReasoningValues
}

type catalogReasoningValues struct {
	supported, toggle, disable, budget, options catalogValueState
	minBudget, maxBudget                        catalogNumber[int]
	efforts                                     []string
}

func parseCatalogNumber[T int | float64](data json.RawMessage) catalogNumber[T] {
	if isNull(data) {
		return catalogNumber[T]{state: catalogNull}
	}
	var value T
	if !valueFromJSON(data, &value) || value < 0 {
		return catalogNumber[T]{}
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("-0")) {
		return catalogNumber[T]{state: catalogNegativeZero}
	}
	return catalogNumber[T]{value: value, state: catalogPresent}
}

func (n catalogNumber[T]) recommend(out map[string]json.RawMessage, field string) {
	switch n.state {
	case catalogNull:
		out[field] = json.RawMessage("null")
	case catalogPresent:
		out[field] = raw(n.value)
	case catalogNegativeZero:
		out[field] = json.RawMessage("-0")
	}
}

func catalogBoolean(value bool) catalogValueState {
	if value {
		return catalogTrue
	}
	return catalogFalse
}

func parseCatalogBool(data json.RawMessage) catalogValueState {
	if isNull(data) {
		return catalogNull
	}
	if value, ok := explicitBool(data); ok {
		return catalogBoolean(value)
	}
	return catalogMissing
}

func (flag catalogValueState) recommend(out map[string]json.RawMessage, field string, capability bool) {
	switch flag {
	case catalogNull:
		out[field] = json.RawMessage("null")
	case catalogTrue, catalogFalse:
		if capability {
			out[field] = capabilityStatus(flag == catalogTrue)
		} else {
			out[field] = raw(flag == catalogTrue)
		}
	}
}

func parseCatalogReasoning(supportedData, optionsData json.RawMessage) *catalogReasoningValues {
	values := catalogReasoningValues{supported: parseCatalogBool(supportedData)}
	switch values.supported {
	case catalogNull:
		return &values
	case catalogFalse:
		values.setOptions(catalogFalse, []string{})
		return &values
	}
	if isNull(optionsData) {
		values.setOptions(catalogNull, nil)
		return &values
	}
	var options []struct {
		Type   string          `json:"type"`
		Values json.RawMessage `json:"values"`
		Min    json.RawMessage `json:"min"`
		Max    json.RawMessage `json:"max"`
	}
	if json.Unmarshal(optionsData, &options) != nil || options == nil {
		if values.supported == catalogMissing {
			return nil
		}
		return &values
	}
	values.setOptions(catalogFalse, []string{})
	for _, option := range options {
		switch option.Type {
		case "toggle":
			values.toggle, values.disable = catalogTrue, catalogTrue
		case "effort":
			if isNull(option.Values) || len(option.Values) == 0 {
				values.efforts = nil
			} else if efforts, ok := stringList(option.Values); ok {
				values.efforts = efforts
			}
		case "budget_tokens":
			values.budget = catalogTrue
			// Negative sentinels are provider-specific. They do not establish
			// a generic dynamic mode or replace a prior valid limit.
			if min := parseCatalogNumber[int](option.Min); min.state != catalogMissing {
				values.minBudget = min
			}
			if max := parseCatalogNumber[int](option.Max); max.state != catalogMissing {
				values.maxBudget = max
			}
		}
	}
	return &values
}

func (r *catalogReasoningValues) setOptions(defaultFlag catalogValueState, efforts []string) {
	r.toggle, r.disable, r.budget = defaultFlag, defaultFlag, defaultFlag
	r.options, r.efforts = catalogPresent, efforts
}

// Materialize JSON only after the entry matched a model. The fields are
// already flat so discovery can resolve conflicts without parsing them again.
func (v *catalogValues) recommendations() map[string]json.RawMessage {
	out := make(map[string]json.RawMessage)
	v.context.recommend(out, "context_window")
	v.input.recommend(out, "max_input_tokens")
	v.output.recommend(out, "max_output_tokens")
	v.inputPrice.recommend(out, "input_price")
	v.outputPrice.recommend(out, "output_price")
	v.toolCalling.recommend(out, "tool_calling", true)
	v.images.recommend(out, "images", true)
	r := v.reasoning
	if r == nil {
		return out
	}
	if r.supported == catalogNull {
		out["reasoning"] = json.RawMessage("null")
		return out
	}
	r.supported.recommend(out, "reasoning.supported", false)
	r.toggle.recommend(out, "reasoning.toggle", false)
	r.disable.recommend(out, "reasoning.disable", false)
	r.budget.recommend(out, "reasoning.budget", false)
	r.minBudget.recommend(out, "reasoning.min_budget")
	r.maxBudget.recommend(out, "reasoning.max_budget")
	if r.options != catalogMissing {
		out["reasoning.efforts"] = raw(r.efforts)
	}
	return out
}
