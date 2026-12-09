package main

import (
	"flag"
	"testing"
)

func TestTUIForwardsExplicitRebindAndBooleanFlags(t *testing.T) {
	args := tuiArgs("harness-tui", "/project", "suggest", "model", "chat", "provider", "config", 7, "old", true, "", 128000, false, 13, 42, 900, true, []string{"picture.png"}, []string{"server log.txt"}, "trust", true)
	fs := flag.NewFlagSet("harness-tui", flag.ContinueOnError)
	for _, name := range []string{"root", "workspace-trust", "mode", "model", "api", "provider", "config", "resume", "session"} {
		fs.String(name, "", "")
	}
	for _, name := range []string{"max-steps", "context-limit", "bash-timeout", "bg-threshold", "bg-max-lifetime"} {
		fs.Int(name, 0, "")
	}
	rebind := fs.Bool("rebind-session", false, "")
	steal := fs.Bool("steal", false, "")
	deny := fs.Bool("deny-instead-of-prompt", true, "")
	sandbox := fs.Bool("sandbox", false, "")
	image := fs.String("image", "", "")
	file := fs.String("attach", "", "")
	if err := fs.Parse(args[1:]); err != nil {
		t.Fatal(err)
	}
	if len(fs.Args()) != 0 || !*rebind || !*steal || *deny || !*sandbox || *image != "picture.png" || *file != "server log.txt" || fs.Lookup("max-steps").Value.String() != "7" || fs.Lookup("bg-threshold").Value.String() != "42" || fs.Lookup("bg-max-lifetime").Value.String() != "900" {
		t.Fatalf("incomplete TUI flag forwarding: args=%v rest=%v", args, fs.Args())
	}
}

func TestTUIMaxStepsForwarding(t *testing.T) {
	omitted := tuiArgs("harness-tui", "/project", "", "", "", "", "", -1, "", false, "", 0, false, 0, -1, -1, false, nil, nil, "", false)
	for i := 0; i < len(omitted); i++ {
		if omitted[i] == "-max-steps" {
			t.Fatalf("unset max-steps should be omitted from tuiArgs: %v", omitted)
		}
	}
	unlimited := tuiArgs("harness-tui", "/project", "", "", "", "", "", 0, "", false, "", 0, false, 0, -1, -1, false, nil, nil, "", false)
	foundZero := false
	for i := 0; i+1 < len(unlimited); i++ {
		if unlimited[i] == "-max-steps" && unlimited[i+1] == "0" {
			foundZero = true
		}
	}
	if !foundZero {
		t.Fatalf("unlimited max-steps 0 not forwarded in tuiArgs: %v", unlimited)
	}

	positive := tuiArgs("harness-tui", "/project", "", "", "", "", "", 40, "", false, "", 0, false, 0, -1, -1, false, nil, nil, "", false)
	foundPositive := false
	for i := 0; i+1 < len(positive); i++ {
		if positive[i] == "-max-steps" && positive[i+1] == "40" {
			foundPositive = true
		}
	}
	if !foundPositive {
		t.Fatalf("positive max-steps 40 not forwarded in tuiArgs: %v", positive)
	}
}
