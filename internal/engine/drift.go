package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// A run with the trigger DriftCheck looks for differences between the cluster and
// the last applied input, and changes nothing. A run with the trigger Repair
// applies the same input again. The engine counts the repairs from the stored
// runs, so an engine that starts again gets the same number.
const (
	// DriftReport reports the drift.
	DriftReport = "Report"
	// DriftRepair repairs the drift.
	DriftRepair = "Repair"

	// ConditionDrifted is the type of the condition that a context has after its
	// first good check. A run that applies removes it.
	ConditionDrifted = "Drifted"
	// ReasonDriftFound means that the last good check found drift.
	ReasonDriftFound = "DriftFound"
	// ReasonNoDrift means that the last good check found none.
	ReasonNoDrift = "NoDrift"
	// ReasonRepairLoop means that the same difference returned after the largest
	// number of repairs.
	ReasonRepairLoop = "RepairLoop"
)

const (
	defaultInterval   = time.Hour
	defaultMaxChanges = 10
	defaultMaxRepairs = 3

	// maxDriftObjects is the number of objects that the status of a context lists.
	maxDriftObjects = 100
	// maxDriftNames is the number of objects that a message names.
	maxDriftNames = 5
)

func (d Drift) interval() time.Duration { return cmp.Or(d.Interval, defaultInterval) }
func (d Drift) maxChanges() int32       { return cmp.Or(d.MaxChanges, defaultMaxChanges) }
func (d Drift) maxRepairs() int         { return int(cmp.Or(d.MaxRepairs, defaultMaxRepairs)) }

// permits is true when a run with the trigger may go on in the present state of
// the context, or may be planned again. A repair waits after a suspension until
// a new handoff applied.
func (c Context) permits(t Trigger) bool {
	switch t {
	case TriggerDriftCheck:
		return true
	case TriggerRepair:
		return c.Spec.Drift.Action == DriftRepair && !c.Spec.Suspend && c.Status.Condition(ConditionSuspended).Type == ""
	}
	return !c.Spec.Suspend && !waitsForHandoff(c)
}

// checkName is the name of the drift check that follows the run.
func checkName(contextName, run string) string { return runName(contextName, "check/"+run) }

// repairName is the name of the repair that follows the drift check.
func repairName(contextName, check string) string { return runName(contextName, "repair/"+check) }

// follows is true when the run is the one that the engine makes after the
// current run. An engine that stopped before it made the run current finds it
// again.
func follows(r Run, c Context) bool {
	current := c.Status.CurrentRun
	return r.Spec.RetryOf == current || r.Name == checkName(c.Name, current) || r.Name == repairName(c.Name, current)
}

// lastApplied returns the run that applied last, or nil when there is none or
// when it was deleted.
func lastApplied(c Context, runs []Run) *Run {
	if c.Status.LastApplied == nil {
		return nil
	}
	i := slices.IndexFunc(runs, func(r Run) bool { return r.Name == c.Status.LastApplied.Run })
	if i < 0 {
		return nil
	}
	return &runs[i]
}

// inputApplied is true when the input of the spec is the last one that applied,
// and no handoff came after it. A current run that somebody deleted was then a
// drift check or a repair.
func inputApplied(c Context, runs []Run) bool {
	last := lastApplied(c, runs)
	return last != nil && last.Spec.Input.SameAs(c.Spec) &&
		!slices.ContainsFunc(otherRuns(*last, runs), func(r Run) bool {
			return r.Spec.Trigger == TriggerHandoff &&
				(!r.Status.Phase.Finished() || r.Status.FinishedAt.After(last.Status.FinishedAt))
		})
}

// nextCheck starts a drift check of the last applied input when it is due. The
// interval begins at the end of the current run. A context where nothing applied
// has no checks.
func (e *Engine) nextCheck(ctx context.Context, c Context, current *Run, runs []Run) (*Result, error) {
	if c.Status.LastApplied == nil {
		return &Result{}, nil
	}
	source := lastApplied(c, runs)
	from := c.Status.LastApplied.Time
	if current != nil {
		from = current.Status.FinishedAt
		if source == nil && current.Spec.Trigger != TriggerHandoff {
			source = current
		}
	}
	if source == nil {
		return &Result{}, nil
	}
	if wait := from.Add(c.Spec.Drift.interval()).Sub(e.now()); wait > 0 {
		return &Result{After: wait}, nil
	}
	return nil, e.replace(ctx, c, current, Run{
		Name: checkName(c.Name, c.Status.CurrentRun),
		Spec: RunSpec{
			Context: ContextReference{Generation: source.Spec.Context.Generation},
			Trigger: TriggerDriftCheck,
			Input:   source.Spec.Input,
		},
	}, runs)
}

// checked ends a drift check with a good plan. The context gets the result in a
// step of its own, before the run ends, so that no result is lost when the
// engine stops between the two. The time of the check is the one that the run
// stored, so repeating the step gives the same result.
func (e *Engine) checked(ctx context.Context, c Context, r Run, plan document) error {
	drift := &DriftStatus{CheckedAt: seconds(r.Status.Plan.InputGivenAt)}
	drift.Count, drift.Objects = plan.drift()
	condition := Condition{
		Type: ConditionDrifted, Status: StatusFalse, ObservedGeneration: c.Generation,
		LastTransitionTime: seconds(e.now()), Reason: ReasonNoDrift,
		Message: "no object differs from the last applied input. Terraform layer not observed",
	}
	if drift.Count > 0 {
		condition.Status, condition.Reason = StatusTrue, ReasonDriftFound
		condition.Message = drift.describe()
		if plan.deletes() && c.Spec.Drift.Action == DriftRepair {
			condition.Message += ". No repair starts, because it would delete an object"
		}
	}

	old := c.Status.Condition(ConditionDrifted)
	if old.Status == condition.Status {
		condition.LastTransitionTime = old.LastTransitionTime
	}
	if old != condition || !drift.same(c.Status.Drift) {
		c.Status.Drift = drift
		c.Status.Conditions = setCondition(c.Status.Conditions, condition)
		return e.saveContext(ctx, c)
	}
	return e.move(ctx, r, PhaseChecked, ReasonChecked, fmt.Sprintf("number of objects that differ: %d", drift.Count))
}

func (d *DriftStatus) same(other *DriftStatus) bool {
	return other != nil && d.Count == other.Count && d.CheckedAt.Equal(other.CheckedAt) && slices.Equal(d.Objects, other.Objects)
}

// describe names the first objects.
func (d *DriftStatus) describe() string {
	var names []string
	for _, o := range d.Objects[:min(len(d.Objects), maxDriftNames)] {
		names = append(names, strings.TrimPrefix(fmt.Sprintf("%s %s/%s", o.Kind, o.Namespace, o.Name), " "))
	}
	text := fmt.Sprintf("number of objects that differ from the last applied input: %d", d.Count)
	if len(names) > 0 {
		text += " (" + strings.Join(names, ", ")
		if more := int(d.Count) - len(names); more > 0 {
			text += fmt.Sprintf(", and %d more", more)
		}
		text += ")"
	}
	return text + ". Terraform layer not observed"
}

// drift returns the number of changes, and the sorted names of the first
// objects. A Secret that windsor cannot compare has the action unknown, and is
// no drift.
func (d document) drift() (int32, []ObjectReference) {
	var count int32
	var objects []ObjectReference
	for _, c := range d.Changes {
		if c.Action == actionUnknown {
			continue
		}
		count++
		if object := c.valid(); object != nil {
			objects = append(objects, *object)
		}
	}
	slices.SortFunc(objects, compareObjects)
	objects = slices.Compact(objects)
	return count, objects[:min(len(objects), maxDriftObjects)]
}

func compareObjects(a, b ObjectReference) int {
	return cmp.Or(
		cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Kind, b.Kind),
		cmp.Compare(a.Name, b.Name), cmp.Compare(a.Group, b.Group),
	)
}

// deletes is true when the plan deletes an object, also one that it creates
// again.
func (d document) deletes() bool {
	return slices.ContainsFunc(d.Changes, func(c documentChange) bool { return c.Action == actionDelete || c.Recreate })
}

// difference identifies the changes of a plan. Two plans with the same changes
// in another order have the same one. Unknown changes are not part of it.
func (d document) difference() (string, error) {
	var changes []string
	for _, c := range d.Changes {
		if c.Action == actionUnknown {
			continue
		}
		data, err := json.Marshal(c)
		if err != nil {
			return "", fmt.Errorf("encode a change: %w", err)
		}
		changes = append(changes, string(data))
	}
	slices.Sort(changes)
	return digestOf([]byte(strings.Join(changes, "\n"))), nil
}

// repair starts the repair of the drift that the current check found, or reports
// that repairs do not help. done is false when there is nothing to do. The
// engine decides again in each call, so a change of spec.drift has an effect
// before the next check.
func (e *Engine) repair(ctx context.Context, c Context, check Run, runs []Run) (done bool, err error) {
	if c.Status.Condition(ConditionSuspended).Type != "" {
		return false, nil
	}
	ready := c.Status.Condition(ConditionReady)
	wanted, looped, err := e.wantsRepair(ctx, c, check, runs)
	switch {
	case err != nil:
		return false, err
	case looped && ready.Reason != ReasonRepairLoop:
		ready.Status, ready.Reason, ready.Message = StatusFalse, ReasonRepairLoop, loopMessage(c)
	case !looped && ready.Reason == ReasonRepairLoop:
		ready.Status, ready.Reason = StatusTrue, ReasonApplied
		ready.Message = fmt.Sprintf("run %s: windsor applied the plan", c.Status.LastApplied.Run)
	case looped || !wanted:
		return false, nil
	default:
		return true, e.replace(ctx, c, &check, Run{
			Name: repairName(c.Name, check.Name),
			Spec: RunSpec{
				Context: ContextReference{Generation: check.Spec.Context.Generation},
				Trigger: TriggerRepair,
				Input:   check.Spec.Input,
			},
		}, runs)
	}
	ready.Type, ready.ObservedGeneration, ready.LastTransitionTime = ConditionReady, c.Generation, seconds(e.now())
	c.Status.Conditions = setCondition(c.Status.Conditions, ready)
	return true, e.saveContext(ctx, c)
}

func loopMessage(c Context) string {
	return fmt.Sprintf("the same difference returned after %d repairs, so the controller stopped the repair. A handoff that applies starts it again", c.Spec.Drift.maxRepairs())
}

// wantsRepair is true when the drift of a check may be repaired. looped is true
// when only the number of earlier repairs forbids it.
func (e *Engine) wantsRepair(ctx context.Context, c Context, check Run, runs []Run) (wanted, looped bool, err error) {
	if !c.permits(TriggerRepair) || !check.Spec.Input.SameAs(c.Spec) || check.clean() {
		return false, false, nil
	}
	data, problem, err := e.storedPlan(ctx, check)
	if problem != "" || err != nil {
		return false, false, err
	}
	plan, err := readPlan(data)
	if err != nil || plan.deletes() {
		return false, false, nil //nolint:nilerr // Nobody can repair a check whose plan is not readable.
	}
	n, err := e.repairs(ctx, plan, otherRuns(check, runs))
	return true, n >= c.Spec.Drift.maxRepairs(), err
}

// clean is true when a good plan of the run found no drift.
func (r Run) clean() bool {
	n := r.Status.Changes
	return n != nil && n.Create == 0 && n.Change == 0 && n.Delete == 0
}

// endsLoop is true when the difference that comes after the run is a new one: a
// handoff applied, or a drift check found no drift.
func (r Run) endsLoop() bool {
	return r.Spec.Trigger == TriggerHandoff && r.Status.Phase == PhaseApplied ||
		r.Status.Phase == PhaseChecked && r.clean()
}

// countsAsRepair is true for a repair that started an apply. A failed one counts
// too, unless windsor says that it changed nothing.
func (r Run) countsAsRepair() bool {
	if r.Spec.Trigger != TriggerRepair || r.Status.Apply == nil {
		return false
	}
	o := r.Status.Apply.Outcome
	return o == nil || o.ClusterChanged == nil || *o.ClusterChanged
}

// repairs returns how many of the runs repaired the difference of the plan since
// the last run that ends a loop. The repairs need not follow each other. When
// the plan of a repair is gone, it counts as a repair of this difference.
func (e *Engine) repairs(ctx context.Context, plan document, runs []Run) (int, error) {
	want, err := plan.difference()
	if err != nil {
		return 0, err
	}
	var since time.Time
	for _, r := range runs {
		if r.endsLoop() && r.Status.FinishedAt.After(since) {
			since = r.Status.FinishedAt
		}
	}
	n := 0
	for _, r := range runs {
		if !r.countsAsRepair() || !r.Status.FinishedAt.After(since) {
			continue
		}
		data, problem, err := e.storedPlan(ctx, r)
		if err != nil {
			return 0, err
		}
		if problem == "" {
			earlier, err := readPlan(data)
			if err != nil {
				return 0, fmt.Errorf("run %s: %w", r.Name, err)
			}
			if got, err := earlier.difference(); err != nil {
				return 0, err
			} else if got != want {
				continue
			}
		}
		n++
	}
	return n, nil
}

// refuseRepair ends a repair that must not go on to the rules: one whose own plan
// deletes an object, or one that repairs the same difference too often. The plan
// of the repair can differ from the one of the check before it. done is false
// when the rules can judge the plan.
func (e *Engine) refuseRepair(ctx context.Context, c Context, r Run, plan document, runs []Run) (done bool, err error) {
	if plan.deletes() {
		return true, e.stop(ctx, r, "the plan deletes an object, and a repair never deletes")
	}
	n, err := e.repairs(ctx, plan, otherRuns(r, runs))
	if err != nil || n < c.Spec.Drift.maxRepairs() {
		return false, err
	}
	return true, e.move(ctx, r, PhaseFailed, ReasonRepairLoop, loopMessage(c))
}
