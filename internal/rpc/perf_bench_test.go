package rpc

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func BenchmarkReplayLogRotate(b *testing.B) {
	home := b.TempDir()
	b.Setenv("HOME", home)
	b.Setenv("USERPROFILE", home)
	dir, err := ensureReplayDirectory()
	if err != nil {
		b.Fatal(err)
	}
	var sb strings.Builder
	payload := strings.Repeat("a", 120)
	for seq := uint64(1); seq <= 8000; seq++ {
		fmt.Fprintf(&sb, "{\"sequence\":%d,\"connection_id\":\"conn-live\",\"type\":\"text_delta\",\"text\":\"%s\"}\n", seq, payload)
	}
	raw := []byte(sb.String())

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		path := filepath.Join(dir, "bench-rotate.jsonl")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			b.Fatal(err)
		}
		l, err := openReplayLog("bench-rotate")
		if err != nil {
			b.Fatal(err)
		}
		incoming := replayLogByteCap - int64(len(raw))/2
		b.StartTimer()
		err = l.rotateLocked(incoming, "conn-live")
		b.StopTimer()
		_ = l.close()
		if err != nil {
			b.Fatal(err)
		}
	}
}
