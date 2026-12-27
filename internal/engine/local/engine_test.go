//go:build unix

package local_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/engine/enginetest"
	"github.com/windsorcli/controller/internal/engine/memory"
)

// TestEngineWithProcesses applies one input with the engine, the store in
// memory, and commands that are processes.
func TestEngineWithProcesses(t *testing.T) {
	ctx := t.Context()
	digest := "sha256:" + strings.Repeat("a", 64)
	document := func(kind engine.CommandKind, more string) []byte {
		return fmt.Appendf(nil, `{
			"schemaVersion": 1, "command": %q, "windsorVersion": "v0.10.0",
			"context": {"name": "prod", "id": "prod8k2"},
			"startedAt": "2027-03-02T09:14:05Z", "finishedAt": "2027-03-02T09:14:19Z",
			"result": "Succeeded", "planDigest": %q%s,
			"sources": [], "changes": [{"action": "create"}], "kustomizations": [], "orphans": []
		}`, kind, digest, more)
	}

	store := memory.New(0)
	b := &behaviors{}
	exchange := &engineExchange{}
	runner := newRunner(t, exchange, b)
	e := engine.New(engine.Options{Store: store, Runner: runner, Now: time.Now})
	exchange.Exchange = e

	if err := errors.Join(
		store.CreateSecret(ctx, "prod-secrets", engine.Values(`{"schemaVersion":1,"salt":"c2FsdA==","secrets":[]}`)),
		store.WriteContext(ctx, "prod", engine.ContextSpec{
			ID: "prod8k2", Secret: "prod-secrets",
			Blueprint: json.RawMessage(`{"sources":[],"kustomize":[{"name":"dns","path":"dns"}]}`),
		}),
	); err != nil {
		t.Fatal(err)
	}
	b.byKind = map[engine.CommandKind]enginetest.Behavior{
		engine.CommandPlan:  {Outcome: document(engine.CommandPlan, "")},
		engine.CommandApply: {Outcome: document(engine.CommandApply, `, "clusterChanged": true`)},
	}

	commands := 0
	for {
		result, err := e.Reconcile(ctx, "prod")
		if err != nil {
			t.Fatal(err)
		}
		if result.Command == "" {
			break
		}
		if commands++; commands > 2 {
			t.Fatalf("the engine waits for a third command, %s", result.Command)
		}
		if _, err := runner.Wait(ctx, result.Command); err != nil {
			t.Fatal(err)
		}
	}

	c, err := store.Context(ctx, "prod")
	if err != nil {
		t.Fatal(err)
	}
	r, err := store.Run(ctx, c.Status.CurrentRun)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status.Phase != engine.PhaseApplied || c.Status.LastApplied == nil || c.Status.LastApplied.Run != r.Name {
		t.Errorf("the run is %+v and the context is %+v", r.Status, c.Status)
	}
}

// engineExchange lets the runner exist before the engine that uses it.
type engineExchange struct{ engine.Exchange }
