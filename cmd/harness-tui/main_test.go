package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"minimalharness/internal/app"
)

func TestStartupInfoSurfacesMaxSteps(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	root := t.TempDir()
	cfg := `{"providers":{"mock":{"apiKey":"$OPENAI_API_KEY","baseUrl":"https://example.invalid/v1","api":"chat","model":"mock"}}}`
	if err := os.WriteFile(filepath.Join(root, ".harness.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		param int
		want  string
	}{
		{"default", 0, "max steps 50"},
		{"positive", 12, "max steps 12"},
		{"unlimited", -1, "max steps unlimited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := app.Setup(app.Params{WorkspaceTrust: "trust", Root: root, MaxSteps: tc.param})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			if got := startupInfo(a); !strings.Contains(got, tc.want) {
				t.Fatalf("startupInfo = %q, want %q", got, tc.want)
			}
		})
	}
}
