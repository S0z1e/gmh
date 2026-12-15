package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"velorax/internal/release"
)

// CI supplies a native extracted release in VELORAX_PACKAGED_DIR. Verify its
// manifest checksum, help output, version flag, and invalid-flag exit code.
func TestPackagedRelease(t *testing.T) {
	dir := os.Getenv("VELORAX_PACKAGED_DIR")
	if dir == "" {
		t.Skip("set VELORAX_PACKAGED_DIR to an extracted native release")
	}
	rawManifest, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var manifest release.Manifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		t.Fatalf("parse manifest.json: %v", err)
	}
	binary := "velorax"
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	binPath := filepath.Join(dir, binary)
	binBytes, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read packaged binary %s: %v", binary, err)
	}
	sum := sha256.Sum256(binBytes)
	if got, want := hex.EncodeToString(sum[:]), manifest.Files[binary]; got != want {
		t.Fatalf("manifest sha256 mismatch for %s: got %s, want %s", binary, got, want)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, binPath, "-version").CombinedOutput()
	if err != nil {
		t.Fatalf("%s -version: %v\n%s", binary, err, out)
	}
	wantVersion := "velorax " + manifest.Version
	if !strings.Contains(string(out), wantVersion) {
		t.Fatalf("%s -version = %q, want substring %q", binary, string(out), wantVersion)
	}

	out, err = exec.CommandContext(ctx, binPath, "-h").CombinedOutput()
	if err != nil {
		t.Fatalf("%s -h: %v\n%s", binary, err, out)
	}

	out, err = exec.CommandContext(ctx, binPath, "-package-probe-invalid-flag").CombinedOutput()
	if err == nil {
		t.Fatalf("%s accepted invalid flag: %s", binary, out)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("%s invalid flag exit = %v (%s), want exit code 2", binary, err, out)
	}
}
