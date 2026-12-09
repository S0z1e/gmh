package plugins_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

func startupWorkspace(t *testing.T) string {
	t.Helper()
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HARNESS_PLUGINS", "1")
	t.Setenv("OPENAI_API_KEY", "test")
	cfg := `{"providers":{"mock":{"apiKey":"$OPENAI_API_KEY","baseUrl":"http://127.0.0.1:1","api":"chat","model":"mock"}}}`
	if err := os.WriteFile(filepath.Join(root, ".harness.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestRPCReadyAfterInitialPluginTimeout(t *testing.T) {
	root := startupWorkspace(t)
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
		ctx := plugins.AfterInitialLoad(t.Context(), func(_ context.Context, name string) {
			if name == "delayed" {
				<-release // Return a successful candidate only after RPC is ready.
			} else {
				time.Sleep(time.Second) // Within the healthy plugin's own deadline.
			}
		})
		a, err := app.SetupContext(ctx, app.Params{Root: root, WorkspaceTrust: "trust"})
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

func TestCallerCancelsPluginStartup(t *testing.T) {
	root := startupWorkspace(t)
	for _, name := range []string{"first", "second"} {
		plugins.WriteTestPlugin(t, root, name, "", "entry.js", "")
	}
	params := app.Params{Root: root, WorkspaceTrust: "trust", SessionID: "cancelled-startup"}
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		candidates := make(chan context.Context, 2)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = plugins.AfterInitialLoad(ctx, func(loadCtx context.Context, _ string) {
			candidates <- loadCtx
			cancel()
			<-release
		})
		alreadyCancelled, stop := context.WithCancel(ctx)
		stop()
		if a, err := app.SetupContext(alreadyCancelled, params); a != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("already cancelled setup = %v, %v", a, err)
		}
		if len(candidates) != 0 || plugins.ActiveInitialLoads() != 0 {
			t.Fatal("already cancelled setup started an initializer")
		}

		start := time.Now()
		if a, err := app.SetupContext(ctx, params); a != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled setup = %v, %v", a, err)
		}
		synctest.Wait()
		if time.Since(start) != 0 || len(candidates) != 1 || plugins.ActiveInitialLoads() != 1 {
			t.Fatalf("cancelled setup took %s, started %d candidates, holding %d slots", time.Since(start), len(candidates), plugins.ActiveInitialLoads())
		}
		if err := (<-candidates).Err(); !errors.Is(err, context.Canceled) {
			t.Fatalf("initializer context = %v", err)
		}
		// Reopen the same session while the cancelled candidate is still blocked.
		a, err := app.Setup(params)
		if err != nil {
			t.Fatal(err)
		}
		defer a.Store.Close()
		if len(a.Plugins.Plugins()) != 2 {
			t.Fatalf("next discovery = %+v", a.Plugins.Infos())
		}
	})
}

func TestTotalPluginStartupDeadline(t *testing.T) {
	root := startupWorkspace(t)
	plugins.WriteTestPlugin(t, root, "active", "", "entry.js", `
harness.registerTool("active_tool", "Active.", {type: "object"}, () => "ready");
harness.registerCommand("active_command", "Active.", () => "ready");
harness.on("before_agent_start", () => "ready");`)
	stalls := []string{"slow_a", "slow_b", "slow_c", "slow_d", "slow_e"}
	for _, name := range stalls {
		plugins.WriteTestPlugin(t, root, name, "", "entry.js", "")
	}
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		ctx := plugins.AfterInitialLoad(t.Context(), func(_ context.Context, name string) {
			if name == "active" {
				time.Sleep(time.Second)
				return
			}
			<-release
		})
		start := time.Now()
		reg, warnings := plugins.Discover(ctx, root, nil, true)
		if elapsed := time.Since(start); elapsed != 15*time.Second {
			t.Fatalf("discovery took %s, want 15s", elapsed)
		}
		infos := reg.Infos()
		if len(infos) != 1+len(stalls) || infos[0].State != "loaded" || len(warnings) != len(stalls) {
			t.Fatalf("discovery = %+v, warnings = %v", infos, warnings)
		}
		for i, name := range stalls {
			reason := "15s total deadline"
			if i < 2 {
				reason = "timed out after 5s"
			}
			info := infos[i+1]
			if info.Name != name || info.State != "skipped" || len(info.Tools) != 0 || !strings.Contains(info.Reason, reason) ||
				!errors.Is(warnings[i], context.DeadlineExceeded) || !strings.Contains(warnings[i].Error(), name) {
				t.Fatalf("plugin %s: info = %+v, warning = %v", name, info, warnings[i])
			}
		}
		if got := plugins.ActiveInitialLoads(); got != 3 {
			t.Fatalf("holding %d slots, want the three admitted stalls", got)
		}
		if got, err := reg.Call(ctx, "active_tool", "{}"); got != "ready" || err != nil {
			t.Fatalf("healthy tool = %q, %v", got, err)
		}
		if got, err := reg.CallCommand(ctx, "active_command", ""); got != "ready" || err != nil {
			t.Fatalf("healthy command = %q, %v", got, err)
		}
		if got := reg.RunBeforeAgentStartHooks(ctx, "session", "default"); got != "[plugin active] ready" {
			t.Fatalf("healthy hook = %q", got)
		}
	})
}

func TestInitialLoadCapacityAcrossSetups(t *testing.T) {
	root := startupWorkspace(t)
	plugins.WriteTestPlugin(t, root, "slow", "", "entry.js", "")
	params := app.Params{Root: root, WorkspaceTrust: "trust", SessionID: "capacity"}
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		ctx := plugins.AfterInitialLoad(t.Context(), func(context.Context, string) { <-release })
		for attempt := 0; attempt < 6; attempt++ {
			start := time.Now()
			a, err := app.SetupContext(ctx, params)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.Store.Close(); err != nil {
				t.Fatal(err)
			}
			reason, elapsed := "timed out after 5s", 5*time.Second
			if attempt >= 4 {
				reason, elapsed = "4 plugin initialization slots are in use", 0
			}
			infos := a.Plugins.Infos()
			if len(infos) != 1 || infos[0].Name != "slow" || infos[0].State != "skipped" || !strings.Contains(infos[0].Reason, reason) ||
				time.Since(start) != elapsed || plugins.ActiveInitialLoads() != min(attempt+1, 4) {
				t.Fatalf("attempt %d: infos = %+v, elapsed = %s, slots = %d", attempt, infos, time.Since(start), plugins.ActiveInitialLoads())
			}
		}
		release <- struct{}{}
		synctest.Wait()
		if got := plugins.ActiveInitialLoads(); got != 3 {
			t.Fatalf("holding %d slots after one late return, want 3", got)
		}
		a, err := app.Setup(params)
		if err != nil {
			t.Fatal(err)
		}
		defer a.Store.Close()
		if infos := a.Plugins.Infos(); len(infos) != 1 || infos[0].State != "loaded" || plugins.ActiveInitialLoads() != 3 {
			t.Fatalf("setup after cleanup = %+v, slots = %d", infos, plugins.ActiveInitialLoads())
		}
	})
}
