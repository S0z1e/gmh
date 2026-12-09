package plugins

import (
	"context"
	"testing"
)

var WriteTestPlugin = writePlugin

// AfterInitialLoad lets the startup test control when a candidate returns.
func AfterInitialLoad(t *testing.T, after func(name string)) {
	original := initializeAtStartup
	initializeAtStartup = func(ctx context.Context, reg *Registry, dir string) loadResult {
		result := original(ctx, reg, dir)
		if result.err == nil {
			after(result.plugin.Name)
		}
		return result
	}
	t.Cleanup(func() { initializeAtStartup = original })
}
