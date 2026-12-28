package engine_test

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/engine"
)

// scenario is a series of inputs and commands that ends at rest.
type scenario struct {
	name string
	// play brings the context to rest and returns the input that is applied last.
	play func(w *world) engine.ContextSpec
	// applies is how many times windsor applies when nothing goes wrong.
	applies int
	// rests checks the state at the end. When it is nil, the current run is the
	// one that applied the input last.
	rests func(w *world)
}

// wantRest checks the state of the context after a play of the scenario.
func (s scenario) wantRest(w *world, applied engine.ContextSpec) {
	w.Helper()
	if s.rests == nil {
		w.wantApplied(applied)
		return
	}
	s.rests(w)
}

// playDrift applies the input, and then finds a changed object in each of the
// checks.
func playDrift(spec engine.ContextSpec, checks int) func(w *world) engine.ContextSpec {
	return func(w *world) engine.ContextSpec {
		w.write(spec)
		w.settle()
		w.find(changeOf(settings))
		for range checks {
			w.check()
		}
		return spec
	}
}

// oneRepair is a context where a second repair of the same difference is a loop.
func oneRepair() engine.ContextSpec {
	spec := driftSpec(engine.DriftRepair)
	spec.Drift.MaxRepairs = 1
	return spec
}

var scenarios = []scenario{
	{"one input", func(w *world) engine.ContextSpec {
		w.write(inputSpec("v1"))
		w.settle()
		return inputSpec("v1")
	}, 1, nil},
	{"a newer input while a run plans", func(w *world) engine.ContextSpec {
		w.write(inputSpec("v1"))
		w.reconcile()
		w.write(inputSpec("v2"))
		w.settle()
		return inputSpec("v2")
	}, 1, nil},
	{"a newer input while a run applies", func(w *world) engine.ContextSpec {
		w.write(inputSpec("v1"))
		w.next()
		w.reconcile()
		w.write(inputSpec("v2"))
		w.settle()
		return inputSpec("v2")
	}, 2, nil},
	{"an apply that finds another plan", func(w *world) engine.ContextSpec {
		differs := failWith(engine.CommandApply, engine.ClassPlanDiffers, false)
		applies := 0
		w.windsor.act = func(c engine.Command, input engine.Input) engine.Report {
			if c.Kind == engine.CommandApply {
				applies++
			}
			if applies == 1 {
				return differs(c, input)
			}
			return goodWindsor(c, input)
		}
		w.write(inputSpec("v1"))
		w.settle()
		return inputSpec("v1")
	}, 2, nil},
	{"a deleted run", func(w *world) engine.ContextSpec {
		w.write(inputSpec("v1"))
		w.reconcile()
		w.must(w.store.DeleteRun(w.ctx, w.current().Name))
		w.settle()
		return inputSpec("v1")
	}, 1, nil},
	{"an approval of a held run", func(w *world) engine.ContextSpec {
		w.holdDeletes()
		w.write(inputSpec("v1"))
		w.settle()
		// A stop can lose the apply command. The retry needs its own approval.
		for w.current().Status.Phase == engine.PhaseHeld {
			w.approve("approval-of-"+w.current().Name, w.current())
			w.settle()
		}
		return inputSpec("v1")
	}, 1, nil},
	{"a drift check", playDrift(inputSpec("v1"), 1), 1, func(w *world) {
		w.Helper()
		w.wantPhase(w.current().Name, engine.PhaseChecked, engine.ReasonChecked)
		w.wantDrift(1, settings)
	}},
	{"a repair", playDrift(driftSpec(engine.DriftRepair), 1), 2, nil},
	{"a repair loop", playDrift(oneRepair(), 2), 2, func(w *world) {
		w.Helper()
		w.wantReady(engine.StatusFalse, engine.ReasonRepairLoop)
		w.wantDrift(1, settings)
	}},
}

// atCall calls do after call number n to the store or the runner. It returns a
// function that tells whether the call happened.
func (w *world) atCall(n int, do func()) (happened func() bool) {
	calls := 0
	w.after = func(string) {
		if calls++; calls == n {
			do()
		}
	}
	return func() bool { return calls >= n }
}

// eachCall runs a parallel test for each call that a play of the scenario makes
// to the store and the runner.
func eachCall(t *testing.T, s scenario, test func(w *world, call int)) {
	t.Helper()
	w := newWorld(t)
	calls := 0
	w.after = func(string) { calls++ }
	s.play(w)
	if calls == 0 {
		t.Fatal("the scenario makes no calls")
	}
	for call := range calls {
		t.Run(fmt.Sprintf("%s, call %d", s.name, call+1), func(t *testing.T) {
			t.Parallel()
			test(newWorld(t), call+1)
		})
	}
}

// TestRestart stops the engine after each call to the store and the runner, one
// call for each play of a scenario, and continues with another instance.
func TestRestart(t *testing.T) {
	for _, s := range scenarios {
		eachCall(t, s, func(w *world, call int) {
			happened := w.atCall(call, stop)
			s.wantRest(w, s.play(w))
			w.wantNoRepeat(s.applies)
			if !happened() {
				w.Error("the engine did not stop")
			}
		})
	}
}

// TestNewInputDuringARepair writes a newer input between each two calls of a
// check and the repair after it.
func TestNewInputDuringARepair(t *testing.T) {
	newer := driftSpec(engine.DriftRepair)
	newer.Blueprint = inputSpec("v2").Blueprint
	s := scenario{name: "a repair", play: func(w *world) engine.ContextSpec {
		spec := playDrift(driftSpec(engine.DriftRepair), 0)(w)
		w.pass(time.Hour)
		w.settle()
		return spec
	}}
	eachCall(t, s, func(w *world, call int) {
		w.atCall(call, func() { w.write(newer) })
		s.play(w)
		w.settle()
		w.wantApplied(newer)
		w.wantNoRepeat(3)
	})
}

// TestRestartTwice stops the engine at each pair of calls.
func TestRestartTwice(t *testing.T) {
	s := scenarios[0]
	eachCall(t, s, func(w *world, first int) {
		for second, more := first+1, true; more; second++ {
			w := newWorld(w.T)
			calls := 0
			w.after = func(string) {
				if calls++; calls == first || calls == second {
					stop()
				}
			}
			s.wantRest(w, s.play(w))
			w.wantNoRepeat(s.applies)
			more = calls >= second
			if w.Failed() {
				w.Fatalf("the second stop was after call %d", second)
			}
		}
	})
}

// wantNoRepeat wants at most the number of applies, each for another run, and a
// good reason for each run.
func (w *world) wantNoRepeat(applies int) {
	w.Helper()
	applied := w.windsor.applied()
	if len(applied) == 0 || len(applied) > applies {
		w.Errorf("windsor applied the runs %q, want at most %d", applied, applies)
	}
	if started := w.windsor.startedCommands(); len(slices.Compact(slices.Sorted(slices.Values(started)))) != len(started) {
		w.Errorf("the engine started a command twice: %q", started)
	}
	generations := map[int64]string{}
	for _, r := range w.runs() {
		if r.Spec.RetryOf != "" || r.Spec.Trigger != engine.TriggerHandoff {
			continue
		}
		if other := generations[r.Spec.Context.Generation]; other != "" {
			w.Errorf("runs %s and %s have the same input, and neither is a retry", other, r.Name)
		}
		generations[r.Spec.Context.Generation] = r.Name
	}
}

// TestInterleavedInstance lets a second instance reconcile between each two
// calls of the first one.
func TestInterleavedInstance(t *testing.T) {
	for _, s := range scenarios {
		eachCall(t, s, func(w *world, call int) {
			other := w.newEngine()
			happened := w.atCall(call, func() {
				if _, err := other.Reconcile(w.ctx, contextName); err != nil {
					w.Errorf("the second instance: %v", err)
				}
			})
			s.wantRest(w, s.play(w))
			w.wantNoRepeat(s.applies)
			if !happened() {
				w.Error("the second instance did not run")
			}
		})
	}
}

// TestNewInputAtEachCall writes a newer input between each two calls.
func TestNewInputAtEachCall(t *testing.T) {
	s := scenarios[0]
	eachCall(t, s, func(w *world, call int) {
		w.atCall(call, func() { w.write(inputSpec("v2")) })
		s.play(w)
		// The engine can read the older input in its last calls. The change of the
		// context then starts another reconcile.
		w.settle()
		w.wantApplied(inputSpec("v2"))
		w.wantNoRepeat(2)
	})
}

// TestInputRace asks two instances for the input of one command.
func TestInputRace(t *testing.T) {
	eachKind(t, func(w *world, kind engine.CommandKind) {
		for n, more := 1, true; more; n++ {
			w := newWorld(w.T)
			_, ref := w.startCommand(kind)
			other := w.newEngine()
			var otherErr error
			happened := w.atCall(n, func() { _, otherErr = other.Input(w.ctx, ref) })
			_, err := w.engine.Input(w.ctx, ref)
			if more = happened(); !more {
				w.must(err)
				return
			}
			if (err == nil) == (otherErr == nil) {
				w.Errorf("after call %d the instances return %v and %v", n, err, otherErr)
			}
			for _, err := range []error{err, otherErr} {
				if err != nil {
					w.wantRefused(err)
				}
			}
		}
	})
}

// TestOutcomeRace sends the outcome of one command to two instances.
func TestOutcomeRace(t *testing.T) {
	for _, same := range []bool{true, false} {
		name := "other bytes"
		if same {
			name = "the same bytes"
		}
		t.Run(name, func(t *testing.T) {
			eachKind(t, func(w *world, kind engine.CommandKind) {
				for n, more := 1, true; more; n++ {
					w := newWorld(w.T)
					command, ref := w.startCommand(kind)
					input, err := w.engine.Input(w.ctx, ref)
					w.must(err)
					report := goodWindsor(w.windsor.received(command), input)
					second := report
					if !same {
						second.Document = append(slices.Clone(report.Document), '\n')
					}
					other := w.newEngine()
					var otherErr error
					happened := w.atCall(n, func() { otherErr = other.Outcome(w.ctx, ref, second) })
					err = w.engine.Outcome(w.ctx, ref, report)
					if more = happened(); !more {
						w.must(err)
						return
					}
					switch {
					case same:
						w.must(errors.Join(err, otherErr))
					case (err == nil) == (otherErr == nil):
						w.Errorf("after call %d the instances return %v and %v", n, err, otherErr)
					}
				}
			})
		})
	}
}

// TestInstancesAtOnce runs instances and commands in parallel while the input
// changes. The runner reports two applies at the same time as a problem.
func TestInstancesAtOnce(t *testing.T) {
	for range 10 {
		w := newWorld(t)
		instances := []*engine.Engine{w.engine, w.newEngine(), w.newEngine()}
		var group sync.WaitGroup
		started := 0
		w.windsor.started = func(name string) {
			e := instances[started%len(instances)]
			started++
			group.Go(func() {
				if err := w.windsor.finish(name, func(ref engine.CommandRef) (engine.Input, error) {
					return e.Input(w.ctx, ref)
				}, func(ref engine.CommandRef, report engine.Report) error {
					return e.Outcome(w.ctx, ref, report)
				}); err != nil {
					t.Errorf("command %s: %v", name, err)
				}
			})
		}
		var newest engine.ContextSpec
		for _, version := range []string{"v1", "v2", "v3"} {
			newest = inputSpec(version)
			w.write(newest)
			var round sync.WaitGroup
			for i, e := range instances {
				// The first two rounds end early, so that the next input arrives
				// while a run plans or applies.
				rest := version == "v3" || i == 0
				round.Go(func() { w.drive(e, rest) })
			}
			if version == "v3" {
				round.Wait()
			} else {
				group.Go(round.Wait)
			}
		}
		group.Wait()
		w.drive(w.engine, true)
		group.Wait()
		w.wantApplied(newest)
		w.wantNoRepeat(3)
	}
}

// drive reconciles until the context rests, or once.
func (w *world) drive(e *engine.Engine, toRest bool) {
	for {
		result, err := e.Reconcile(w.ctx, contextName)
		switch {
		case err != nil:
			w.Errorf("reconcile: %v", err)
			return
		case !toRest:
			return
		case result.Command != "":
			if _, err := w.windsor.Wait(w.ctx, result.Command); err != nil {
				w.Errorf("wait for command %s: %v", result.Command, err)
				return
			}
		case result.After > 0 && !w.waitsForCheck(result):
			w.pass(result.After)
		default:
			return
		}
	}
}
