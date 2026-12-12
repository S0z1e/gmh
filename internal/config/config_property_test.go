package config

import (
	"math/rand"
	"testing"
)

// TestPropertyConfigMergeAndMaxStepsInvariants covers Bug Group 18:
//   - Merging nil MaxSteps inherits base; non-nil overrides; negative fails Validate.
//   - ResolveAPIKey supports both literal API keys and $ENV references.
func TestPropertyConfigMergeAndMaxStepsInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(18181))

	for trial := range 100 {
		baseSteps := rng.Intn(200)
		base := &File{
			DefaultProvider: "p1",
			DefaultModel:    "m1",
			MaxSteps:        &baseSteps,
		}
		over := &File{}
		var wantSteps int
		if rng.Intn(2) == 0 {
			wantSteps = baseSteps
		} else {
			v := rng.Intn(300)
			over.MaxSteps = &v
			wantSteps = v
		}
		Merge(base, over)
		if base.MaxSteps == nil || *base.MaxSteps != wantSteps {
			t.Fatalf("trial %d: merged MaxSteps=%v want=%d", trial, base.MaxSteps, wantSteps)
		}
	}

	// Negative MaxSteps MUST be rejected by Validate.
	neg := -1
	if err := Validate(&File{MaxSteps: &neg}); err == nil {
		t.Fatal("Validate accepted negative MaxSteps")
	}
	// Explicit 0 (unlimited) MUST be accepted by Validate.
	zero := 0
	if err := Validate(&File{MaxSteps: &zero}); err != nil {
		t.Fatalf("Validate rejected MaxSteps=0: %v", err)
	}

	// Literal API keys vs $ENV references.
	t.Setenv("VELORAX_PROP_TEST_KEY", "secret-from-env")
	if got, err := ResolveAPIKey("sk-literal-123"); err != nil || got != "sk-literal-123" {
		t.Fatalf("ResolveAPIKey literal = %q, %v", got, err)
	}
	if got, err := ResolveAPIKey("$VELORAX_PROP_TEST_KEY"); err != nil || got != "secret-from-env" {
		t.Fatalf("ResolveAPIKey env = %q, %v", got, err)
	}
}
