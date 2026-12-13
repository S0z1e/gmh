package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"velorax/internal/hooks"
)

func TestShellHooksSessionStartAndTrustGating(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook test")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("VELORAX_PLUGINS", "0")

	root := t.TempDir()
	logFile := filepath.Join(root, "session-hooks.jsonl")

	// Untrusted workspace must NOT load project shell hooks.
	projCfg := `{"hooks":{"SessionStart":[{"command":"cat >> ` + logFile + `"}]}}`
	if err := os.WriteFile(filepath.Join(root, ".velorax.json"), []byte(projCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	globalDir := filepath.Join(home, ".velorax")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	globalCfg := `{"defaultProvider":"mock","defaultModel":"m","providers":{"mock":{"baseUrl":"http://127.0.0.1:1","api":"chat","apiKey":"fake","model":"m"}}}`
	if err := os.WriteFile(filepath.Join(globalDir, "config.json"), []byte(globalCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	untrusted, err := Setup(Params{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	_ = untrusted.Close()
	if _, statErr := os.Stat(logFile); !os.IsNotExist(statErr) {
		t.Fatalf("untrusted workspace executed project SessionStart hook")
	}

	// Trusted workspace runs SessionStart on initial startup and on NewSession.
	trusted, err := Setup(Params{Root: root, WorkspaceTrust: "trust"})
	if err != nil {
		t.Fatal(err)
	}
	defer trusted.Close()

	firstID := trusted.Store.ID
	secondStore, err := trusted.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("expected SessionStart hook log: %v", err)
	}
	// Each cat appends one JSON object without newline; decode a stream of JSON objects.
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	var payloads []hooks.Payload
	for dec.More() {
		var p hooks.Payload
		if err := dec.Decode(&p); err != nil {
			t.Fatalf("decode hook payload: %v (raw=%q)", err, string(raw))
		}
		payloads = append(payloads, p)
	}
	if len(payloads) != 2 {
		t.Fatalf("SessionStart payloads = %d, want 2 (%+v)", len(payloads), payloads)
	}
	if payloads[0].Event != hooks.EventSessionStart || payloads[0].SessionID != firstID {
		t.Fatalf("first payload = %+v, want SessionStart for %q", payloads[0], firstID)
	}
	if payloads[1].Event != hooks.EventSessionStart || payloads[1].SessionID != secondStore.ID {
		t.Fatalf("second payload = %+v, want SessionStart for %q", payloads[1], secondStore.ID)
	}
}
