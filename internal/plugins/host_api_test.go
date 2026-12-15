package plugins

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCallAsyncHandler(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "asyncp", `harness.registerTool("dbl", "Double it.", {type: "object", properties: {n: {type: "number"}}, required: ["n"]}, async (args) => "async:" + (args.n * 2));`)
	out, err := reg.Call(context.Background(), "dbl", `{"n":21}`)
	if err != nil {
		t.Fatal(err)
	}
	if out != "async:42" {
		t.Fatalf("async call = %q, want async:42", out)
	}
}

func TestCallMemoryLimitThenReusable(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "hog", `
harness.registerTool("hog", "Allocate past the limit.", {type: "object", properties: {}}, () => { const a = new Array(10_000_000).fill(1); return a.length; });
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}}, (args) => "echo:" + args.msg);
`)
	if _, err := reg.Call(context.Background(), "hog", `{}`); err == nil || !strings.Contains(err.Error(), "memory limit") {
		t.Fatalf("hog err = %v, want a memory-limit error", err)
	}
	// Spike finding 1: after a limit hit the runtime must run again
	// (ClearInterrupt + ResetAllocation), not fail with the stale
	// interrupt.
	out, err := reg.Call(context.Background(), "echo", `{"msg":"after"}`)
	if err != nil {
		t.Fatalf("runtime unusable after limit hit: %v", err)
	}
	if out != "echo:after" {
		t.Fatalf("echo after limit = %q", out)
	}
}

func TestCallTimeoutThenReusable(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "spin", `
harness.registerTool("spin", "Loop forever.", {type: "object", properties: {}}, () => { for (;;) {} });
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}}, (args) => "echo:" + args.msg);
`)
	reg.CallTimeout = 200 * time.Millisecond
	if _, err := reg.Call(context.Background(), "spin", `{}`); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("spin err = %v, want a timeout", err)
	}
	out, err := reg.Call(context.Background(), "echo", `{"msg":"after"}`)
	if err != nil {
		t.Fatalf("runtime unusable after timeout: %v", err)
	}
	if out != "echo:after" {
		t.Fatalf("echo after timeout = %q", out)
	}
}

func TestStoreJail(t *testing.T) {
	root := t.TempDir()
	storeJS := func(prefix string) string {
		return fmt.Sprintf(`
harness.registerTool(%q, "Write a store file.", {type: "object", properties: {path: {type: "string"}, content: {type: "string"}}, required: ["path", "content"]}, (args) => { harness.writeFile(args.path, args.content); return "wrote " + args.path; });
harness.registerTool(%q, "Read a store file.", {type: "object", properties: {path: {type: "string"}}, required: ["path"]}, (args) => harness.readFile(args.path));
`, prefix+"write", prefix+"read")
	}
	writePlugin(t, root, "storea", "", "s.js", storeJS("a"))
	writePlugin(t, root, "storeb", "", "s.js", storeJS("b"))
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	ctx := context.Background()
	// Round-trip inside the data dir, and the file really lands there.
	out, err := reg.Call(ctx, "awrite", `{"path":"state.json","content":"{\"a\":1}"}`)
	if err != nil || out != "wrote state.json" {
		t.Fatalf("write = %q, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agents", "plugins", "storea", "data", "state.json")); err != nil {
		t.Fatalf("state file not in the data dir: %v", err)
	}
	// The second plugin cannot see the first plugin's file: its data
	// dir is its own.
	if _, err := reg.Call(ctx, "bread", `{"path":"state.json"}`); err == nil {
		t.Fatal("cross-plugin store read should fail")
	}
	// Escapes are refused, and nothing lands outside the data dir.
	for _, bad := range []string{"../escape.json", "../../escape.json", "/abs.json", "sub/../../escape.json"} {
		if _, err := reg.Call(ctx, "awrite", fmt.Sprintf(`{"path":%q,"content":"x"}`, bad)); err == nil || !strings.Contains(err.Error(), "outside the plugin data dir") && !strings.Contains(err.Error(), "must be relative") {
			t.Fatalf("write %q err = %v, want a jail refusal", bad, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".agents", "plugins", "storea", "escape.json")); !os.IsNotExist(err) {
		t.Fatal("escape file landed in the plugin dir")
	}
	if _, err := os.Stat(filepath.Join(root, ".agents", "plugins", "escape.json")); !os.IsNotExist(err) {
		t.Fatal("escape file landed in the plugins dir")
	}
	// A missing file is a catchable error, not a crash.
	if _, err := reg.Call(ctx, "aread", `{"path":"nope.json"}`); err == nil {
		t.Fatal("missing store file should error")
	}
}

func TestLogDoesNotCrash(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "logger", `harness.registerTool("loud", "Log and return.", {type: "object", properties: {}}, () => { harness.log("hello", 42, {x: 1}); return "ok"; });`)
	out, err := reg.Call(context.Background(), "loud", `{}`)
	if err != nil || out != "ok" {
		t.Fatalf("loud = %q, %v", out, err)
	}
}

func TestRegisterCommand(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "shout", `
harness.registerCommand("shout", "Shout.", (args) => "SHOUT: " + args);
harness.registerCommand("obj", "Return an object.", (args) => ({loud: true, args: args}));
`)
	if !reg.HasCommand("shout") || !reg.HasCommand("obj") {
		t.Fatal("commands not registered")
	}
	out, err := reg.CallCommand(context.Background(), "shout", "hello")
	if err != nil || out != "SHOUT: hello" {
		t.Fatalf("shout = %q, %v", out, err)
	}
	out, err = reg.CallCommand(context.Background(), "obj", "x")
	if err != nil || out != `{"loud":true,"args":"x"}` {
		t.Fatalf("obj = %q, %v", out, err)
	}
	if _, err := reg.CallCommand(context.Background(), "nope", ""); err == nil {
		t.Fatal("unknown command ran without an error")
	}
}

func TestRegisterCommandBuiltinCollision(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "bad", "", "b.js", `harness.registerCommand("model", "Collides.", () => "x");`)
	_, errs := Load(root, nil)
	if len(errs) == 0 {
		t.Fatal("command colliding with a built-in loaded without an error")
	}
}

func TestRegisterCommandAfterLoadRejected(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "late", `
harness.registerTool("late", "Tries to register a command from a handler.", {type: "object", properties: {}}, () => {
  harness.registerCommand("nope", "Too late.", () => "x");
  return "registered";
});
`)
	if _, err := reg.Call(context.Background(), "late", `{}`); err == nil || !strings.Contains(err.Error(), "top level") {
		t.Fatalf("late register err = %v, want a top-level error", err)
	}
}

func TestCommandTimeout(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "spin", `harness.registerCommand("spin", "Loop forever.", () => { for (;;) {} });`)
	reg.CallTimeout = 200 * time.Millisecond
	if _, err := reg.CallCommand(context.Background(), "spin", ""); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("spin err = %v, want a timeout", err)
	}
}

func TestModeSetterGetter(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "modes", `
harness.registerCommand("goplan", "Go plan.", () => { harness.setMode("plan"); return "switched"; });
harness.registerCommand("whatmode", "What mode.", () => harness.getMode());
harness.registerCommand("badmode", "Bad mode.", () => { harness.setMode("nope"); return "never"; });
`)
	mode := "default"
	reg.ModeSetter = func(name string) error {
		if name != "default" && name != "plan" {
			return fmt.Errorf("unknown tool mode %q", name)
		}
		mode = name
		return nil
	}
	reg.ModeGetter = func() string { return mode }
	out, err := reg.CallCommand(context.Background(), "goplan", "")
	if err != nil || out != "switched" || mode != "plan" {
		t.Fatalf("goplan = %q, %v, mode %q", out, err, mode)
	}
	out, err = reg.CallCommand(context.Background(), "whatmode", "")
	if err != nil || out != "plan" {
		t.Fatalf("whatmode = %q, %v", out, err)
	}
	if _, err := reg.CallCommand(context.Background(), "badmode", ""); err == nil || !strings.Contains(err.Error(), "unknown tool mode") {
		t.Fatalf("badmode err = %v, want an unknown-mode error", err)
	}
}

func TestGetModeDefaultWithoutSetter(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "modes", `
harness.registerCommand("whatmode", "What mode.", () => harness.getMode());
harness.registerCommand("goplan", "Go plan.", () => { harness.setMode("plan"); return "switched"; });
`)
	out, err := reg.CallCommand(context.Background(), "whatmode", "")
	if err != nil || out != "default" {
		t.Fatalf("whatmode without setter = %q, %v", out, err)
	}
	if _, err := reg.CallCommand(context.Background(), "goplan", ""); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("setMode without setter err = %v, want a not-available error", err)
	}
}

func TestStoreRejectsSymlinkEscape(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writePlugin(t, root, "store", "", "s.js", `
harness.registerTool("store_read", "Read.", {type:"object"}, () => harness.readFile("escape/secret"));
harness.registerTool("store_write", "Write.", {type:"object"}, () => {harness.writeFile("escape/secret", "bad"); return "ok";});`)
	data := filepath.Join(root, ".agents", "plugins", "store", "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("safe"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(data, "escape")); err != nil {
		t.Fatal(err)
	}
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, tool := range []string{"store_read", "store_write"} {
		if _, err := reg.Call(context.Background(), tool, `{}`); err == nil {
			t.Fatalf("%s escaped store", tool)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(outside, "secret")); err != nil || string(raw) != "safe" {
		t.Fatalf("outside file = %q, %v", raw, err)
	}
}
