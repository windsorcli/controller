package memory_test

import (
	"testing"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/engine/enginetest"
	"github.com/windsorcli/controller/internal/engine/memory"
)

func TestStore(t *testing.T) {
	for name, planLimit := range map[string]int{"no plan limit": 0, "a plan limit of 1 MiB": 1 << 20} {
		t.Run(name, func(t *testing.T) {
			enginetest.TestStore(t, func(*testing.T) enginetest.StoreAdapter {
				store := memory.New(planLimit)
				return enginetest.StoreAdapter{Open: func() engine.Store { return store }, Author: store}
			})
		})
	}
}
