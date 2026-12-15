package plugins

import (
	"context"
	"errors"
	"github.com/MoeForge/moejs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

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
	reg, _ := mustLoadPlugin(t, "spin", `
harness.registerTool("spin", "Loop until interrupted.", {type: "object", properties: {}}, () => { for (;;) {} });
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}}, (args) => "echo:" + args.msg);
`)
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
	reg, root := mustLoadPlugin(t, "slow", `
harness.registerTool("slow", "Wait for mode.", {type: "object", properties: {}}, () => harness.getMode());
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);
`)
	p := reg.Plugins()[0]
	release := make(chan struct{})
	cleanupClose(t, release)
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
	reg, _ := mustLoadPlugin(t, "slow", `
harness.registerTool("slow", "Wait for mode.", {type: "object", properties: {}}, () => harness.getMode());
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);
`)
	p := reg.Plugins()[0]
	release := make(chan struct{})
	cleanupClose(t, release)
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
	reg, _ := mustLoadPlugin(t, "slow", `
harness.registerTool("slow", "Wait for mode.", {type: "object", properties: {}}, () => harness.getMode());
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);
`)
	p := reg.Plugins()[0]
	release := make(chan struct{})
	cleanupClose(t, release)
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
	reg, root := mustLoadPlugin(t, "rename", `
harness.on("session_rename", () => {});
harness.registerTool("echo", "Echo.", {type: "object", properties: {}}, () => "ok");
`)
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
	reg, root := mustLoadPlugin(t, "slow", `
harness.registerTool("slow", "Wait for mode.", {type: "object", properties: {}}, () => harness.getMode());
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);
`)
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
	cleanupClose(t, releaseCancel, releaseTimeout)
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
	reg, root := mustLoadPlugin(t, "slow", `
harness.registerTool("slow", "Wait for mode.", {type: "object", properties: {}}, () => harness.getMode());
harness.registerTool("echo", "Echo.", {type: "object", properties: {msg: {type: "string"}}, required: ["msg"]}, (args) => "echo:" + args.msg);
`)
	reg.CallTimeout = 100 * time.Millisecond
	p := reg.Plugins()[0]

	releaseCancel := make(chan struct{})
	cancelEntered := make(chan struct{})
	releaseTimeout := make(chan struct{})
	cleanupClose(t, releaseCancel, releaseTimeout)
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
