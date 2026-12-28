package engine

import (
	"context"
	"fmt"
	"slices"
)

// keptRuns is the number of finished runs that a context keeps for each trigger.
// The limit is for each trigger so that the drift checks do not push out the
// handoffs, which the rules compare a new input with.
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
// out the current run, the last applied one, and the last one that ends a repair
// loop. The limit for repairs is not below spec.drift.maxRepairs, because the
// engine counts them.
func expired(c Context, runs []Run) []Run {
	newest := slices.DeleteFunc(slices.Clone(runs), func(r Run) bool { return !r.Status.Phase.Finished() })
	slices.SortStableFunc(newest, func(a, b Run) int { return b.Status.FinishedAt.Compare(a.Status.FinishedAt) })

	var old []Run
	kept := map[Trigger]int{}
	loopEnd := false
	for _, r := range newest {
		needed := r.Name == c.Status.CurrentRun || c.Status.LastApplied != nil && r.Name == c.Status.LastApplied.Run
		if r.Spec.Context.UID == c.UID && r.endsLoop() && !loopEnd {
			loopEnd, needed = true, true
		}
		limit := keptRuns
		if r.Spec.Trigger == TriggerRepair {
			limit = max(limit, c.Spec.Drift.maxRepairs())
		}
		kept[r.Spec.Trigger]++
		if kept[r.Spec.Trigger] > limit && !needed {
			old = append(old, r)
		}
	}
	slices.Reverse(old)
	return old
}
