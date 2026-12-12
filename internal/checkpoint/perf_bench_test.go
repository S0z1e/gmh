package checkpoint

import (
	"fmt"
	"strings"
	"testing"
)

func BenchmarkMergeUnboundedFold500(b *testing.B) {
	deltas := make([]Delta, 500)
	for i := range deltas {
		ex, err := Observe(fmt.Sprintf("error output line %d: %s", i, strings.Repeat("x", 120)), 256)
		if err != nil {
			b.Fatal(err)
		}
		deltas[i] = Delta{
			Decisions: []Text{{Source: fmt.Sprintf("dec:%04d", i), Content: fmt.Sprintf("decision %d content", i)}},
			Artifacts: []Artifact{{Kind: "workspace_path", Path: fmt.Sprintf("pkg/file_%04d.go", i), Source: fmt.Sprintf("art:%04d", i)}},
			Failures: []Failure{{
				Fingerprint: fmt.Sprintf("fp:%04d", i%50),
				Source:      fmt.Sprintf("fail:%04d", i),
				Tool:        "bash",
				Command:     fmt.Sprintf("go test ./pkg/%d", i%10),
				Output:      ex,
			}},
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var st State
		var err error
		for _, d := range deltas {
			st, err = MergeUnbounded(st, d)
			if err != nil {
				b.Fatal(err)
			}
		}
		if len(st.Artifacts) != 500 {
			b.Fatalf("artifacts = %d", len(st.Artifacts))
		}
	}
}

func BenchmarkMergeUnboundedBatch500(b *testing.B) {
	deltas := make([]Delta, 500)
	for i := range deltas {
		ex, err := Observe(fmt.Sprintf("error output line %d: %s", i, strings.Repeat("x", 120)), 256)
		if err != nil {
			b.Fatal(err)
		}
		deltas[i] = Delta{
			Decisions: []Text{{Source: fmt.Sprintf("dec:%04d", i), Content: fmt.Sprintf("decision %d content", i)}},
			Artifacts: []Artifact{{Kind: "workspace_path", Path: fmt.Sprintf("pkg/file_%04d.go", i), Source: fmt.Sprintf("art:%04d", i)}},
			Failures: []Failure{{
				Fingerprint: fmt.Sprintf("fp:%04d", i%50),
				Source:      fmt.Sprintf("fail:%04d", i),
				Tool:        "bash",
				Command:     fmt.Sprintf("go test ./pkg/%d", i%10),
				Output:      ex,
			}},
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		st, err := MergeUnboundedBatch(State{}, deltas)
		if err != nil {
			b.Fatal(err)
		}
		if len(st.Artifacts) != 500 {
			b.Fatalf("artifacts = %d", len(st.Artifacts))
		}
	}
}

func BenchmarkEncodeWithEviction500(b *testing.B) {
	var base State
	base.Version = Version
	for i := range 500 {
		base.Artifacts = append(base.Artifacts, Artifact{
			Kind:   "workspace_path",
			Path:   fmt.Sprintf("internal/pkg/sub/file_%04d_%s.go", i, strings.Repeat("a", 120)),
			Source: fmt.Sprintf("src:%04d", i),
		})
	}
	for i := range 200 {
		base.Decisions = append(base.Decisions, Text{
			Source:  fmt.Sprintf("dec:%04d", i),
			Content: fmt.Sprintf("decision %04d: %s", i, strings.Repeat("d", 300)),
		})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out, stats, err := EncodeForSummaryStats(base, 32<<10)
		if err != nil || len(out) > 32<<10 || stats.Artifacts == 0 {
			b.Fatalf("EncodeForSummaryStats: len=%d stats=%+v err=%v", len(out), stats, err)
		}
	}
}
