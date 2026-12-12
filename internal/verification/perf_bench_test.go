package verification

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func BenchmarkCaptureWithExclusions(b *testing.B) {
	root := b.TempDir()
	for d := range 20 {
		dir := filepath.Join(root, fmt.Sprintf("pkg%02d", d))
		if err := os.MkdirAll(dir, 0755); err != nil {
			b.Fatal(err)
		}
		for f := range 25 {
			p := filepath.Join(dir, fmt.Sprintf("file_%02d.go", f))
			if err := os.WriteFile(p, []byte(strings.Repeat("package p\n// line\n", 100)), 0644); err != nil {
				b.Fatal(err)
			}
		}
	}
	excludes := make([]string, 200)
	for i := range excludes {
		excludes[i] = fmt.Sprintf("vendor/dep_%03d", i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		snap, err := Capture(context.Background(), root, excludes)
		if err != nil || snap.Files != 500 {
			b.Fatalf("Capture: files=%d err=%v", snap.Files, err)
		}
	}
}
