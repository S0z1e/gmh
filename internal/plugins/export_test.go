package plugins

import "context"

var WriteTestPlugin = writePlugin

type afterInitialLoadKey struct{}

// Install the seam once for the test binary. Each setup controls only its
// own candidates, including those still unwinding after it returns.
func init() {
	initializeAtStartup = func(ctx context.Context, reg *Registry, dir string) loadResult {
		result := loadOne(ctx, reg, dir)
		after, _ := ctx.Value(afterInitialLoadKey{}).(func(context.Context, string))
		if result.err == nil && after != nil {
			after(ctx, result.plugin.Name)
		}
		return result
	}
}

func AfterInitialLoad(ctx context.Context, after func(context.Context, string)) context.Context {
	return context.WithValue(ctx, afterInitialLoadKey{}, after)
}

func ActiveInitialLoads() int { return len(initialSlots) }
