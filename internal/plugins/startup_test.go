package plugins_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"minimalharness/internal/app"
	"minimalharness/internal/plugins"
	"minimalharness/internal/rpc"
)

func TestRPCReadyAfterInitialPluginTimeout(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HARNESS_PLUGINS", "1")
	t.Setenv("OPENAI_API_KEY", "test")
	cfg := `{"providers":{"mock":{"apiKey":"$OPENAI_API_KEY","baseUrl":"http://127.0.0.1:1","api":"chat","model":"mock"}}}`
	if err := os.WriteFile(filepath.Join(root, ".harness.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	plugins.WriteTestPlugin(t, root, "delayed", "", "entry.js", `
harness.registerTool("late_tool", "Late tool.", {type: "object"}, () => "late");
harness.registerCommand("late_command", "Late command.", () => "late");
harness.on("before_agent_start", () => "late hook");`)
	plugins.WriteTestPlugin(t, root, "healthy", "", "entry.js", `
harness.registerTool("active_session", "Current session.", {type: "object"}, () => harness.getSession());`)

	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		resume := sync.OnceFunc(func() { close(release) })
		defer resume()
		plugins.AfterInitialLoad(t, func(name string) {
			if name == "delayed" {
				<-release // Return a successful candidate only after RPC is ready.
			} else {
				time.Sleep(time.Second) // Within the healthy plugin's own deadline.
			}
		})
		a, err := app.Setup(app.Params{Root: root, WorkspaceTrust: "trust"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = a.Store.Close() })
		infos := a.Plugins.Infos()
		if len(infos) != 2 {
			t.Fatalf("discovery = %+v", infos)
		}
		skipped, loaded := infos[0], infos[1]
		if skipped.Name != "delayed" || skipped.State != "skipped" || len(skipped.Tools) != 0 ||
			!strings.Contains(skipped.Reason, "timed out after 5s") {
			t.Fatalf("delayed plugin = %+v", skipped)
		}
		if loaded.Name != "healthy" || loaded.State != "loaded" {
			t.Fatalf("healthy plugin = %+v", loaded)
		}
		if got, err := a.Plugins.Call(t.Context(), "active_session", "{}"); err != nil || got != a.Store.ID {
			t.Fatalf("healthy tool = %q, %v; want session %q", got, err, a.Store.ID)
		}

		var output bytes.Buffer
		if err := rpc.Run(a, &app.Runner{App: a}, strings.NewReader(""), &output); err != nil {
			t.Fatal(err)
		}
		var event rpc.Event
		if err := json.NewDecoder(&output).Decode(&event); err != nil || event.Type != "ready" {
			t.Fatalf("first RPC event = %q, %v; want ready", event.Type, err)
		}

		resume()
		synctest.Wait()
		if a.Plugins.Has("late_tool") || a.Plugins.HasCommand("late_command") {
			t.Fatal("late completion published a tool or command")
		}
		if hook := a.Plugins.RunBeforeAgentStartHooks(t.Context(), a.Store.ID, "default"); hook != "" {
			t.Fatalf("late completion published a hook: %q", hook)
		}
	})
}
