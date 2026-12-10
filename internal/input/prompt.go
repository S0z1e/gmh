package input

import (
	"context"
	"sync"
)

// PromptGate gives a terminal's input to one dialog at a time. A background
// investigation can lose its turn while queued, before its prompt is shown.
type PromptGate struct {
	once sync.Once
	slot chan struct{}
}

func (g *PromptGate) BeginPrompt(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	g.once.Do(func() { g.slot = make(chan struct{}, 1) })
	select {
	case g.slot <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-g.slot
			return nil, err
		}
		return func() { <-g.slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
