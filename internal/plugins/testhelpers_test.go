package plugins

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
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
	return mustLoadPlugin(t, "echo", echoPlugin)
}

func mustLoadPlugin(t *testing.T, name, src string) (*Registry, string) {
	t.Helper()
	root := t.TempDir()
	writePlugin(t, root, name, "", name+".js", src)
	reg, errs := Load(root, nil)
	if len(errs) != 0 {
		t.Fatalf("load errors: %v", errs)
	}
	return reg, root
}

func cleanupClose(t *testing.T, chs ...chan struct{}) {
	t.Helper()
	t.Cleanup(func() {
		for _, ch := range chs {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
	})
}
