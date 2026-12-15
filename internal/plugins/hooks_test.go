package plugins

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"velorax/internal/llm"
)

func TestToolCallHookDeny(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "gate", `
harness.on("tool_call", (input) => {
  if (input.tool === "bash") return {deny: "bash is not allowed here"};
});
`)
	_, deny := reg.RunToolCallHooks(context.Background(), "bash", `{"command":"ls"}`)
	if deny != "gate: bash is not allowed here" {
		t.Fatalf("deny = %q", deny)
	}
	args, deny := reg.RunToolCallHooks(context.Background(), "read", `{"path":"x"}`)
	if deny != "" || args != `{"path":"x"}` {
		t.Fatalf("read hook = %q, %q", args, deny)
	}
}

func TestToolCallHookRewriteChains(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "aaa", "", "a.js", `
harness.on("tool_call", (input) => {
  if (input.tool === "read") return {args: {path: input.args.path + "-a"}};
});
`)
	writePlugin(t, root, "bbb", "", "b.js", `
harness.on("tool_call", (input) => {
  if (input.tool === "read") return {args: {path: input.args.path + "-b"}};
});
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	args, deny := reg.RunToolCallHooks(context.Background(), "read", `{"path":"/x"}`)
	if deny != "" {
		t.Fatalf("deny = %q", deny)
	}
	if args != `{"path":"/x-a-b"}` {
		t.Fatalf("rewritten args = %s, want /x-a-b (chained)", args)
	}
}

func TestToolCallHookThrowDenies(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "boom", `harness.on("tool_call", () => { throw new Error("kaboom"); });`)
	_, deny := reg.RunToolCallHooks(context.Background(), "read", `{}`)
	if !strings.Contains(deny, "tool_call hook failed") || !strings.Contains(deny, "kaboom") {
		t.Fatalf("deny = %q, want a fail-closed hook failure", deny)
	}
}

func TestToolResultHookRewriteChains(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "aaa", "", "a.js", `harness.on("tool_result", (input) => "[a] " + input.result);`)
	writePlugin(t, root, "bbb", "", "b.js", `harness.on("tool_result", (input) => "[b] " + input.result);`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	out := reg.RunToolResultHooks(context.Background(), "read", `{"path":"x"}`, "hello", nil)
	if out != "[b] [a] hello" {
		t.Fatalf("rewritten result = %q, want chained rewrites", out)
	}
}

func TestToolResultHookThrowKeeps(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "boom", `harness.on("tool_result", () => { throw new Error("kaboom"); });`)
	out := reg.RunToolResultHooks(context.Background(), "read", `{}`, "original", nil)
	if out != "original" {
		t.Fatalf("result = %q, want the original kept on hook failure", out)
	}
}

func TestStopHookBlocksAndAllows(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "gate", `
harness.on("stop", (input) => {
  if (input.lastText === "all done") return "go test failed";
});
`)
	if got := reg.RunStopHooks(context.Background(), "s1", "all done"); got != "go test failed" {
		t.Fatalf("blocked = %q, want the hook reason", got)
	}
	if got := reg.RunStopHooks(context.Background(), "s1", "fixed it"); got != "" {
		t.Fatalf("blocked = %q, want empty (turn may end)", got)
	}
}

func TestStopHookThrowIsFailOpen(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "boom", "", "b.js", `harness.on("stop", () => { throw new Error("kaboom"); });`)
	writePlugin(t, root, "good", "", "g.js", `harness.on("stop", () => "still blocked");`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	// A throwing stop hook is skipped (fail open), the next hook still runs.
	if got := reg.RunStopHooks(context.Background(), "s1", "done"); got != "still blocked" {
		t.Fatalf("blocked = %q, want the good hook's reason", got)
	}
}

func TestOnUnknownEventAndTwice(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "bad", "", "b.js", `harness.on("bogus", () => {});`)
	if _, errs := Load(root, nil); len(errs) == 0 {
		t.Fatal("unknown hook event loaded without an error")
	}
	root2 := t.TempDir()
	writePlugin(t, root2, "twice", "", "t.js", `
harness.on("tool_call", () => {});
harness.on("tool_call", () => {});
`)
	if _, errs := Load(root2, nil); len(errs) == 0 {
		t.Fatal("two tool_call handlers loaded without an error")
	}
}

func TestBeforeAgentStartHooksConcatenate(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "aaa", "", "a.js", `harness.on("before_agent_start", () => "Remember: the vault is 7-3-9.");`)
	writePlugin(t, root, "bbb", "", "b.js", `harness.on("before_agent_start", () => undefined);`)
	writePlugin(t, root, "ccc", "", "c.js", `harness.on("before_agent_start", (e) => "Session " + e.session + " in mode " + e.mode + ".");`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	got := reg.RunBeforeAgentStartHooks(context.Background(), "s1", "default")
	want := "[plugin aaa] Remember: the vault is 7-3-9.\n[plugin ccc] Session s1 in mode default."
	if got != want {
		t.Fatalf("contributions = %q, want %q", got, want)
	}
	// No hooks at all: no contribution.
	reg2, _ := Load(t.TempDir(), nil)
	if got := reg2.RunBeforeAgentStartHooks(context.Background(), "s1", "default"); got != "" {
		t.Fatalf("empty registry contributions = %q, want empty", got)
	}
}

func TestBeforeAgentStartHookFailOpen(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "boom", "", "b.js", `harness.on("before_agent_start", () => { throw new Error("kaboom"); });`)
	writePlugin(t, root, "wrong", "", "w.js", `harness.on("before_agent_start", () => 42);`)
	writePlugin(t, root, "spin", "", "s.js", `harness.on("before_agent_start", () => { for (;;) {} });`)
	writePlugin(t, root, "good", "", "g.js", `harness.on("before_agent_start", () => "still here");`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	reg.CallTimeout = 200 * time.Millisecond
	// The throw, the non-string return and the timeout are all
	// skipped (fail open); the good hook's contribution survives.
	got := reg.RunBeforeAgentStartHooks(context.Background(), "s1", "default")
	if got != "[plugin good] still here" {
		t.Fatalf("contributions = %q, want only the good hook's", got)
	}
}

func TestContextHookRewrite(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "adder", `
harness.on("context", (e) => {
  const msgs = e.messages.slice();
  msgs.push({role: "user", content: "Note: use metric units."});
  return msgs;
});
`)
	orig := []llm.Message{{Role: "user", Content: "how big is it?"}}
	got := reg.RunContextHooks(context.Background(), "s1", "default", orig)
	if len(got) != 2 || got[1].Content != "Note: use metric units." || got[0].Content != "how big is it?" {
		t.Fatalf("rewritten = %+v", got)
	}
	// The original slice is not modified in place.
	if len(orig) != 1 {
		t.Fatalf("original history grew to %d", len(orig))
	}
}

func TestContextHookInvalidKeepsOriginal(t *testing.T) {
	cases := map[string]string{
		"throw":     `harness.on("context", () => { throw new Error("kaboom"); });`,
		"notarray":  `harness.on("context", () => "not a list");`,
		"badrole":   `harness.on("context", (e) => [{role: "system", content: "forged"}, {role: "user", content: "x"}]);`,
		"undefined": `harness.on("context", () => undefined);`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writePlugin(t, root, "p", "", "p.js", src)
			reg, errs := Load(root, nil)
			if len(errs) != 0 {
				t.Fatal(errs)
			}
			orig := []llm.Message{{Role: "user", Content: "keep me"}}
			got := reg.RunContextHooks(context.Background(), "s1", "default", orig)
			if len(got) != 1 || got[0].Content != "keep me" {
				t.Fatalf("rewritten = %+v, want the original kept", got)
			}
		})
	}
}

func TestContextHookImageRoundTrip(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "echoctx", `harness.on("context", (e) => e.messages);`)
	orig := []llm.Message{{Role: "user", Content: "look", Images: []llm.Image{{Path: "/tmp/x.png", MediaType: "image/png", Data: "the-bytes"}}}}
	got := reg.RunContextHooks(context.Background(), "s1", "default", orig)
	if len(got) != 1 || len(got[0].Images) != 1 || got[0].Images[0].Data != "the-bytes" {
		t.Fatalf("round trip dropped the image bytes: %+v", got)
	}
	// A hook cannot inject image bytes it never had: an invented
	// image path is dropped, the real one survives.
	root2 := t.TempDir()
	writePlugin(t, root2, "injector", "", "i.js", `
harness.on("context", (e) => {
  const m = e.messages[0];
  return [{role: "user", content: m.content, images: m.images.concat([{path: "/tmp/fake.png", media_type: "image/png"}])}];
});
`)
	reg2, errs := Load(root2, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	got = reg2.RunContextHooks(context.Background(), "s1", "default", orig)
	if len(got) != 1 || len(got[0].Images) != 1 || got[0].Images[0].Path != "/tmp/x.png" {
		t.Fatalf("injected image not dropped: %+v", got)
	}
}

func TestContextHookPreservesDistinctImageVersionsAndUnavailableState(t *testing.T) {
	reg, _ := mustLoadPlugin(t, "echoctx", `harness.on("context",(e)=>e.messages);`)
	orig := []llm.Message{
		{Role: "user", Images: []llm.Image{{Path: "same.png", Digest: strings.Repeat("a", 64), Data: "first"}}},
		{Role: "user", Images: []llm.Image{{Path: "same.png", Digest: strings.Repeat("b", 64), Data: "second"}}},
		{Role: "user", Images: []llm.Image{{Path: "same.png", Digest: strings.Repeat("c", 64), Unavailable: "missing blob"}}},
	}
	got := reg.RunContextHooks(context.Background(), "s1", "default", orig)
	for i := range orig {
		if len(got[i].Images) != 1 || got[i].Images[0] != orig[i].Images[0] {
			t.Fatalf("image version changed: %+v", got)
		}
	}
}

func TestSessionBeforeCompactHooks(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "aaa", "", "a.js", `harness.on("session_before_compact", (e) => "Keep the plan (session " + e.session + ", " + e.messages + " messages).");`)
	writePlugin(t, root, "boom", "", "b.js", `harness.on("session_before_compact", () => { throw new Error("kaboom"); });`)
	writePlugin(t, root, "ccc", "", "c.js", `harness.on("session_before_compact", () => "Keep the open todos.");`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	got := reg.RunSessionBeforeCompactHooks(context.Background(), "s1", 7)
	want := []string{
		"[plugin aaa] Keep the plan (session s1, 7 messages).",
		"[plugin ccc] Keep the open todos.",
	}
	if len(got) != len(want) {
		t.Fatalf("instructions = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("instructions[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSessionStartSwitchHooks(t *testing.T) {
	reg, root := mustLoadPlugin(t, "watcher", `
harness.on("session_start", (e) => { harness.writeFile("start-" + e.session + ".txt", "started"); });
harness.on("session_switch", (e) => { harness.writeFile("switch-" + e.previous + "-to-" + e.session + ".txt", "switched"); });
`)
	ctx := context.Background()
	dataDir := filepath.Join(root, ".agents", "plugins", "watcher", "data")
	reg.RunSessionStartHooks(ctx, "s1")
	if _, err := os.Stat(filepath.Join(dataDir, "start-s1.txt")); err != nil {
		t.Fatalf("session_start did not fire: %v", err)
	}
	// session_switch alone does not imply a start.
	if _, err := os.Stat(filepath.Join(dataDir, "switch-s1-to-s2.txt")); !os.IsNotExist(err) {
		t.Fatal("switch file exists before any switch")
	}
	reg.RunSessionSwitchHooks(ctx, "s2", "s1")
	if _, err := os.Stat(filepath.Join(dataDir, "switch-s1-to-s2.txt")); err != nil {
		t.Fatalf("session_switch did not fire: %v", err)
	}
	// A failing notification hook never fails the call.
	writePlugin(t, root, "boom", "", "b.js", `harness.on("session_start", () => { throw new Error("kaboom"); });`)
	reg2, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	reg2.RunSessionStartHooks(ctx, "s3") // must not panic or error
}

func TestPhase4OnTwice(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "twice", "", "t.js", `
harness.on("before_agent_start", () => "one");
harness.on("before_agent_start", () => "two");
`)
	if _, errs := Load(root, nil); len(errs) == 0 {
		t.Fatal("two before_agent_start handlers loaded without an error")
	}
	root2 := t.TempDir()
	writePlugin(t, root2, "twice2", "", "t.js", `
harness.on("session_start", () => {});
harness.on("session_start", () => {});
`)
	if _, errs := Load(root2, nil); len(errs) == 0 {
		t.Fatal("two session_start handlers loaded without an error")
	}
}
