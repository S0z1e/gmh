package toolargs

import (
	"encoding/json"
	"testing"
)

func BenchmarkValidateSchema(b *testing.B) {
	schema := json.RawMessage(`{
		"type": "object",
		"required": ["path", "oldText", "newText"],
		"additionalProperties": false,
		"properties": {
			"path": {"type": "string", "minLength": 1, "maxLength": 512, "pattern": "^[^\\x00]+$"},
			"oldText": {"type": "string", "minLength": 1},
			"newText": {"type": "string"},
			"startLine": {"type": "integer", "minimum": 1, "maximum": 1000000},
			"endLine": {"type": "integer", "minimum": 1, "maximum": 1000000}
		}
	}`)
	args := `{"path":"internal/agent/loop.go","oldText":"foo","newText":"bar","startLine":10,"endLine":20}`
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := Validate(schema, args); err != nil {
			b.Fatal(err)
		}
	}
}
