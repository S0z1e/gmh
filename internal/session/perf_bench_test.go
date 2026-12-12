package session

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"minimalharness/internal/llm"
)

func setupBenchSessions(b *testing.B, count, msgsPerSession int) string {
	b.Helper()
	home := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	ws := b.TempDir()
	base := time.Now().Add(-time.Hour)
	for i := range count {
		id := fmt.Sprintf("bench-sess-%04d", i)
		s, err := Open(id, OpenOptions{Workspace: ws})
		if err != nil {
			b.Fatal(err)
		}
		for m := range msgsPerSession {
			role := "user"
			if m%2 == 1 {
				role = "assistant"
			}
			if err := s.Append(llm.Message{
				Role:    role,
				Content: fmt.Sprintf("message %d in session %d with representative payload text for benchmarking", m, i),
			}); err != nil {
				_ = s.Close()
				b.Fatal(err)
			}
		}
		path := s.Path
		if err := s.Close(); err != nil {
			b.Fatal(err)
		}
		ts := base.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(path, ts, ts); err != nil {
			b.Fatal(err)
		}
	}
	return filepath.Join(Dir(), "bench-sess-0000.jsonl")
}

func BenchmarkReadHeader(b *testing.B) {
	path := setupBenchSessions(b, 1, 20)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		f, err := os.Open(path)
		if err != nil {
			b.Fatal(err)
		}
		h, _, err := readHeader(f)
		_ = f.Close()
		if err != nil || h == nil {
			b.Fatalf("readHeader: h=%v err=%v", h, err)
		}
	}
}

func BenchmarkListSessions200(b *testing.B) {
	setupBenchSessions(b, 200, 12)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		got, err := List()
		if err != nil || len(got) != maxListSessions {
			b.Fatalf("List: len=%d err=%v", len(got), err)
		}
	}
}

func BenchmarkPruneArtifactsNoExpiredBlobs(b *testing.B) {
	setupBenchSessions(b, 50, 20)
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		report, err := PruneArtifacts(b.Context(), now)
		if err != nil || report.DeletedBlobs != 0 {
			b.Fatalf("PruneArtifacts: report=%+v err=%v", report, err)
		}
	}
}
