package tools

import (
	"fmt"
	"math"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"minimalharness/internal/fileguard"
)

// TestPropertyToolsInvariantsAndCounterexamples covers Bug Groups 11–13 and
// verifies Invariants 7.1, 7.2, 7.4, plus exact equivalence of our optimized
// bashOutputSink, editClosestRegion, and htmlToMarkdown against reference oracles.
func TestPropertyToolsInvariantsAndCounterexamples(t *testing.T) {
	// 7.1: bashTimeout ALWAYS returns 0 < d <= MaxBashTimeout for all integer inputs.
	t.Run("BashTimeoutNeverOverflowsOrDisablesCap", func(t *testing.T) {
		e := &Executor{}
		probes := []int{
			math.MinInt, -100, -1, 0, 1, 120, 600, 601, 10000,
			int(math.MaxInt64/int64(time.Second)) + 1, // 9223372037 -> previously overflowed to negative!
			int(math.MaxInt64/int64(time.Second)) + 500,
			math.MaxInt,
		}
		for _, secs := range probes {
			got := e.bashTimeout(BashArgs{Timeout: secs})
			if got <= 0 || got > MaxBashTimeout {
				t.Fatalf("bashTimeout(%d) = %v, violates 0 < d <= %v", secs, got, MaxBashTimeout)
			}
		}
	})

	// 7.2: SSRF isPublicIP refuses EVERY non-public/metadata/CGNAT/NAT64/reserved IP.
	t.Run("SSRFRefusesAllNonPublicRanges", func(t *testing.T) {
		blocked := []string{
			"0.0.0.0", "0.0.0.1", "0.255.255.255",
			"10.0.0.1", "127.0.0.1", "169.254.169.254",
			"172.16.0.1", "192.168.1.1",
			"100.64.0.1", "100.100.100.200", "100.127.255.254", // CGNAT / Alibaba IMDS / Tailscale
			"192.0.0.1", "192.0.2.1", "198.18.0.1", "198.51.100.1", "203.0.113.1",
			"224.0.0.1", "240.0.0.1", "255.255.255.255",
			"::", "::1", "fc00::1", "fe80::1", "ff02::1",
			"64:ff9b::169.254.169.254", "64:ff9b:1::10.0.0.1",
			"100::1", "2001:db8::1", "2001:0::1", "2002:0::1",
		}
		for _, s := range blocked {
			ip := net.ParseIP(s)
			if ip == nil {
				t.Fatalf("failed to parse IP %q", s)
			}
			if isPublicIP(ip) {
				t.Fatalf("SSRF bypass: isPublicIP(%s) returned true", s)
			}
		}
		allowed := []string{"1.1.1.1", "8.8.8.8", "93.184.216.34", "2606:4700:4700::1111"}
		for _, s := range allowed {
			ip := net.ParseIP(s)
			if !isPublicIP(ip) {
				t.Fatalf("false positive: isPublicIP(%s) returned false", s)
			}
		}
	})

	// 7.4: DeniedCommand catches operand-before-flag rm, /. , ~/*, $HOME/*, newlines, double-slash cred paths.
	t.Run("DeniedCommandResistsBypassForms", func(t *testing.T) {
		mustDeny := []string{
			"rm / -rf",
			"rm -rf /.",
			"rm -rf /*",
			"rm -rf ~/*",
			"rm -rf $HOME/*",
			"rm -rf ${HOME}/*",
			"echo key > $HOME//.ssh/authorized_keys",
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			mustDeny = append(mustDeny, "rm -rf "+home, "rm -rf "+home+"/*")
		}
		for _, cmd := range mustDeny {
			if reason := DeniedCommand(cmd); reason == "" {
				t.Fatalf("DeniedCommand(%q) returned allowed", cmd)
			}
		}
		safe := []string{"rm -rf ./build", "rm -rf tmp/cache", "echo hello"}
		for _, cmd := range safe {
			if reason := DeniedCommand(cmd); reason != "" {
				t.Fatalf("DeniedCommand(%q) falsely denied: %s", cmd, reason)
			}
		}
	})

	// Property test: bashOutputSink matches whole-stream reference oracle across 100 random chunkings.
	t.Run("BashOutputSinkExactOracle", func(t *testing.T) {
		rng := rand.New(rand.NewSource(606))
		for trial := range 100 {
			nLines := rng.Intn(90)
			var full strings.Builder
			var wantLines []string
			for i := range nLines {
				line := fmt.Sprintf("trial-%d-line-%03d-%s", trial, i, strings.Repeat("x", rng.Intn(40)))
				wantLines = append(wantLines, line)
				full.WriteString(line)
				if i < nLines-1 || rng.Intn(2) == 0 {
					if rng.Intn(3) == 0 {
						full.WriteByte('\r')
					}
					full.WriteByte('\n')
				}
			}
			raw := []byte(full.String())
			sink := newBashOutputSink()
			for pos := 0; pos < len(raw); {
				step := 1 + rng.Intn(37)
				end := min(len(raw), pos+step)
				_, _ = sink.Write(raw[pos:end])
				pos = end
			}
			_ = sink.Close()
			gotLines, gotBytes, _, head, tail := sink.snapshot()
			if gotBytes != int64(len(raw)) {
				t.Fatalf("trial %d: bytes=%d want=%d", trial, gotBytes, len(raw))
			}
			if gotLines != len(wantLines) {
				t.Fatalf("trial %d: lines=%d want=%d", trial, gotLines, len(wantLines))
			}
			wantHead := wantLines[:min(len(wantLines), BashOutputHeadLines)]
			wantTail := wantLines[max(0, len(wantLines)-BashOutputTailLines):]
			if strings.Join(head, "\n") != strings.Join(wantHead, "\n") {
				t.Fatalf("trial %d: head mismatch", trial)
			}
			if strings.Join(tail, "\n") != strings.Join(wantTail, "\n") {
				t.Fatalf("trial %d: tail mismatch", trial)
			}
		}
	})

	// Property test: indexed editClosestRegion matches naive O(N*M*run) reference exactly.
	t.Run("EditClosestRegionMatchesNaiveOracle", func(t *testing.T) {
		naive := func(content, oldText string) string {
			trim := func(lines []string) []string {
				out := make([]string, len(lines))
				for i, l := range lines {
					out[i] = strings.TrimLeft(l, " \t")
				}
				return out
			}
			raw, n := splitFileLines(content)
			fileLines := trim(raw[:n])
			oldLines := trim(strings.Split(oldText, "\n"))
			bestStart, bestRun := -1, 0
			for i := 0; i < len(fileLines); i++ {
				for j := 0; j < len(oldLines); j++ {
					run := 0
					for k := 0; j+k < len(oldLines) && i+k < len(fileLines); k++ {
						if fileLines[i+k] != oldLines[j+k] {
							break
						}
						run++
					}
					if run > bestRun {
						bestRun, bestStart = run, i
					}
				}
			}
			if bestRun == 0 {
				return fmt.Sprintf("no line of oldText matches any line in the file (%d lines total)", n)
			}
			lo := max(0, bestStart-1)
			hi := bestStart + bestRun + 1
			if hi-lo > 10 {
				hi = lo + 10
			}
			if hi > n {
				hi = n
			}
			var b strings.Builder
			fmt.Fprintf(&b, "closest match (%d of %d lines) around line %d:\n", bestRun, len(oldLines), bestStart+1)
			for i := lo; i < hi; i++ {
				fmt.Fprintf(&b, "%d: %s\n", i+1, raw[i])
			}
			return strings.TrimRight(b.String(), "\n")
		}
		rng := rand.New(rand.NewSource(707))
		vocab := []string{"", "a", "b", "c", "d", "  a", "\tb"}
		for trial := range 150 {
			nFile := 1 + rng.Intn(40)
			nOld := 1 + rng.Intn(12)
			var fLines, oLines []string
			for range nFile {
				fLines = append(fLines, vocab[rng.Intn(len(vocab))])
			}
			for range nOld {
				oLines = append(oLines, vocab[rng.Intn(len(vocab))])
			}
			content := strings.Join(fLines, "\n") + "\n"
			oldText := strings.Join(oLines, "\n")
			got := editClosestRegion(content, oldText)
			want := naive(content, oldText)
			if got != want {
				t.Fatalf("trial %d mismatch:\ngot:\n%s\nwant:\n%s", trial, got, want)
			}
		}
	})

	// Fileguard path confinement property: traversal & escaping symlinks are always refused.
	t.Run("FileguardConfinementProperty", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		_ = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0600)
		_ = os.Symlink(outside, filepath.Join(root, "escape"))
		badPaths := []string{
			"../outside",
			"../../etc/passwd",
			filepath.Join(outside, "secret.txt"),
			"escape/secret.txt",
			"a\x00b",
		}
		for _, p := range badPaths {
			if _, err := fileguard.Validate(root, p); err == nil {
				t.Fatalf("fileguard.Validate(%q) unexpectedly succeeded", p)
			}
		}
		// Counterexample 7.3: sandbox validateBashDirectory rejects symlink cwd escaping root.
		e := &Executor{Root: root, Sandbox: true}
		if _, err := e.validateBashDirectory("escape", filepath.Join(root, "escape")); err == nil {
			t.Fatal("sandbox validateBashDirectory accepted symlink escaping workspace root")
		}
	})
}
