package engine

import (
	"context"
	"fmt"
	"slices"
)

// keptRuns is the number of finished runs that a context keeps for each trigger,
// once for the runs that started an apply and once for the others. The rules
// compare a new input with the handoffs that started an apply, so neither drift
// checks nor plans that fail again and again may push those out.
const keptRuns = 20

// prune deletes the runs that nothing needs any more. deleted is false when
// there are none.
func (e *Engine) prune(ctx context.Context, c Context, runs []Run) (deleted bool, err error) {
	for _, r := range expired(c, runs) {
		if err := e.store.DeleteRun(ctx, r.Name); err != nil {
			return false, fmt.Errorf("delete the old run %s: %w", r.Name, err)
		}
		deleted = true
	}
	return deleted, nil
}

// expired returns the finished runs above the limit, the oldest first. It leaves
// out the current run, the last applied one, the last one that ends a repair
// loop, and each later repair that [Engine.repairs] can count. A difference gets
// at most spec.drift.maxRepairs of those repairs.
func expired(c Context, runs []Run) []Run {
	newest := slices.DeleteFunc(slices.Clone(runs), func(r Run) bool { return !r.Status.Phase.Finished() })
	slices.SortStableFunc(newest, func(a, b Run) int { return b.Status.FinishedAt.Compare(a.Status.FinishedAt) })

	type group struct {
		trigger Trigger
		applied bool
	}
	var old []Run
	kept := map[group]int{}
	loopEnd := false
	for _, r := range newest {
		needed := r.Name == c.Status.CurrentRun || c.Status.LastApplied != nil && r.Name == c.Status.LastApplied.Run
		if r.Spec.Context.UID == c.UID && !loopEnd {
			loopEnd = r.endsLoop()
			needed = needed || loopEnd || r.countsAsRepair()
		}
		g := group{trigger: r.Spec.Trigger, applied: r.Status.Apply != nil}
		kept[g]++
		if kept[g] > keptRuns && !needed {
			old = append(old, r)
		}
	}
	slices.Reverse(old)
	return old
}
