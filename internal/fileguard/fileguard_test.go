package fileguard

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRelativePathConfinement(t *testing.T) {
	root := t.TempDir()
	for _, good := range []string{"a.txt", "./a/b.go", filepath.Join(root, "sub/file.txt")} {
		rel, err := RelativePath(root, good)
		if err != nil {
			t.Fatalf("RelativePath(%q) unexpected err: %v", good, err)
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("RelativePath(%q) escaped: %q", good, rel)
		}
	}
	for _, bad := range []string{"", "../outside.txt", "a/../../outside.txt", filepath.Join(filepath.Dir(root), "other.txt")} {
		if rel, err := RelativePath(root, bad); err == nil {
			t.Fatalf("RelativePath(%q) = %q, expected confinement error", bad, rel)
		}
	}
}

func TestSymlinkEscapeRejectedByOpenReadValidatePrepare(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test")
	}
	parent := t.TempDir()
	root := filepath.Join(parent, "ws")
	outside := filepath.Join(parent, "secret")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "key.txt"), []byte("topsecret"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "linkdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "key.txt"), filepath.Join(root, "linkfile")); err != nil {
		t.Fatal(err)
	}

	for _, escape := range []string{"linkfile", "linkdir/key.txt", "linkdir/newfile.txt"} {
		if f, err := Open(root, escape); err == nil {
			_ = f.Close()
			t.Fatalf("Open(%q) escaped workspace", escape)
		}
		if _, err := ReadFile(root, escape); err == nil {
			t.Fatalf("ReadFile(%q) escaped workspace", escape)
		}
		if _, err := Validate(root, escape); err == nil {
			t.Fatalf("Validate(%q) escaped workspace", escape)
		}
		if tgt, err := Prepare(root, escape); err == nil {
			_ = tgt.Close()
			t.Fatalf("Prepare(%q) escaped workspace", escape)
		}
	}
}

func TestPrepareReadFileAndCheckRoundTrip(t *testing.T) {
	root := t.TempDir()
	want := []byte("hello fileguard\n")
	if err := os.WriteFile(filepath.Join(root, "doc.txt"), want, 0644); err != nil {
		t.Fatal(err)
	}

	tgt, err := Prepare(root, "doc.txt")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer tgt.Close()

	if err := tgt.Check(); err != nil {
		t.Fatalf("initial Check: %v", err)
	}
	got, err := tgt.ReadFile()
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("ReadFile = %q, want %q", got, want)
	}
}
