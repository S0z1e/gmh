package mcp

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestNormalizeSchemaCanonicalJSON(t *testing.T) {
	wantDefault := `{"properties":{},"type":"object"}`
	for _, tc := range []struct {
		name string
		in   json.RawMessage
	}{
		{name: "nil", in: nil},
		{name: "empty", in: json.RawMessage("")},
		{name: "whitespace", in: json.RawMessage("  \n\t ")},
		{name: "null", in: json.RawMessage("null")},
		{name: "padded null", in: json.RawMessage("  null  ")},
		{name: "invalid json", in: json.RawMessage("{not valid")},
		{name: "trailing garbage", in: json.RawMessage(`{}{}`)},
		{name: "minimal object unordered", in: json.RawMessage(`{"type":"object","properties":{}}`)},
	} {
		got := string(normalizeSchema(tc.in))
		if got != wantDefault {
			t.Errorf("normalizeSchema(%s) = %s, want %s", tc.name, got, wantDefault)
		}
	}

	// Differently ordered nested objects, arrays of objects, whitespace, HTML chars,
	// and large integers must canonicalize to the exact same JSON bytes.
	schemaA := json.RawMessage(`{
		"type": "object",
		"required": ["zeta", "alpha"],
		"properties": {
			"zeta": {
				"description": "a < b & c > d",
				"type": "array",
				"items": {
					"type": "object",
					"properties": {
						"second": {"type": "integer", "maximum": 9007199254740993},
						"first": {"type": "boolean", "default": true}
					}
				}
			},
			"alpha": {
				"anyOf": [
					{"type": "string", "minLength": 1},
					{"type": "null"}
				]
			}
		}
	}`)
	schemaB := json.RawMessage(`{"properties":{"alpha":{"anyOf":[{"minLength":1,"type":"string"},{"type":"null"}]},"zeta":{"items":{"properties":{"first":{"default":true,"type":"boolean"},"second":{"maximum":9007199254740993,"type":"integer"}},"type":"object"},"type":"array","description":"a \u003c b \u0026 c \u003e d"}},"required":["zeta","alpha"],"type":"object"}`)

	gotA := normalizeSchema(schemaA)
	gotB := normalizeSchema(schemaB)
	if !bytes.Equal(gotA, gotB) {
		t.Fatalf("normalizeSchema produced different bytes for equivalent schemas:\nA: %s\nB: %s", gotA, gotB)
	}
	wantCanonical := `{"properties":{"alpha":{"anyOf":[{"minLength":1,"type":"string"},{"type":"null"}]},"zeta":{"description":"a < b & c > d","items":{"properties":{"first":{"default":true,"type":"boolean"},"second":{"maximum":9007199254740993,"type":"integer"}},"type":"object"},"type":"array"}},"required":["zeta","alpha"],"type":"object"}`
	if string(gotA) != wantCanonical {
		t.Fatalf("normalizeSchema canonical output mismatch:\ngot:  %s\nwant: %s", gotA, wantCanonical)
	}
}

func TestRegisterServerToolsDeterministicOrder(t *testing.T) {
	tZebra := Tool{
		Name:        "zebra",
		Description: "z tool",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"b":{"type":"number"},"a":{"type":"string"}}}`),
	}
	tAlpha := Tool{
		Name:        "alpha",
		Description: "a tool",
		InputSchema: json.RawMessage(`{"properties":{"x":{"type":"boolean"}},"type":"object"}`),
	}
	tMiddle := Tool{
		Name:        "middle",
		Description: "m tool",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"k":{"type":"string"}}}`),
	}
	// Duplicate tool names with different descriptions/schemas to exercise tie-breaking.
	tDup1 := Tool{
		Name:        "dup",
		Description: "desc-a",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"p":{"type":"string"}}}`),
	}
	tDup2 := Tool{
		Name:        "dup",
		Description: "desc-b",
		InputSchema: json.RawMessage(`{"properties":{"q":{"type":"number"}},"type":"object"}`),
	}

	permutations := [][]Tool{
		{tZebra, tDup2, tMiddle, tAlpha, tDup1},
		{tAlpha, tDup1, tMiddle, tZebra, tDup2},
		{tMiddle, tZebra, tDup1, tDup2, tAlpha},
	}

	var baseline []byte
	wantNames := []string{
		"mcp__srv__alpha",
		"mcp__srv__dup",
		"mcp__srv__middle",
		"mcp__srv__zebra",
	}

	for idx, perm := range permutations {
		m := &Manager{tools: make(map[string]boundTool)}
		m.registerServerTools("srv", perm)
		defs := m.ToolDefs()
		if len(defs) != len(wantNames) {
			t.Fatalf("perm %d: len(ToolDefs)=%d, want %d", idx, len(defs), len(wantNames))
		}
		for i, want := range wantNames {
			if defs[i].Function.Name != want {
				t.Fatalf("perm %d: defs[%d].Name=%q, want %q", idx, i, defs[i].Function.Name, want)
			}
		}
		raw, err := json.Marshal(defs)
		if err != nil {
			t.Fatalf("perm %d: json.Marshal: %v", idx, err)
		}
		if idx == 0 {
			baseline = raw
		} else if !bytes.Equal(raw, baseline) {
			t.Fatalf("perm %d produced different ToolDefs:\ngot:  %s\nwant: %s", idx, raw, baseline)
		}
	}
}
