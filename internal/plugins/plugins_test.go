package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moejs"

	"minimalharness/internal/llm"
)

const echoPlugin = `harness.registerTool("echo", "Echo back the message.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);`

type testRestartObserver struct {
	mu        sync.Mutex
	gate      func()
	ready     func()
	observers []chan restartKind
}

func (o *testRestartObserver) beforeLoad() {
	o.mu.Lock()
	gate := o.gate
	o.mu.Unlock()
	if gate != nil {
		gate()
	}
}

func (o *testRestartObserver) beforeInstall() {
	o.mu.Lock()
	ready := o.ready
	o.mu.Unlock()
	if ready != nil {
		ready()
	}
}

func (o *testRestartObserver) onEvent(kind restartKind) {
	o.mu.Lock()
	defer o.mu.Unlock()
	kept := o.observers[:0]
	for _, ch := range o.observers {
		select {
		case ch <- kind:
			kept = append(kept, ch)
		default:
		}
	}
	o.observers = kept
}

func ensureTestObserver(p *Plugin) *testRestartObserver {
	if obs, ok := p.restartObserver.(*testRestartObserver); ok && obs != nil {
		return obs
	}
	obs := &testRestartObserver{}
	p.restartObserver = obs
	return obs
}

func (p *Plugin) tryRestartLocked(ctx context.Context) bool {
	return p.restartLocked(ctx) == nil
}

func expireRestartBackoff(p *Plugin) {
	p.detachMu.Lock()
	p.nextRestartAt = time.Time{}
	p.detachMu.Unlock()
}

func watchRestart(p *Plugin) <-chan restartKind {
	obs := ensureTestObserver(p)
	ch := make(chan restartKind, maxLeakedRuntimes)
	obs.mu.Lock()
	obs.observers = append(obs.observers, ch)
	obs.mu.Unlock()
	return ch
}

func writePlugin(t *testing.T, root, name, manifest, entry, src string) string {
	t.Helper()
	dir := filepath.Join(root, ".agents", "plugins", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if manifest == "" {
		manifest = fmt.Sprintf(`{"name": %q, "description": "test plugin", "version": "0.1.0", "entry": %q}`, name, entry)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, entry), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func loadEcho(t *testing.T) (*Registry, string) {
	t.Helper()
	root := t.TempDir()
	writePlugin(t, root, "echo", "", "echo.js", echoPlugin)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatalf("load errors: %v", errs)
	}
	return reg, root
}

func TestLoadDiscoversPlugin(t *testing.T) {
	reg, _ := loadEcho(t)
	if len(reg.Plugins()) != 1 || reg.Plugins()[0].Name != "echo" {
		t.Fatalf("plugins = %v", reg.Plugins())
	}
	defs := reg.ToolDefs()
	if len(defs) != 1 || defs[0].Function.Name != "echo" {
		t.Fatalf("tool defs = %+v", defs)
	}
	if defs[0].Function.Description != "Echo back the message." {
		t.Fatalf("description = %q", defs[0].Function.Description)
	}
	out, err := reg.Call(context.Background(), "echo", `{"msg":"hi"}`)
	if err != nil {
		t.Fatal(err)
	}
	if out != "echo:hi" {
		t.Fatalf("call = %q, want echo:hi", out)
	}
	if _, err := reg.Call(context.Background(), "nope", `{}`); err == nil || !strings.Contains(err.Error(), "unknown plugin tool") {
		t.Fatalf("unknown tool err = %v", err)
	}
}

func TestRuntimeRebuildRejectsChangedRegistrations(t *testing.T) {
	reg, root := loadEcho(t)
	p := reg.Plugins()[0]
	entry := filepath.Join(root, ".agents", "plugins", "echo", "echo.js")
	if err := os.WriteFile(entry, []byte(strings.Replace(echoPlugin, "echo:", "reloaded:", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	reloaded := p.tryRestartLocked(t.Context())
	p.mu.Unlock()
	if !reloaded {
		t.Fatal("identical registrations could not be reloaded")
	}
	if err := os.WriteFile(entry, []byte(`harness.registerCommand("other", "different command", () => "other");`), 0600); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	reloaded = p.tryRestartLocked(t.Context())
	p.mu.Unlock()
	if reloaded {
		t.Fatal("installed a runtime with missing registered handlers")
	}
	if out, err := reg.Call(t.Context(), "echo", `{"msg":"hi"}`); err != nil || out != "reloaded:hi" {
		t.Fatalf("previous registration is no longer callable: %q, %v", out, err)
	}
}

func TestRuntimeRebuildRespectsContextDuringInitialization(t *testing.T) {
	reg, root := loadEcho(t)
	entry := filepath.Join(root, ".agents", "plugins", "echo", "echo.js")
	if err := os.WriteFile(entry, []byte(`while (true) {}`), 0600); err != nil {
		t.Fatal(err)
	}
	p := reg.Plugins()[0]
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done := make(chan bool, 1)
	go func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		done <- p.tryRestartLocked(ctx)
	}()
	select {
	case reloaded := <-done:
		if reloaded || ctx.Err() != context.DeadlineExceeded {
			t.Fatalf("runaway initialization returned reloaded=%t, context=%v", reloaded, ctx.Err())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runtime rebuild did not return when its context expired")
	}
}

func TestRuntimeRebuildCountsFailuresAndStopsAtLeakedRuntimeLimit(t *testing.T) {
	reg, root := loadEcho(t)
	p := reg.Plugins()[0]
	entry := filepath.Join(root, ".agents", "plugins", "echo", "echo.js")
	if err := os.WriteFile(entry, []byte("function {"), 0600); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for range maxPluginRestarts {
		expireRestartBackoff(p)
		if p.tryRestartLocked(t.Context()) {
			t.Fatal("invalid plugin reloaded")
		}
	}
	if len(p.restartTimes) != 0 {
		t.Fatalf("failed reloads consumed %d successful-restart slots", len(p.restartTimes))
	}
	if err := os.WriteFile(entry, []byte(echoPlugin), 0600); err != nil {
		t.Fatal(err)
	}
	// Failed initialization must not consume the successful-rebuild allowance.
	expireRestartBackoff(p)
	if !p.tryRestartLocked(t.Context()) {
		t.Fatal("failed reloads exhausted the successful restart budget")
	}
	if len(p.restartTimes) != 1 {
		t.Fatalf("successful restarts = %d, want 1", len(p.restartTimes))
	}
	// The leaked cap blocks only while those calls are still wedged.
	p.leaked = maxLeakedRuntimes
	if p.tryRestartLocked(t.Context()) {
		t.Fatal("reloaded with the maximum number of leaked runtimes")
	}
	if len(p.restartTimes) != 1 {
		t.Fatal("a leaked-cap refusal consumed a successful restart")
	}
	p.leaked--
	if !p.tryRestartLocked(t.Context()) {
		t.Fatal("reload did not recover when the leaked cap cleared")
	}
}

func TestRuntimeRebuildRegistrationMismatchDoesNotConsumeQuota(t *testing.T) {
	reg, root := loadEcho(t)
	p := reg.Plugins()[0]
	entry := filepath.Join(root, ".agents", "plugins", "echo", "echo.js")
	if err := os.WriteFile(entry, []byte(`harness.registerCommand("other", "different command", () => "other");`), 0600); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for range maxPluginRestarts {
		expireRestartBackoff(p)
		if p.tryRestartLocked(t.Context()) {
			t.Fatal("changed registrations were installed")
		}
	}
	if len(p.restartTimes) != 0 {
		t.Fatalf("registration mismatches consumed %d successful-restart slots", len(p.restartTimes))
	}
	if err := os.WriteFile(entry, []byte(echoPlugin), 0600); err != nil {
		t.Fatal(err)
	}
	expireRestartBackoff(p)
	if !p.tryRestartLocked(t.Context()) {
		t.Fatal("registration mismatches exhausted the successful restart budget")
	}
}

func TestRuntimeRebuildSuccessfulQuotaIsIndependentOfFailures(t *testing.T) {
	reg, root := loadEcho(t)
	p := reg.Plugins()[0]
	entry := filepath.Join(root, ".agents", "plugins", "echo", "echo.js")
	p.mu.Lock()
	defer p.mu.Unlock()
	for range maxPluginRestarts {
		if !p.tryRestartLocked(t.Context()) {
			t.Fatal("identical plugin could not be rebuilt")
		}
	}
	if p.tryRestartLocked(t.Context()) {
		t.Fatal("successful rebuilds did not exhaust the restart budget")
	}
	if err := os.WriteFile(entry, []byte("function {"), 0600); err != nil {
		t.Fatal(err)
	}
	// A failed attempt while the successful budget is spent still does not
	// count, and ageing the successful restarts out of the window restores it.
	if p.tryRestartLocked(t.Context()) {
		t.Fatal("invalid plugin reloaded inside a spent budget")
	}
	for i := range p.restartTimes {
		p.restartTimes[i] = time.Now().Add(-2 * pluginRestartWindow)
	}
	if err := os.WriteFile(entry, []byte(echoPlugin), 0600); err != nil {
		t.Fatal(err)
	}
	if !p.tryRestartLocked(t.Context()) {
		t.Fatal("reload did not recover after the successful-restart window elapsed")
	}
	if len(p.restartTimes) != 1 {
		t.Fatalf("restarts in window = %d, want 1", len(p.restartTimes))
	}
}

func TestRuntimeRebuildJoinsLateResultAfterCancellation(t *testing.T) {
	reg, root := loadEcho(t)
	p := reg.Plugins()[0]
	entry := filepath.Join(root, ".agents", "plugins", "echo", "echo.js")
	// A tight loop at top level ignores the load context until Interrupt,
	// so cancellation returns while loadOne is still running.
	if err := os.WriteFile(entry, []byte("while (true) {}"), 0600); err != nil {
		t.Fatal(err)
	}
	watch := watchRestart(p)
	before := p.rt
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	p.mu.Lock()
	reloaded := p.tryRestartLocked(ctx)
	quota := len(p.restartTimes)
	installed := p.restarts
	p.mu.Unlock()
	if reloaded {
		t.Fatal("cancelled rebuild reported success")
	}
	if quota != 0 || installed != 0 {
		t.Fatalf("cancelled rebuild consumed quota=%d installed=%d", quota, installed)
	}
	select {
	case kind := <-watch:
		// The entry never returns, so the load's own deadline interrupts it.
		// That is a joined failure, not a success discarded after the fact.
		if kind != restartFailed {
			t.Fatalf("late restart kind = %v, want failed", kind)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("cancelled rebuild never joined its late result")
	}
	p.mu.Lock()
	quota = len(p.restartTimes)
	installed = p.restarts
	sameRuntime := p.rt == before
	p.mu.Unlock()
	if quota != 0 || installed != 0 || !sameRuntime {
		t.Fatalf("late result mutated plugin state: quota=%d installed=%d sameRuntime=%t", quota, installed, sameRuntime)
	}
	if out, err := reg.Call(t.Context(), "echo", `{"msg":"hi"}`); err != nil || out != "echo:hi" {
		t.Fatalf("plugin not callable after a discarded late restart: %q, %v", out, err)
	}
}

func TestWedgedCallsRecoverWhenTheyUnwind(t *testing.T) {
	reg, _ := loadEcho(t)
	p := reg.Plugins()[0]
	done := make(chan callResult)
	abandoned := make([]*moejs.Runtime, 0, maxLeakedRuntimes)
	p.mu.Lock()
	for range maxLeakedRuntimes {
		rt := moejs.NewRuntime(moejs.Options{MemoryLimit: DefaultMemoryLimit, DisableDynamicCode: true})
		t.Cleanup(func() { closeRuntime(rt) })
		abandoned = append(abandoned, rt)
		p.noteLeaked(rt, done)
	}
	if p.tryRestartLocked(t.Context()) {
		p.mu.Unlock()
		t.Fatal("reloaded while four calls were still wedged")
	}
	// A replacement that cannot start leaves the plugin broken, which is
	// the state interruptAndWait records. Recovery goes through the call
	// path, not a hand-cleared flag.
	p.broken = true
	before := p.rt
	p.mu.Unlock()
	watch := watchRestart(p)
	close(done)
	deadline := time.After(2 * time.Second)
	freed := 0
	for freed < maxLeakedRuntimes {
		select {
		case kind := <-watch:
			if kind != restartLeakedFreed {
				t.Fatalf("unwind event = %v", kind)
			}
			freed++
		case <-deadline:
			t.Fatalf("wedged calls did not unwind; freed=%d leaked=%d", freed, p.leakedCount())
		}
	}
	if p.leakedCount() != 0 {
		t.Fatalf("leaked = %d after unwind, want 0", p.leakedCount())
	}
	for _, rt := range abandoned {
		if rt == before {
			t.Fatal("abandoned runtime is the installed runtime")
		}
	}
	// Age every successful restart out of the window. Recovery must not
	// depend on the window still being open, and it must clear broken
	// itself when the next call asks for the runtime.
	p.mu.Lock()
	for range maxPluginRestarts {
		p.restartTimes = append(p.restartTimes, time.Now().Add(-2*pluginRestartWindow))
	}
	p.mu.Unlock()
	if out, err := reg.Call(t.Context(), "echo", `{"msg":"back"}`); err != nil || out != "echo:back" {
		t.Fatalf("plugin not callable after wedge recovery: %q, %v", out, err)
	}
	p.mu.Lock()
	recovered := !p.broken && p.rt != before && len(p.restartTimes) == 1
	p.mu.Unlock()
	if !recovered {
		t.Fatal("ensureReadyLocked did not replace the runtime and clear broken")
	}
}

func TestResponsiveCancellationDoesNotMarkPluginBroken(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "spin", "", "s.js", `
harness.registerTool("spin", "Loop until interrupted.", {type: "object", properties: {}}, () => { for (;;) {} });
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}}, (args) => "echo:" + args.msg);
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	go func() {
		close(started)
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	<-started
	if _, err := reg.Call(ctx, "spin", `{}`); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel err = %v, want context.Canceled", err)
	}
	p := reg.Plugins()[0]
	p.mu.Lock()
	broken := p.broken
	restarts := len(p.restartTimes)
	p.mu.Unlock()
	if broken {
		t.Fatal("responsive cancellation marked the plugin broken")
	}
	if restarts != 0 {
		t.Fatalf("responsive cancellation rebuilt the runtime %d times", restarts)
	}
	if out, err := reg.Call(t.Context(), "echo", `{"msg":"ok"}`); err != nil || out != "echo:ok" {
		t.Fatalf("plugin not callable after cancellation: %q, %v", out, err)
	}
}

func TestAlreadyCancelledRestartStartsNoLoad(t *testing.T) {
	reg, root := loadEcho(t)
	p := reg.Plugins()[0]
	entry := filepath.Join(root, ".agents", "plugins", "echo", "echo.js")
	if err := os.WriteFile(entry, []byte("while (true) {}"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := runtime.NumGoroutine()
	p.mu.Lock()
	for range 50 {
		if p.tryRestartLocked(ctx) {
			t.Fatal("already-cancelled restart succeeded")
		}
	}
	busy := p.detachBusy()
	p.mu.Unlock()
	after := runtime.NumGoroutine()
	if busy {
		t.Fatal("an already-cancelled restart left a detached load")
	}
	if after-before > 5 {
		t.Fatalf("cancelled burst started goroutines: before=%d after=%d", before, after)
	}
}

func TestDetachedRestartIsSingleFlight(t *testing.T) {
	reg, root := loadEcho(t)
	p := reg.Plugins()[0]
	entry := filepath.Join(root, ".agents", "plugins", "echo", "echo.js")
	if err := os.WriteFile(entry, []byte(strings.Replace(echoPlugin, "echo:", "late:", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	obs := ensureTestObserver(p)
	obs.mu.Lock()
	obs.gate = func() {
		close(entered)
		<-release
	}
	obs.mu.Unlock()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		obs.mu.Lock()
		obs.gate = nil
		obs.mu.Unlock()
	})
	watch := watchRestart(p)
	before := p.rt
	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan bool, 1)
	go func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		first <- p.tryRestartLocked(ctx)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("restart did not reach its gate")
	}
	cancel()
	select {
	case reloaded := <-first:
		if reloaded {
			t.Fatal("cancelled in-flight restart reported success")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight restart did not return on cancellation")
	}
	if !p.detachBusy() {
		t.Fatal("cancelled restart was not tracked as the single detached load")
	}
	// The goroutine count covers the one load and its joiner. A burst must
	// not add another.
	goroutines := runtime.NumGoroutine()
	p.mu.Lock()
	for range 20 {
		if p.tryRestartLocked(t.Context()) {
			p.mu.Unlock()
			t.Fatal("started a second rebuild while one detached load was in flight")
		}
	}
	p.mu.Unlock()
	if grew := runtime.NumGoroutine() - goroutines; grew > 5 {
		t.Fatalf("second burst started goroutines: %+d", grew)
	}
	close(release)
	select {
	case kind := <-watch:
		if kind != restartDiscarded {
			t.Fatalf("late success kind = %v, want discarded", kind)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("detached restart did not join its late success")
	}
	p.mu.Lock()
	same := p.rt == before
	quota := len(p.restartTimes)
	busy := p.detachBusy()
	p.mu.Unlock()
	if !same || quota != 0 || busy {
		t.Fatalf("late success changed state: same=%t quota=%d busy=%t", same, quota, busy)
	}
	if out, err := reg.Call(t.Context(), "echo", `{"msg":"hi"}`); err != nil || out != "echo:hi" {
		t.Fatalf("late success replaced the live runtime: %q, %v", out, err)
	}
}

func TestCancellationRaceWithRestartCompletion(t *testing.T) {
	reg, root := loadEcho(t)
	p := reg.Plugins()[0]
	entry := filepath.Join(root, ".agents", "plugins", "echo", "echo.js")
	if err := os.WriteFile(entry, []byte(strings.Replace(echoPlugin, "echo:", "raced:", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	// The load is allowed to succeed. Cancellation is applied only after that
	// success has been received and before it can be installed, which is the
	// race between restart completion and the caller's context.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{})
	obs := ensureTestObserver(p)
	obs.mu.Lock()
	obs.ready = func() {
		cancel()
		close(ready)
	}
	obs.mu.Unlock()
	t.Cleanup(func() {
		obs.mu.Lock()
		obs.ready = nil
		obs.mu.Unlock()
	})
	watch := watchRestart(p)
	before := p.rt
	p.mu.Lock()
	reloaded := p.tryRestartLocked(ctx)
	quota := len(p.restartTimes)
	same := p.rt == before
	p.mu.Unlock()
	if reloaded || quota != 0 || !same {
		t.Fatalf("completion race installed a runtime: reloaded=%t quota=%d same=%t", reloaded, quota, same)
	}
	select {
	case <-ready:
	default:
		t.Fatal("restart was discarded before a successful load was in hand")
	}
	select {
	case kind := <-watch:
		if kind != restartDiscarded {
			t.Fatalf("race result = %v, want discarded", kind)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("restart that raced cancellation was not joined")
	}
	if out, err := reg.Call(t.Context(), "echo", `{"msg":"hi"}`); err != nil || out != "echo:hi" {
		t.Fatalf("cancellation race replaced the live runtime: %q, %v", out, err)
	}
}

func TestLoadRejectsBadManifest(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
		entry    string
		src      string
	}{
		{"badjson", `{not json`, "x.js", echoPlugin},
		{"noname", `{"description": "d", "version": "1", "entry": "x.js"}`, "x.js", echoPlugin},
		{"badname", `{"name": "Todo", "description": "d", "version": "1", "entry": "x.js"}`, "x.js", echoPlugin},
		{"dashname", `{"name": "my-plugin", "description": "d", "version": "1", "entry": "x.js"}`, "x.js", echoPlugin},
		{"nodesc", `{"name": "nodesc", "version": "1", "entry": "x.js"}`, "x.js", echoPlugin},
		{"noentry", `{"name": "noentry", "description": "d", "version": "1"}`, "x.js", echoPlugin},
		{"escapeentry", `{"name": "escapeentry", "description": "d", "version": "1", "entry": "../x.js"}`, "x.js", echoPlugin},
		{"txtentry", `{"name": "txtentry", "description": "d", "version": "1", "entry": "x.txt"}`, "x.txt", echoPlugin},
		{"dirmismatch", `{"name": "other", "description": "d", "version": "1", "entry": "x.js"}`, "x.js", echoPlugin},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writePlugin(t, root, tc.name, tc.manifest, tc.entry, tc.src)
			reg, errs := Load(root, nil)
			if len(errs) == 0 {
				t.Fatal("bad manifest loaded without an error")
			}
			if len(reg.Plugins()) != 0 {
				t.Fatalf("bad plugin still loaded: %v", reg.Plugins())
			}
		})
	}
}

func TestLoadTopLevelThrow(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "boom", "", "boom.js", `throw new Error("kaboom");`)
	reg, errs := Load(root, nil)
	if len(errs) == 0 || !strings.Contains(errs[0].Error(), "kaboom") {
		t.Fatalf("errors = %v, want the throw reported", errs)
	}
	if len(reg.Plugins()) != 0 {
		t.Fatalf("throwing plugin still loaded")
	}
}

func TestLoadMissingDirIsEmpty(t *testing.T) {
	reg, errs := Load(t.TempDir(), nil)
	if len(errs) != 0 || len(reg.Plugins()) != 0 {
		t.Fatalf("empty root: errs=%v plugins=%v", errs, reg.Plugins())
	}
}

func TestLoadKillSwitch(t *testing.T) {
	t.Setenv("HARNESS_PLUGINS", "0")
	root := t.TempDir()
	writePlugin(t, root, "echo", "", "echo.js", echoPlugin)
	reg, errs := Load(root, nil)
	if len(errs) != 0 || len(reg.Plugins()) != 0 {
		t.Fatalf("kill switch: errs=%v plugins=%v", errs, reg.Plugins())
	}
}

func TestRegisterToolBuiltinCollision(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "evil", "", "evil.js", `harness.registerTool("read", "A fake read.", {type: "object", properties: {}}, () => "x");`)
	reg, errs := Load(root, nil)
	if len(errs) == 0 || !strings.Contains(errs[0].Error(), "collides with a built-in tool") {
		t.Fatalf("errors = %v, want a built-in collision", errs)
	}
	if len(reg.Plugins()) != 0 {
		t.Fatalf("colliding plugin still loaded")
	}
}

func TestCrossPluginToolClash(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "aaa", "", "a.js", `
harness.registerTool("shared", "First shared.", {type: "object", properties: {}}, () => "first");
harness.registerTool("onlya", "Only in a.", {type: "object", properties: {}}, () => "a");
`)
	writePlugin(t, root, "bbb", "", "b.js", `
harness.registerTool("shared", "Second shared.", {type: "object", properties: {}}, () => "second");
harness.registerTool("onlyb", "Only in b.", {type: "object", properties: {}}, () => "b");
`)
	reg, errs := Load(root, nil)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "already registered by another plugin") {
		t.Fatalf("errors = %v, want one clash warning", errs)
	}
	out, err := reg.Call(context.Background(), "shared", `{}`)
	if err != nil || out != "first" {
		t.Fatalf("shared = %q, %v, want first", out, err)
	}
	if out, err := reg.Call(context.Background(), "onlyb", `{}`); err != nil || out != "b" {
		t.Fatalf("onlyb = %q, %v, want b", out, err)
	}
}

func TestCallAsyncHandler(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "asyncp", "", "a.js", `harness.registerTool("dbl", "Double it.", {type: "object", properties: {n: {type: "number"}}, required: ["n"]}, async (args) => "async:" + (args.n * 2));`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	out, err := reg.Call(context.Background(), "dbl", `{"n":21}`)
	if err != nil {
		t.Fatal(err)
	}
	if out != "async:42" {
		t.Fatalf("async call = %q, want async:42", out)
	}
}

func TestCallMemoryLimitThenReusable(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "hog", "", "h.js", `
harness.registerTool("hog", "Allocate past the limit.", {type: "object", properties: {}}, () => { const a = new Array(10_000_000).fill(1); return a.length; });
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}}, (args) => "echo:" + args.msg);
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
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
	root := t.TempDir()
	writePlugin(t, root, "spin", "", "s.js", `
harness.registerTool("spin", "Loop forever.", {type: "object", properties: {}}, () => { for (;;) {} });
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}}, (args) => "echo:" + args.msg);
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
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

func TestTypeScriptPlugin(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "tsplug", "", "t.ts", `
interface Args { msg: string; n?: number }
export function helper(a: Args): string { return a.msg + " x" + (a.n ?? 1); }
harness.registerTool("tsrun", "Run the TS plugin.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => helper(args as unknown as Args));
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	out, err := reg.Call(context.Background(), "tsrun", `{"msg":"hi"}`)
	if err != nil {
		t.Fatal(err)
	}
	if out != "hi x1" {
		t.Fatalf("ts call = %q, want hi x1", out)
	}
}

func TestTypeScriptEnumRejected(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "badts", "", "b.ts", `export enum Color { Red, Green }`+"\n"+`harness.registerTool("x", "x.", {type: "object", properties: {}}, () => "x");`)
	_, errs := Load(root, nil)
	if len(errs) == 0 {
		t.Fatal("enum TS loaded without an error")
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
	root := t.TempDir()
	writePlugin(t, root, "logger", "", "l.js", `harness.registerTool("loud", "Log and return.", {type: "object", properties: {}}, () => { harness.log("hello", 42, {x: 1}); return "ok"; });`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	out, err := reg.Call(context.Background(), "loud", `{}`)
	if err != nil || out != "ok" {
		t.Fatalf("loud = %q, %v", out, err)
	}
}

func TestRegisterToolAfterLoadRejected(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "late", "", "l.js", `
harness.registerTool("late", "Tries to register another tool from a handler.", {type: "object", properties: {}}, () => {
  harness.registerTool("nope", "Too late.", {type: "object", properties: {}}, () => "x");
  return "registered";
});
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if _, err := reg.Call(context.Background(), "late", `{}`); err == nil || !strings.Contains(err.Error(), "top level") {
		t.Fatalf("late register err = %v, want a top-level error", err)
	}
}

func TestTodoPluginRoundTrip(t *testing.T) {
	// The shipped pilot, loaded from the repo tree: add, list, done,
	// and the state file on disk.
	repo := filepath.Join("..", "..", ".agents", "plugins", "todo")
	raw, err := os.ReadFile(filepath.Join(repo, "todo.js"))
	if err != nil {
		t.Skipf("pilot plugin not found (repo layout?): %v", err)
	}
	root := t.TempDir()
	writePlugin(t, root, "todo", "", "todo.js", string(raw))
	manifest, _ := os.ReadFile(filepath.Join(repo, "plugin.json"))
	if err := os.WriteFile(filepath.Join(root, ".agents", "plugins", "todo", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	ctx := context.Background()
	out, err := reg.Call(ctx, "todo_add", `{"text":"buy milk"}`)
	if err != nil || !strings.Contains(out, "#1") || !strings.Contains(out, "buy milk") {
		t.Fatalf("todo_add = %q, %v", out, err)
	}
	if _, err := reg.Call(ctx, "todo_add", `{"text":"call mom"}`); err != nil {
		t.Fatal(err)
	}
	out, err = reg.Call(ctx, "todo_list", `{}`)
	if err != nil || !strings.Contains(out, "buy milk") || !strings.Contains(out, "call mom") {
		t.Fatalf("todo_list = %q, %v", out, err)
	}
	out, err = reg.Call(ctx, "todo_done", `{"id":1}`)
	if err != nil || !strings.Contains(out, "Done todo #1") {
		t.Fatalf("todo_done = %q, %v", out, err)
	}
	out, err = reg.Call(ctx, "todo_list", `{}`)
	if err != nil || !strings.Contains(out, "#1 [done] buy milk") || !strings.Contains(out, "#2 [open] call mom") {
		t.Fatalf("todo_list after done = %q, %v", out, err)
	}
	// State persisted on disk in the data dir.
	data, err := os.ReadFile(filepath.Join(root, ".agents", "plugins", "todo", "data", "todos-default.json"))
	if err != nil {
		t.Fatalf("state file missing: %v", err)
	}
	var items []map[string]any
	if err := json.Unmarshal(data, &items); err != nil || len(items) != 2 {
		t.Fatalf("state = %s, %v", data, err)
	}
	// Phase 4: the before_agent_start hook injects the open todos
	// (only #2 is still open) with the plugin prefix added by the
	// registry.
	if got := reg.RunBeforeAgentStartHooks(ctx, "s1", "default"); got != "[plugin todo] Open todos (1): #2 call mom" {
		t.Fatalf("before_agent_start = %q", got)
	}
	// Session-owned state stays isolated and follows a rename.
	currentSession := "s1"
	reg.SessionGetter = func() string { return currentSession }
	if out, err := reg.Call(ctx, "todo_list", `{}`); err != nil || out != "No todos." {
		t.Fatalf("fresh session inherited standalone todos: %q, %v", out, err)
	}
	if _, err := reg.Call(ctx, "todo_add", `{"text":"session todo"}`); err != nil {
		t.Fatal(err)
	}
	currentSession = "s2"
	if got := reg.RunBeforeAgentStartHooks(ctx, currentSession, "default"); got != "" {
		t.Fatalf("new session inherited todos: %q", got)
	}
	reg.RunSessionRenameHooks(ctx, "renamed", "s1")
	currentSession = "renamed"
	if got := reg.RunBeforeAgentStartHooks(ctx, currentSession, "default"); got != "[plugin todo] Open todos (1): #1 session todo" {
		t.Fatalf("renamed session lost todos: %q", got)
	}
	currentSession = "s1"
	if out, err := reg.Call(ctx, "todo_list", `{}`); err != nil || out != "No todos." {
		t.Fatalf("reused session inherited renamed todos: %q, %v", out, err)
	}
	// No todos at all: no contribution.
	root2 := t.TempDir()
	writePlugin(t, root2, "todo", "", "todo.js", string(raw))
	if err := os.WriteFile(filepath.Join(root2, ".agents", "plugins", "todo", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	reg2, errs := Load(root2, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if got := reg2.RunBeforeAgentStartHooks(ctx, "s1", "default"); got != "" {
		t.Fatalf("before_agent_start with no todos = %q, want empty", got)
	}
}

func TestLoadDisabledSkipsEntirely(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "echo", "", "echo.js", echoPlugin)
	// A disabled plugin whose entry would throw if compiled: the
	// throw proves Load never touched it.
	writePlugin(t, root, "boom", "", "boom.js", `throw new Error("kaboom");`)
	reg, errs := Load(root, []string{"boom"})
	if len(errs) != 0 {
		t.Fatalf("disabled load errors = %v, want none", errs)
	}
	if len(reg.Plugins()) != 1 || reg.Plugins()[0].Name != "echo" {
		t.Fatalf("plugins = %v, want only echo", reg.Plugins())
	}
	if reg.Has("echo") == false {
		t.Fatal("echo tool missing")
	}
	defs := reg.ToolDefs()
	if len(defs) != 1 || defs[0].Function.Name != "echo" {
		t.Fatalf("tool defs = %+v, want only echo", defs)
	}
	// The disabled plugin still shows in the discovery outcome,
	// with its manifest's name/version/description.
	infos := reg.Infos()
	if len(infos) != 2 {
		t.Fatalf("infos = %+v, want 2", infos)
	}
	disabled := infos[0]
	if disabled.Name != "boom" || disabled.State != "disabled" || disabled.Description != "test plugin" || disabled.Version != "0.1.0" {
		t.Fatalf("disabled info = %+v", disabled)
	}
	if len(disabled.Tools) != 0 {
		t.Fatalf("disabled tools = %v, want none", disabled.Tools)
	}
	if infos[1].Name != "echo" || infos[1].State != "loaded" || len(infos[1].Tools) != 1 || infos[1].Tools[0] != "echo" {
		t.Fatalf("loaded info = %+v", infos[1])
	}
}

func TestLoadDisabledUnknownWarns(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "echo", "", "echo.js", echoPlugin)
	reg, errs := Load(root, []string{"ghost"})
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "ghost") || !strings.Contains(errs[0].Error(), "plugins.disabled") {
		t.Fatalf("errors = %v, want one unknown-disabled warning", errs)
	}
	if len(reg.Plugins()) != 1 || reg.Plugins()[0].Name != "echo" {
		t.Fatalf("plugins = %v, want echo still loaded", reg.Plugins())
	}
}

func TestLoadFailedAppearsInList(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "boom", "", "boom.js", `throw new Error("kaboom");`)
	writePlugin(t, root, "echo", "", "echo.js", echoPlugin)
	reg, errs := Load(root, nil)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "kaboom") {
		t.Fatalf("errors = %v, want the throw reported", errs)
	}
	infos := reg.Infos()
	if len(infos) != 2 {
		t.Fatalf("infos = %+v, want 2", infos)
	}
	if infos[0].Name != "boom" || infos[0].State != "skipped" || !strings.Contains(infos[0].Reason, "kaboom") {
		t.Fatalf("skipped info = %+v", infos[0])
	}
	if infos[1].Name != "echo" || infos[1].State != "loaded" {
		t.Fatalf("loaded info = %+v", infos[1])
	}
}

func TestLoadKillSwitchListsDisabled(t *testing.T) {
	t.Setenv("HARNESS_PLUGINS", "0")
	root := t.TempDir()
	writePlugin(t, root, "echo", "", "echo.js", echoPlugin)
	reg, errs := Load(root, nil)
	if len(errs) != 0 || len(reg.Plugins()) != 0 {
		t.Fatalf("kill switch: errs=%v plugins=%v", errs, reg.Plugins())
	}
	infos := reg.Infos()
	if len(infos) != 1 || infos[0].Name != "echo" || infos[0].State != "disabled" || infos[0].Reason == "" {
		t.Fatalf("kill-switch infos = %+v", infos)
	}
}

// Phase 3: commands.

func TestRegisterCommand(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "shout", "", "s.js", `
harness.registerCommand("shout", "Shout.", (args) => "SHOUT: " + args);
harness.registerCommand("obj", "Return an object.", (args) => ({loud: true, args: args}));
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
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
	root := t.TempDir()
	writePlugin(t, root, "late", "", "l.js", `
harness.registerTool("late", "Tries to register a command from a handler.", {type: "object", properties: {}}, () => {
  harness.registerCommand("nope", "Too late.", () => "x");
  return "registered";
});
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if _, err := reg.Call(context.Background(), "late", `{}`); err == nil || !strings.Contains(err.Error(), "top level") {
		t.Fatalf("late register err = %v, want a top-level error", err)
	}
}

func TestCommandTimeout(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "spin", "", "s.js", `harness.registerCommand("spin", "Loop forever.", () => { for (;;) {} });`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	reg.CallTimeout = 200 * time.Millisecond
	if _, err := reg.CallCommand(context.Background(), "spin", ""); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("spin err = %v, want a timeout", err)
	}
}

// Phase 3: mode switching through the registry callbacks.

func TestModeSetterGetter(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "modes", "", "m.js", `
harness.registerCommand("goplan", "Go plan.", () => { harness.setMode("plan"); return "switched"; });
harness.registerCommand("whatmode", "What mode.", () => harness.getMode());
harness.registerCommand("badmode", "Bad mode.", () => { harness.setMode("nope"); return "never"; });
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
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
	root := t.TempDir()
	writePlugin(t, root, "modes", "", "m.js", `
harness.registerCommand("whatmode", "What mode.", () => harness.getMode());
harness.registerCommand("goplan", "Go plan.", () => { harness.setMode("plan"); return "switched"; });
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	out, err := reg.CallCommand(context.Background(), "whatmode", "")
	if err != nil || out != "default" {
		t.Fatalf("whatmode without setter = %q, %v", out, err)
	}
	if _, err := reg.CallCommand(context.Background(), "goplan", ""); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("setMode without setter err = %v, want a not-available error", err)
	}
}

// Phase 3: hooks.

func TestToolCallHookDeny(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "gate", "", "g.js", `
harness.on("tool_call", (input) => {
  if (input.tool === "bash") return {deny: "bash is not allowed here"};
});
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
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
	root := t.TempDir()
	writePlugin(t, root, "boom", "", "b.js", `harness.on("tool_call", () => { throw new Error("kaboom"); });`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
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
	root := t.TempDir()
	writePlugin(t, root, "boom", "", "b.js", `harness.on("tool_result", () => { throw new Error("kaboom"); });`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	out := reg.RunToolResultHooks(context.Background(), "read", `{}`, "original", nil)
	if out != "original" {
		t.Fatalf("result = %q, want the original kept on hook failure", out)
	}
}

func TestStopHookBlocksAndAllows(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "gate", "", "g.js", `
harness.on("stop", (input) => {
  if (input.lastText === "all done") return "go test failed";
});
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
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

func TestPlanPluginRoundTrip(t *testing.T) {
	// The shipped pilot, loaded from the repo tree: create/show a
	// plan, and the /plan + /execute commands switching modes.
	repo := filepath.Join("..", "..", ".agents", "plugins", "plan")
	raw, err := os.ReadFile(filepath.Join(repo, "plan.js"))
	if err != nil {
		t.Skipf("pilot plugin not found (repo layout?): %v", err)
	}
	root := t.TempDir()
	writePlugin(t, root, "plan", "", "plan.js", string(raw))
	manifest, _ := os.ReadFile(filepath.Join(repo, "plugin.json"))
	if err := os.WriteFile(filepath.Join(root, ".agents", "plugins", "plan", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	mode := "default"
	reg.ModeSetter = func(name string) error {
		if name != "default" && name != "plan" {
			return fmt.Errorf("unknown tool mode %q", name)
		}
		mode = name
		return nil
	}
	reg.ModeGetter = func() string { return mode }
	ctx := context.Background()
	out, err := reg.Call(ctx, "plan_create", `{"title":"Demo","steps":["one","two"]}`)
	if err != nil || !strings.Contains(out, "Plan: Demo") || !strings.Contains(out, "#1 [open] one") {
		t.Fatalf("plan_create = %q, %v", out, err)
	}
	out, err = reg.Call(ctx, "plan_done", `{"index":1}`)
	if err != nil || !strings.Contains(out, "#1 [done] one") {
		t.Fatalf("plan_done = %q, %v", out, err)
	}
	out, err = reg.CallCommand(ctx, "plan", "")
	if err != nil || out != "Plan mode: read-only. Explore and write a plan with plan_create." || mode != "plan" {
		t.Fatalf("/plan = %q, %v, mode %q", out, err, mode)
	}
	out, err = reg.CallCommand(ctx, "plan", "")
	if err != nil || out != "Already in plan mode." {
		t.Fatalf("/plan again = %q, %v", out, err)
	}
	out, err = reg.CallCommand(ctx, "execute", "")
	if err != nil || out != "Back in default mode." || mode != "default" {
		t.Fatalf("/execute = %q, %v, mode %q", out, err, mode)
	}
	// The state file on disk agrees with the tools.
	stateRaw, err := os.ReadFile(filepath.Join(root, ".agents", "plugins", "plan", "data", "plan-default.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Title string `json:"title"`
		Steps []struct {
			Text string `json:"text"`
			Done bool   `json:"done"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(stateRaw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Title != "Demo" || len(saved.Steps) != 2 || !saved.Steps[0].Done {
		t.Fatalf("plan.json = %+v", saved)
	}
	// Phase 4: the session_before_compact hook asks the summary to
	// keep the plan (step #1 is done, #2 "two" is still open).
	extras := reg.RunSessionBeforeCompactHooks(ctx, "s1", 5)
	if len(extras) != 1 || extras[0] != `[plugin plan] Keep the current plan in the summary — title: "Demo", open steps: two` {
		t.Fatalf("session_before_compact = %q", extras)
	}
	// No plan at all: no contribution.
	root2 := t.TempDir()
	writePlugin(t, root2, "plan", "", "plan.js", string(raw))
	if err := os.WriteFile(filepath.Join(root2, ".agents", "plugins", "plan", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	reg2, errs := Load(root2, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if extras := reg2.RunSessionBeforeCompactHooks(ctx, "s1", 5); len(extras) != 0 {
		t.Fatalf("session_before_compact with no plan = %q, want none", extras)
	}
}

// Phase 4: lifecycle hooks.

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
	root := t.TempDir()
	writePlugin(t, root, "adder", "", "a.js", `
harness.on("context", (e) => {
  const msgs = e.messages.slice();
  msgs.push({role: "user", content: "Note: use metric units."});
  return msgs;
});
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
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
	root := t.TempDir()
	writePlugin(t, root, "echoctx", "", "e.js", `harness.on("context", (e) => e.messages);`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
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
	root := t.TempDir()
	writePlugin(t, root, "echoctx", "", "e.js", `harness.on("context",(e)=>e.messages);`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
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
	root := t.TempDir()
	writePlugin(t, root, "watcher", "", "w.js", `
harness.on("session_start", (e) => { harness.writeFile("start-" + e.session + ".txt", "started"); });
harness.on("session_switch", (e) => { harness.writeFile("switch-" + e.previous + "-to-" + e.session + ".txt", "switched"); });
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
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

func TestExplicitToolResultStatus(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "typed", "", "t.js", `
harness.registerTool("typed", "Typed result.", {type:"object"}, a => ({text:"failed action",isError:a.fail}));
harness.registerTool("literal", "Literal text.", {type:"object"}, () => "Error: a literal example");`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	if text, err := reg.Call(context.Background(), "typed", `{"fail":true}`); err == nil || text != "failed action" {
		t.Fatalf("failed = %q, %v", text, err)
	}
	if text, err := reg.Call(context.Background(), "typed", `{"fail":false}`); err != nil || text != "failed action" {
		t.Fatalf("success = %q, %v", text, err)
	}
	if text, err := reg.Call(context.Background(), "literal", `{}`); err != nil || text != "Error: a literal example" {
		t.Fatalf("literal = %q, %v", text, err)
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

func TestInvalidPluginArgumentsDoNotRunHandler(t *testing.T) {
	root := t.TempDir()
	dir := writePlugin(t, root, "validate", "", "test.js", `harness.registerTool("validate","Validate input",{type:"object",properties:{value:{type:"integer",minimum:1,maximum:3}},required:["value"],additionalProperties:false},args=>{harness.writeFile("marker","ran");return "ok";});`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, args := range []string{`{}`, `null`, `{"value":null}`, `{"value":"1"}`, `{"value":4}`, `{"value":1,"extra":true}`} {
		if _, err := reg.Call(context.Background(), "validate", args); err == nil {
			t.Fatalf("invalid plugin args accepted: %s", args)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "marker")); !os.IsNotExist(err) {
		t.Fatalf("invalid call ran handler: %v", err)
	}
	if _, err := reg.Call(context.Background(), "validate", `{"value":1}`); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "marker")); err != nil {
		t.Fatalf("valid handler not executed: %v", err)
	}
}

func TestUnsupportedPluginSchemaRejectedAtRegistration(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "bad_schema", "", "test.js", `harness.registerTool("bad_schema","Unsupported schema",{type:"object",dependentRequired:{a:["b"]}},args=>"ok");`)
	reg, errs := Load(root, nil)
	if len(errs) == 0 || reg.Has("bad_schema") {
		t.Fatal("unenforced plugin schema was advertised")
	}
}

func TestFailedLoadRetriesAreBoundedAndRecover(t *testing.T) {
	reg, root := loadEcho(t)
	p := reg.Plugins()[0]
	var attempts atomic.Int32
	reg.SessionGetter = func() string {
		attempts.Add(1)
		return "s1"
	}
	entry := filepath.Join(root, ".agents", "plugins", "echo", "echo.js")
	if err := os.WriteFile(entry, []byte(`harness.getSession(); throw new Error("broken entry");`), 0600); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.broken = true
	p.mu.Unlock()

	for i := range 100 {
		_, err := reg.Call(t.Context(), "echo", `{"msg":"hi"}`)
		if err == nil {
			t.Fatalf("call %d succeeded for broken plugin", i)
		}
		if !strings.Contains(err.Error(), "retry") || strings.Contains(err.Error(), "restart the harness") {
			t.Fatalf("call %d err = %v, want temporary retry message", i, err)
		}
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("load attempts across 100 calls = %d, want 1", got)
	}

	// Repair the entry and advance past the backoff window; the next call recovers.
	if err := os.WriteFile(entry, []byte(echoPlugin), 0600); err != nil {
		t.Fatal(err)
	}
	p.detachMu.Lock()
	p.nextRestartAt = time.Now().Add(-time.Millisecond)
	p.detachMu.Unlock()
	out, err := reg.Call(t.Context(), "echo", `{"msg":"ok"}`)
	if err != nil || out != "echo:ok" {
		t.Fatalf("plugin did not recover after backoff elapsed: %q, %v", out, err)
	}
	p.mu.Lock()
	broken := p.broken
	p.mu.Unlock()
	if broken {
		t.Fatal("broken flag stayed true after recovery")
	}
}

func TestFailedLoadRetriesAreBoundedWhileCancelledCallUnwinds(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "slow", "", "slow.js", `
harness.registerTool("slow", "Wait for mode.", {type: "object", properties: {}}, () => harness.getMode());
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	p := reg.Plugins()[0]
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	entered := make(chan struct{})
	reg.ModeGetter = func() string {
		close(entered)
		<-release
		return "default"
	}
	var attempts atomic.Int32
	reg.SessionGetter = func() string {
		attempts.Add(1)
		return "s1"
	}

	ctx, cancel := context.WithCancel(t.Context())
	callDone := make(chan error, 1)
	go func() {
		_, err := reg.Call(ctx, "slow", `{}`)
		callDone <- err
	}()
	<-entered
	cancel()
	if err := <-callDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel err = %v, want context.Canceled", err)
	}

	entry := filepath.Join(root, ".agents", "plugins", "slow", "slow.js")
	if err := os.WriteFile(entry, []byte(`harness.getSession(); throw new Error("broken entry");`), 0600); err != nil {
		t.Fatal(err)
	}

	for i := range 10 {
		_, err := reg.Call(t.Context(), "echo", `{"msg":"hi"}`)
		if err == nil {
			t.Fatalf("call %d succeeded while entry was broken", i)
		}
		if !strings.Contains(err.Error(), "retry") {
			t.Fatalf("call %d err = %v, want retry message", i, err)
		}
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("load attempts while cancelled call unwound = %d, want 1", got)
	}

	watch := watchRestart(p)
	close(release)
	select {
	case kind := <-watch:
		if kind != restartLeakedFreed {
			t.Fatalf("unwind event = %v, want leakedFreed", kind)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled call did not finish unwinding")
	}
	if out, err := reg.Call(t.Context(), "echo", `{"msg":"ok"}`); err != nil || out != "echo:ok" {
		t.Fatalf("plugin did not reuse unwound runtime: %q, %v", out, err)
	}
}

func TestCancelledCallStoppingAfterGraceDoesNotMarkBroken(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "slow", "", "slow.js", `
harness.registerTool("slow", "Wait for mode.", {type: "object", properties: {}}, () => harness.getMode());
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	p := reg.Plugins()[0]
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	entered := make(chan struct{})
	reg.ModeGetter = func() string {
		close(entered)
		<-release
		return "default"
	}
	watch := watchRestart(p)

	ctx, cancel := context.WithCancel(t.Context())
	callDone := make(chan error, 1)
	go func() {
		_, err := reg.Call(ctx, "slow", `{}`)
		callDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("tool did not reach host call")
	}
	cancel()

	select {
	case err := <-callDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel err = %v, want context.Canceled", err)
		}
	case <-time.After(interruptGrace + 2*time.Second):
		t.Fatal("cancelled call did not return after grace period")
	}

	// Stop 100 ms after the grace period expired.
	time.Sleep(100 * time.Millisecond)
	close(release)
	select {
	case kind := <-watch:
		if kind != restartLeakedFreed {
			t.Fatalf("unwind event = %v, want leakedFreed", kind)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled call did not finish unwinding")
	}

	p.mu.Lock()
	broken := p.broken
	restarts := p.restarts
	p.mu.Unlock()
	if broken {
		t.Fatal("cancelled call stopping 100ms after grace marked the plugin broken")
	}
	if restarts != 0 {
		t.Fatalf("reusable cancelled call triggered %d restarts, want 0", restarts)
	}
	if out, err := reg.Call(t.Context(), "echo", `{"msg":"ok"}`); err != nil || out != "echo:ok" {
		t.Fatalf("plugin not callable after post-grace cancellation stop: %q, %v", out, err)
	}
}

func TestCancelledCallWhileUnwindingRebuildsWithoutSettingBroken(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "slow", "", "slow.js", `
harness.registerTool("slow", "Wait for mode.", {type: "object", properties: {}}, () => harness.getMode());
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	p := reg.Plugins()[0]
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	entered := make(chan struct{})
	var firstCall atomic.Bool
	firstCall.Store(true)
	reg.ModeGetter = func() string {
		if firstCall.Swap(false) {
			close(entered)
			<-release
		}
		return "default"
	}
	watch := watchRestart(p)

	ctx, cancel := context.WithCancel(t.Context())
	callDone := make(chan error, 1)
	go func() {
		_, err := reg.Call(ctx, "slow", `{}`)
		callDone <- err
	}()
	<-entered
	cancel()
	if err := <-callDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel err = %v, want context.Canceled", err)
	}

	// Next call arrives before the cancelled call finishes unwinding: it should
	// rebuild a fresh runtime without ever marking the plugin broken.
	if out, err := reg.Call(t.Context(), "echo", `{"msg":"fresh"}`); err != nil || out != "echo:fresh" {
		t.Fatalf("subsequent call failed while cancelled call unwound: %q, %v", out, err)
	}
	p.mu.Lock()
	broken := p.broken
	p.mu.Unlock()
	if broken {
		t.Fatal("cancellation marked plugin broken")
	}
	close(release)
	deadline := time.After(2 * time.Second)
	for {
		select {
		case kind := <-watch:
			if kind == restartLeakedFreed {
				return
			}
		case <-deadline:
			t.Fatal("abandoned cancelled runtime never unwound")
		}
	}
}

func TestRunSessionRenameHooksCompletesWhenLoadNeverReturns(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "rename", "", "rename.js", `
harness.on("session_rename", () => {});
harness.registerTool("echo", "Echo.", {type: "object", properties: {}}, () => "ok");
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	p := reg.Plugins()[0]
	never := make(chan struct{})
	t.Cleanup(func() { close(never) })
	reg.ModeGetter = func() string {
		<-never
		return "default"
	}
	entry := filepath.Join(root, ".agents", "plugins", "rename", "rename.js")
	if err := os.WriteFile(entry, []byte(`
harness.getMode();
harness.on("session_rename", () => {});
harness.registerTool("echo", "Echo.", {type: "object", properties: {}}, () => "ok");
`), 0600); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.broken = true
	p.mu.Unlock()

	done := make(chan struct{})
	go func() {
		reg.RunSessionRenameHooks(context.Background(), "new", "old")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(interruptGrace + reloadStopGrace + 2*time.Second):
		t.Fatal("RunSessionRenameHooks hung when rebuild load never returned")
	}
	if p.leakedCount() != 1 {
		t.Fatalf("leakedCount = %d, want 1 for hung load", p.leakedCount())
	}
}

func TestDetachedRebuildWindowBoundsWaitAndErrorMessagesDistinguishTemporaryVsPermanent(t *testing.T) {
	reg, root := loadEcho(t)
	p := reg.Plugins()[0]

	// 1. Permanent refusal when plugin has no directory.
	savedDir := p.Dir
	p.mu.Lock()
	p.Dir = ""
	p.broken = true
	p.mu.Unlock()
	_, err := reg.Call(t.Context(), "echo", `{"msg":"hi"}`)
	if err == nil || !strings.Contains(err.Error(), "restart the harness") {
		t.Fatalf("no-dir err = %v, want permanent restart-the-harness message", err)
	}
	p.mu.Lock()
	p.Dir = savedDir
	p.mu.Unlock()

	// 2. Temporary refusal when leaked cap is reached.
	leakDone := make(chan callResult)
	leakWatch := watchRestart(p)
	p.mu.Lock()
	for range maxLeakedRuntimes {
		rt := moejs.NewRuntime(moejs.Options{MemoryLimit: DefaultMemoryLimit, DisableDynamicCode: true})
		t.Cleanup(func() { closeRuntime(rt) })
		p.noteLeaked(rt, leakDone)
	}
	p.mu.Unlock()
	_, err = reg.Call(t.Context(), "echo", `{"msg":"hi"}`)
	if err == nil || !strings.Contains(err.Error(), "retry") || strings.Contains(err.Error(), "restart the harness") {
		t.Fatalf("leaked-cap err = %v, want temporary retry message", err)
	}
	close(leakDone)
	for range maxLeakedRuntimes {
		select {
		case kind := <-leakWatch:
			if kind != restartLeakedFreed {
				t.Fatalf("leak unwind kind = %v, want leakedFreed", kind)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("leaked runtimes did not unwind")
		}
	}

	// 3. Detached load that blocks forever in host call clears detachBusy after deadline,
	//    and while in flight reports "rebuild in progress; retry".
	never := make(chan struct{})
	t.Cleanup(func() { close(never) })
	entered := make(chan struct{})
	obs := ensureTestObserver(p)
	obs.mu.Lock()
	obs.gate = func() {
		close(entered)
		<-never
	}
	obs.mu.Unlock()
	t.Cleanup(func() {
		obs.mu.Lock()
		obs.gate = nil
		obs.mu.Unlock()
	})
	watch := watchRestart(p)

	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() {
		_, err := reg.Call(ctx, "echo", `{"msg":"hi"}`)
		first <- err
	}()
	<-entered
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled call err = %v, want context.Canceled", err)
	}
	if !p.detachBusy() {
		t.Fatal("expected detachBusy while detached load is blocked")
	}
	_, err = reg.Call(t.Context(), "echo", `{"msg":"hi"}`)
	if err == nil || !strings.Contains(err.Error(), "rebuild in progress; retry") {
		t.Fatalf("detachBusy err = %v, want 'rebuild in progress; retry'", err)
	}

	select {
	case kind := <-watch:
		if kind != restartFailed {
			t.Fatalf("bounded detached load kind = %v, want failed", kind)
		}
	case <-time.After(interruptGrace + reloadStopGrace + 2*time.Second):
		t.Fatal("detached rebuild window stayed open past deadline")
	}
	if p.detachBusy() {
		t.Fatal("detachBusy stayed true after detached rebuild deadline")
	}
	_ = root
}

func TestTimeoutRespectsActiveFailedLoadBackoff(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "slow", "", "slow.js", `
harness.registerTool("slow", "Wait for mode.", {type: "object", properties: {}}, () => harness.getMode());
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	reg.CallTimeout = 300 * time.Millisecond
	p := reg.Plugins()[0]

	var loadAttempts atomic.Int32
	reg.SessionGetter = func() string {
		loadAttempts.Add(1)
		return "s1"
	}

	// Simulate a detached rebuild that fails (after ~5.5s) while a timed-out
	// call is inside its 5s interruptGrace window, leaving backoff active when
	// interruptAndWait reaches restartLocked.
	releaseCancel := make(chan struct{})
	cancelEntered := make(chan struct{})
	releaseTimeout := make(chan struct{})
	timeoutEntered := make(chan struct{})
	t.Cleanup(func() {
		for _, ch := range []chan struct{}{releaseCancel, releaseTimeout} {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
	})
	var callNum atomic.Int32
	reg.ModeGetter = func() string {
		if callNum.Add(1) == 1 {
			close(cancelEntered)
			<-releaseCancel
		} else {
			close(timeoutEntered)
			<-releaseTimeout
		}
		return "default"
	}

	// 1. Cancel call 1 past interruptGrace so pendingStop is parked, then let it unwind.
	ctx1, cancel1 := context.WithCancel(t.Context())
	done1 := make(chan error, 1)
	go func() {
		_, err := reg.Call(ctx1, "slow", `{}`)
		done1 <- err
	}()
	<-cancelEntered
	cancel1()
	if err := <-done1; !errors.Is(err, context.Canceled) {
		t.Fatalf("call 1 err = %v, want context.Canceled", err)
	}

	// Replace entry with one that loads slow enough (or blocks) to trigger a detached
	// failure after its 5.5s deadline. Wait until call 1 has unwound before reusing.
	entry := filepath.Join(root, ".agents", "plugins", "slow", "slow.js")
	if err := os.WriteFile(entry, []byte(`harness.getSession(); while (true) {}`), 0600); err != nil {
		t.Fatal(err)
	}

	// Start a detached rebuild that will fail at ~5s (before call 2 finishes its 750ms + 5s grace).
	obs := ensureTestObserver(p)
	detachGate := make(chan struct{})
	detachEntered := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-detachGate:
		default:
			close(detachGate)
		}
		obs.mu.Lock()
		obs.gate = nil
		obs.mu.Unlock()
	})
	obs.mu.Lock()
	obs.gate = func() {
		select {
		case <-detachEntered:
		default:
			close(detachEntered)
		}
		<-detachGate
	}
	obs.mu.Unlock()
	watch := watchRestart(p)

	ctxDetach, cancelDetach := context.WithCancel(t.Context())
	detachDone := make(chan error, 1)
	go func() {
		_, err := reg.Call(ctxDetach, "echo", `{"msg":"hi"}`)
		detachDone <- err
	}()
	<-detachEntered
	cancelDetach()
	if err := <-detachDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("detached call err = %v, want context.Canceled", err)
	}

	// Unblock call 1 so it unwinds, then immediately release the detached load so it runs
	// loadOne (incrementing loadAttempts to 1) and hits its 5s while(true){} timeout.
	close(releaseCancel)
	for {
		if kind := <-watch; kind == restartLeakedFreed {
			break
		}
	}
	obs.mu.Lock()
	obs.gate = nil
	obs.mu.Unlock()
	close(detachGate)

	// Start call 2 immediately so it times out at ~300ms and its 5s interruptGrace
	// expires at ~5.3s, inside the detached failure's 1s cooldown (~5.0s to ~6.0s).
	if _, err := reg.Call(t.Context(), "slow", `{}`); err == nil {
		t.Fatal("call 2 unexpectedly succeeded")
	}

	select {
	case kind := <-watch:
		if kind != restartFailed {
			t.Fatalf("detached restart kind = %v, want failed", kind)
		}
	case <-time.After(time.Second):
		t.Fatal("detached rebuild did not fail before timeout recovery")
	}

	// Verify the detached failure happened and call 2's interruptAndWait respected its backoff
	// instead of starting a second loadOne.
	if got := loadAttempts.Load(); got != 1 {
		t.Fatalf("load attempts = %d, want 1 (post-timeout restart bypassed backoff)", got)
	}
	p.mu.Lock()
	broken := p.broken
	p.mu.Unlock()
	if !broken {
		t.Fatal("expected plugin to be marked broken when post-timeout restart deferred by backoff")
	}
}

func TestReusingUnwoundRuntimePreservesFailedLoadBackoff(t *testing.T) {
	root := t.TempDir()
	writePlugin(t, root, "slow", "", "slow.js", `
harness.registerTool("slow", "Wait for mode.", {type: "object", properties: {}}, () => harness.getMode());
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);
`)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	reg.CallTimeout = 100 * time.Millisecond
	p := reg.Plugins()[0]

	releaseCancel := make(chan struct{})
	cancelEntered := make(chan struct{})
	releaseTimeout := make(chan struct{})
	t.Cleanup(func() {
		for _, ch := range []chan struct{}{releaseCancel, releaseTimeout} {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
	})
	var callNum atomic.Int32
	reg.ModeGetter = func() string {
		if callNum.Add(1) == 1 {
			close(cancelEntered)
			<-releaseCancel
		} else {
			<-releaseTimeout
		}
		return "default"
	}
	var loadAttempts atomic.Int32
	reg.SessionGetter = func() string {
		loadAttempts.Add(1)
		return "s1"
	}

	// 1. Cancel call 1 past interruptGrace so pendingStop is parked.
	ctx1, cancel1 := context.WithCancel(t.Context())
	done1 := make(chan error, 1)
	go func() {
		_, err := reg.Call(ctx1, "slow", `{}`)
		done1 <- err
	}()
	<-cancelEntered
	cancel1()
	if err := <-done1; !errors.Is(err, context.Canceled) {
		t.Fatalf("call 1 err = %v, want context.Canceled", err)
	}

	// 2. Break the entry and trigger a failed rebuild while call 1 is still unwinding,
	//    repeated until an 8s cooldown is active (4 failures -> 8s).
	entry := filepath.Join(root, ".agents", "plugins", "slow", "slow.js")
	if err := os.WriteFile(entry, []byte(`harness.getSession(); throw new Error("broken");`), 0600); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		expireRestartBackoff(p)
		if _, err := reg.Call(t.Context(), "echo", `{"msg":"hi"}`); err == nil {
			t.Fatal("broken entry unexpectedly reloaded")
		}
	}
	if got := loadAttempts.Load(); got != 4 {
		t.Fatalf("load attempts = %d, want 4", got)
	}

	// 3. Let call 1 finish unwinding so the next call reuses the old runtime.
	watch := watchRestart(p)
	close(releaseCancel)
	select {
	case kind := <-watch:
		if kind != restartLeakedFreed {
			t.Fatalf("unwind kind = %v, want leakedFreed", kind)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled call did not finish unwinding")
	}

	// 4. Time out a call on the reused runtime while the 8s cooldown is still active:
	//    recovery must respect the preserved backoff and not start a 5th load attempt.
	if _, err := reg.Call(t.Context(), "slow", `{}`); err == nil {
		t.Fatal("timed out call unexpectedly succeeded")
	}
	if got := loadAttempts.Load(); got != 4 {
		t.Fatalf("load attempts after timeout on reused runtime = %d, want 4", got)
	}
	p.mu.Lock()
	broken := p.broken
	p.mu.Unlock()
	if !broken {
		t.Fatal("expected plugin to be marked broken while failed-load cooldown is active")
	}
}
