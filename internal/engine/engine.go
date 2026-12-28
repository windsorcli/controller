package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"
)

// maxSteps is how many steps one call of Reconcile does. A run needs fewer than
// ten, and the rest is for conflicts with another instance.
const maxSteps = 100

// Options are what an [Engine] needs.
type Options struct {
	Store  Store
	Runner Runner
	// Now returns the present time. The default is [time.Now].
	Now func() time.Time
	// Backoff is the wait before a failed run is planned again.
	Backoff Backoff
	// Logger gets one line for each change of a phase. The default discards them.
	Logger *slog.Logger
	// GitopsNamespace is the namespace of the Flux objects. When it is empty,
	// windsor uses its default.
	GitopsNamespace string
	// Forced gets the name of a run and the names of the Kustomizations in which
	// Flux can delete and create objects again, because they have force and the
	// plan changes them or their source. The engine calls it before it holds or
	// applies the plan, and again when it has to repeat that step. The default
	// does nothing.
	Forced func(ctx context.Context, run string, kustomizations []string) error
}

// Backoff is a wait that doubles with each run that plans the same input again.
type Backoff struct {
	// First is the wait after the first run. The default is 5 seconds.
	First time.Duration
	// Max is the longest wait. The default is 10 minutes.
	Max time.Duration
}

// after returns the wait after a run that had the number of runs before it.
func (b Backoff) after(earlier int) time.Duration {
	wait := b.First
	for range earlier {
		if wait >= b.Max/2 {
			return b.Max
		}
		wait *= 2
	}
	return min(wait, b.Max)
}

// Engine moves the runs of contexts through their phases. Several instances can
// use the same [Store] and [Runner] at the same time.
type Engine struct {
	store           Store
	runner          Runner
	now             func() time.Time
	backoff         Backoff
	log             *slog.Logger
	gitopsNamespace string
	forced          func(ctx context.Context, run string, kustomizations []string) error
	judge           func(evidence) verdict
}

var _ Exchange = (*Engine)(nil)

// New returns an engine.
func New(o Options) *Engine {
	e := &Engine{
		store:  o.Store,
		runner: o.Runner,
		now:    o.Now,
		backoff: Backoff{
			First: cmp.Or(o.Backoff.First, 5*time.Second),
			Max:   cmp.Or(o.Backoff.Max, 10*time.Minute),
		},
		log:             o.Logger,
		gitopsNamespace: o.GitopsNamespace,
		forced:          o.Forced,
		judge:           judge,
	}
	if e.now == nil {
		e.now = time.Now
	}
	if e.log == nil {
		e.log = slog.New(slog.DiscardHandler)
	}
	return e
}

// Result tells the caller when to call Reconcile again. The caller MUST also
// call it after each change of the context, and after each start of the program.
type Result struct {
	// Command is the name of the command that the engine waits for, or empty. The
	// caller calls Reconcile again when the command ends.
	Command string
	// After is the time to wait before the next call, or zero when nothing waits
	// for a time.
	After time.Duration
}

// Reconcile does everything that it can do now for one context, and returns when
// it has to wait. The caller MAY call it at any time and from several instances.
// After an error, the caller calls it again.
func (e *Engine) Reconcile(ctx context.Context, contextName string) (Result, error) {
	for range maxSteps {
		result, err := e.step(ctx, contextName)
		switch {
		case errors.Is(err, ErrConflict):
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
		case err != nil:
			return Result{}, fmt.Errorf("context %s: %w", contextName, err)
		case result != nil:
			return *result, nil
		}
	}
	return Result{}, fmt.Errorf("context %s still changes after %d steps", contextName, maxSteps)
}

// step reads the stored state and does the next thing that it asks for, which
// ends with at most one change of a run or a context. A nil result means that
// there can be more to do.
//
// Only the run in Status.CurrentRun of the context starts commands. A run
// becomes the current one in an update of the context, and only when the run
// before it is finished. Two runs of a context can therefore never apply at the
// same time.
func (e *Engine) step(ctx context.Context, contextName string) (*Result, error) {
	// Reading the runs before the context makes the context at least as new as
	// each run in the list. A run that the context does not ask for is then an old
	// one, and never one that another instance just made for a newer input.
	runs, err := e.store.Runs(ctx, contextName)
	if err != nil {
		return nil, fmt.Errorf("list the runs: %w", err)
	}
	c, err := e.store.Context(ctx, contextName)
	exists := !errors.Is(err, ErrNotFound)
	if exists && err != nil {
		return nil, fmt.Errorf("read the context: %w", err)
	}

	// The status of a suspended context follows its spec while an apply runs.
	if exists && c.Spec.Suspend {
		if changed, err := e.recordSuspended(ctx, c, runs); changed || err != nil {
			return nil, err
		}
	}
	// An apply that began continues, whatever happened to the context.
	for _, r := range runs {
		if r.Status.Phase == PhaseApplying {
			return e.follow(ctx, r, CommandApply)
		}
	}
	if !exists {
		return &Result{}, nil
	}

	current, err := e.current(ctx, c, runs)
	if err != nil {
		return nil, err
	}
	if current != nil && current.Status.Phase == PhaseApplied && (c.Status.LastApplied == nil || c.Status.LastApplied.Run != current.Name) {
		return nil, e.recordApplied(ctx, c, *current)
	}
	if c.Spec.Suspend {
		if ended, err := e.endRuns(ctx, c, runs); ended || err != nil {
			return nil, err
		}
		if current == nil || current.Status.Phase.Finished() {
			return &Result{}, nil
		}
		return e.advance(ctx, c, *current, runs)
	}
	if current == nil && c.Status.CurrentRun != "" {
		// Somebody deleted the current run. Its apply can still change the cluster.
		if result, err := e.watchMissing(ctx, c.Status.CurrentRun); result != nil || err != nil {
			return result, err
		}
	}
	isNew := c.Generation != c.Status.ObservedGeneration || c.Status.CurrentRun == ""
	waits := waitsForHandoff(c)
	if waits {
		var saved bool
		if isNew, saved, err = e.awaitHandoff(ctx, c); saved || err != nil {
			return nil, err
		}
	}
	switch {
	case isNew:
		return nil, e.observe(ctx, c, current, runs)
	case current == nil && waits:
		return e.nextCheck(ctx, c, nil, runs)
	case current == nil:
		return e.replaceMissing(ctx, c, runs)
	}
	for _, r := range runs {
		if !r.Status.Phase.Finished() && r.Name != current.Name && !follows(r, c) {
			return nil, e.supersede(ctx, r, current.Name)
		}
	}
	if !current.Status.Phase.Finished() && !c.permits(current.Spec.Trigger) {
		return nil, e.stop(ctx, *current, "the settings of the context do not permit this run any more")
	}
	if deleted, err := e.prune(ctx, c, runs); deleted || err != nil {
		return nil, err
	}
	return e.advance(ctx, c, *current, runs)
}

// advance does the next thing for the current run, which does not apply.
func (e *Engine) advance(ctx context.Context, c Context, r Run, runs []Run) (*Result, error) {
	switch r.Status.Phase {
	case PhaseNew:
		return nil, e.begin(ctx, r)
	case PhasePlanning:
		if r.Status.Plan.Outcome != nil {
			return nil, e.decide(ctx, c, r, runs)
		}
		return e.follow(ctx, r, CommandPlan)
	case PhaseHeld:
		return e.held(ctx, r)
	}
	return e.rest(ctx, c, r, runs)
}

// held is what happens to a run that waits for an approval. An approval releases
// the run when it names the run and has its full plan digest. It covers every
// hold of the run. One write stores the approval and the apply command, so a
// later delete of the approval changes nothing. When several approvals match,
// the first name counts.
func (e *Engine) held(ctx context.Context, r Run) (*Result, error) {
	approvals, err := e.store.Approvals(ctx, r.Name)
	if err != nil {
		return nil, fmt.Errorf("read the approvals of run %s: %w", r.Name, err)
	}
	i := slices.IndexFunc(approvals, func(a Approval) bool {
		return a.Run == r.Name && a.PlanDigest == r.Status.PlanDigest
	})
	if i < 0 {
		return &Result{}, nil
	}
	if _, ok, err := e.handoffSecret(ctx, r); err != nil {
		return nil, err
	} else if !ok {
		return nil, e.failReplaced(ctx, r)
	}
	r.Status.Approval = &ApprovalRecord{Name: approvals[i].Name, ApprovedBy: approvals[i].ApprovedBy}
	return nil, e.apply(ctx, r)
}

// apply gives a run its apply command. The next step starts it.
func (e *Engine) apply(ctx context.Context, r Run) error {
	r.Status.Apply = &CommandStatus{Name: commandName(r.Name, CommandApply)}
	return e.move(ctx, r, PhaseApplying, ReasonApplying, "windsor applies the plan")
}

// current returns the current run of the context, or nil when there is none or
// when it was deleted.
func (e *Engine) current(ctx context.Context, c Context, runs []Run) (*Run, error) {
	if c.Status.CurrentRun == "" {
		return nil, nil
	}
	for i := range runs {
		if runs[i].Name == c.Status.CurrentRun {
			return &runs[i], nil
		}
	}
	_, err := e.store.Run(ctx, c.Status.CurrentRun)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read run %s: %w", c.Status.CurrentRun, err)
	}
	return nil, fmt.Errorf("run %s is newer than the list of runs: %w", c.Status.CurrentRun, ErrConflict)
}

// observe acts on a new generation of the context. It makes a run for a new
// input, ends the run before it, and makes the new one current. The same write
// takes back the condition Ready of the generation before it. A change of only
// suspend or drift makes no run. The first input after a suspension always makes
// one.
func (e *Engine) observe(ctx context.Context, c Context, current *Run, runs []Run) error {
	handoff := waitsForHandoff(c)
	planned := inputApplied(c, runs)
	if current != nil {
		ended := current.Spec.Trigger == TriggerHandoff && current.Status.Phase == PhaseSuperseded
		planned = !ended && current.Spec.Input.SameAs(c.Spec)
	}
	if !handoff && planned {
		c.Status.ObservedGeneration = c.Generation
		return e.saveContext(ctx, c)
	}
	input, err := e.inputOf(ctx, c)
	if err != nil {
		return err
	}
	c.Status.Conditions = setCondition(c.Status.Conditions, Condition{
		Type: ConditionReady, Status: StatusUnknown, ObservedGeneration: c.Generation,
		LastTransitionTime: seconds(e.now()), Reason: ReasonPlanning, Message: "windsor plans the input",
	})
	if handoff {
		e.setSuspended(&c, StatusFalse, ReasonAwaitingApply, "no drift check repairs before the new handoff applied")
	}
	return e.replace(ctx, c, current, Run{
		Name: runName(c.Name, fmt.Sprintf("%s/%d", c.UID, c.Generation)),
		Spec: RunSpec{Trigger: TriggerHandoff, Input: input},
	}, runs)
}

// watchMissing returns a result while the apply command of a deleted run still
// runs.
func (e *Engine) watchMissing(ctx context.Context, run string) (*Result, error) {
	name := commandName(run, CommandApply)
	status, err := e.runner.Status(ctx, name)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("watch command %s: %w", name, err)
	case status.State == StateRunning:
		return &Result{Command: name}, nil
	}
	return nil, nil
}

// replaceMissing plans the input again when somebody deleted the current run
// before it applied. When the deleted run was a drift check or a repair, the
// next check takes its place.
func (e *Engine) replaceMissing(ctx context.Context, c Context, runs []Run) (*Result, error) {
	missing := c.Status.CurrentRun
	if c.Status.LastApplied != nil && c.Status.LastApplied.Run == missing {
		return &Result{}, nil
	}
	if inputApplied(c, runs) {
		return e.nextCheck(ctx, c, nil, runs)
	}
	input, err := e.inputOf(ctx, c)
	if err != nil {
		return nil, err
	}
	return nil, e.replace(ctx, c, nil, Run{
		Name: runName(c.Name, missing),
		Spec: RunSpec{Trigger: TriggerHandoff, RetryOf: missing, Input: input},
	}, runs)
}

// replace creates the run, supersedes the current one when it is not finished,
// and makes the new run current. Each part has no effect when an engine that
// stopped already did it. A run with no generation gets the one of the context.
func (e *Engine) replace(ctx context.Context, c Context, current *Run, r Run, runs []Run) error {
	r.Spec.Context = ContextReference{Name: c.Name, UID: c.UID, Generation: cmp.Or(r.Spec.Context.Generation, c.Generation)}
	r.Spec.Input.PreviousSecrets = previousSecrets(c, runs)
	created, err := e.store.CreateRun(ctx, r)
	if errors.Is(err, ErrExists) {
		created, err = e.store.Run(ctx, r.Name)
		if err == nil && (created.Spec.Context.UID != c.UID || created.Spec.RetryOf != r.Spec.RetryOf) {
			return fmt.Errorf("run %s exists and is for another input", r.Name)
		}
	}
	if err != nil {
		return fmt.Errorf("create run %s: %w", r.Name, err)
	}
	if current != nil && !current.Status.Phase.Finished() {
		if err := e.supersede(ctx, *current, created.Name); err != nil {
			return err
		}
	}
	c.Status.CurrentRun = created.Name
	c.Status.ObservedGeneration = c.Generation
	return e.saveContext(ctx, c)
}

// supersede ends a run that did not begin its apply. It stops the plan command
// before it stores the phase, because no later step looks at a superseded run.
func (e *Engine) supersede(ctx context.Context, r Run, by string) error {
	return e.stop(ctx, r, fmt.Sprintf("run %s replaces this run", by))
}

// stop is [Engine.supersede] with a message of its own.
func (e *Engine) stop(ctx context.Context, r Run, message string) error {
	if r.Status.Phase == PhasePlanning {
		if err := e.runner.Stop(ctx, r.Status.Plan.Name); err != nil {
			return fmt.Errorf("stop command %s: %w", r.Status.Plan.Name, err)
		}
	}
	return e.move(ctx, r, PhaseSuperseded, ReasonSuperseded, message)
}

// begin stores the name of the plan command. The next step starts it.
func (e *Engine) begin(ctx context.Context, r Run) error {
	secret, ok, err := e.handoffSecret(ctx, r)
	if err != nil {
		return err
	}
	if !ok {
		return e.failReplaced(ctx, r)
	}
	if r.Spec.Input.Secret != nil {
		names, err := secretNames(secret.Values)
		if err != nil {
			return e.move(ctx, r, PhaseFailed, ReasonPlanFailed, err.Error())
		}
		r.Status.Secrets = names
	}
	r.Status.Plan = &CommandStatus{Name: commandName(r.Name, CommandPlan)}
	return e.move(ctx, r, PhasePlanning, ReasonPlanning, "windsor plans the input")
}

// follow starts the command of a run, or looks how far it is. It starts a
// command only while the run has no UID for it, and stores the UID before the
// next step. When the engine stops between the two, the runner finds the
// command again by its name.
func (e *Engine) follow(ctx context.Context, r Run, kind CommandKind) (*Result, error) {
	command := r.command(kind)
	if command.UID == "" {
		uid, err := e.runner.Start(ctx, Command{Name: command.Name, Run: r.Name, Kind: kind})
		if err != nil {
			return nil, fmt.Errorf("start command %s: %w", command.Name, err)
		}
		command.UID = uid
		return nil, e.saveRun(ctx, r)
	}

	status, err := e.runner.Status(ctx, command.Name)
	switch {
	case errors.Is(err, ErrNotFound):
		status = Status{State: StateLost, Message: "it does not exist"}
	case err != nil:
		return nil, fmt.Errorf("watch command %s: %w", command.Name, err)
	case status.UID != command.UID:
		status = Status{State: StateLost, Message: "another command has its name"}
	}

	failed := ReasonPlanFailed
	if kind == CommandApply {
		failed = ReasonApplyFailed
	}
	switch {
	case status.State == StateRunning:
		return &Result{Command: command.Name}, nil
	case command.Outcome != nil && command.Outcome.Result == ResultSucceeded:
		return nil, e.move(ctx, r, PhaseApplied, ReasonApplied, "windsor applied the plan")
	case command.Outcome != nil:
		return nil, e.move(ctx, r, PhaseFailed, failed, command.Outcome.Error.describe())
	case status.State == StateExited:
		return nil, e.move(ctx, r, PhaseFailed, failed,
			fmt.Sprintf("command %s ended and sent no outcome: %s", command.Name, status.Message))
	case status.State == StateLost:
		return nil, e.move(ctx, r, PhaseFailed, ReasonCommandLost,
			fmt.Sprintf("command %s was lost and sent no outcome: %s", command.Name, status.Message))
	}
	return nil, fmt.Errorf("command %s has the unknown state %q", command.Name, status.State)
}

// decide ends the plan of a run that has an outcome. The context gets the names
// of the Kustomizations whose deletes nobody checked in a step of its own,
// before the rules judge the plan, so that it has them for a held run too.
func (e *Engine) decide(ctx context.Context, c Context, r Run, runs []Run) error {
	outcome := r.Status.Plan.Outcome
	if outcome.Result != ResultSucceeded {
		return e.move(ctx, r, PhaseFailed, ReasonPlanFailed, outcome.Error.describe())
	}
	data, problem, err := e.storedPlan(ctx, r)
	if err != nil {
		return err
	}
	if problem != "" {
		return e.move(ctx, r, PhaseFailed, ReasonPlanFailed, problem)
	}
	plan, err := readPlan(data)
	if err != nil {
		return e.move(ctx, r, PhaseFailed, ReasonPlanFailed, err.Error())
	}
	if _, ok, err := e.handoffSecret(ctx, r); err != nil {
		return err
	} else if !ok {
		return e.failReplaced(ctx, r)
	}

	switch r.Spec.Trigger {
	case TriggerDriftCheck:
		if problem := plan.unjudged(); problem != "" {
			return e.move(ctx, r, PhaseFailed, ReasonPlanNotJudged, problem)
		}
		return e.checked(ctx, c, r, plan)
	case TriggerRepair:
		if done, err := e.refuseRepair(ctx, c, r, plan, runs); done || err != nil {
			return err
		}
	}

	notChecked := plan.layers(func(k documentLayer) bool { return k.Deletes.Status == deletesNotChecked })
	if !slices.Equal(notChecked, c.Status.DeletesNotChecked) {
		c.Status.DeletesNotChecked = notChecked
		return e.saveContext(ctx, c)
	}

	decision := e.judge(evidence{context: c, run: r, plan: plan, runs: otherRuns(r, runs)})
	if decision.refuse != "" {
		return e.move(ctx, r, PhaseFailed, ReasonPlanNotJudged, decision.refuse)
	}
	forced := plan.layers(func(k documentLayer) bool { return k.Force })
	if len(forced) > 0 && e.forced != nil {
		if err := e.forced(ctx, r.Name, forced); err != nil {
			return fmt.Errorf("report the Kustomizations with force: %w", err)
		}
	}
	if n := len(decision.holds); n > 0 {
		r.Status.Holds = decision.holds
		return e.move(ctx, r, PhaseHeld, ReasonHeld,
			fmt.Sprintf("the plan waits for an approval, number of holds: %d. To approve it, run windsor approve %s. A newer input replaces this run", n, r.Name))
	}
	return e.apply(ctx, r)
}

// rest is what happens when the current run is finished. It plans the input
// again in a new run when that can help, and then repairs the drift that a check
// found or waits for the next check. While the newest handoff is a failed one,
// no check starts: the cluster can have a part of its input.
func (e *Engine) rest(ctx context.Context, c Context, r Run, runs []Run) (*Result, error) {
	if r.canRetry() && c.permits(r.Spec.Trigger) {
		after := e.backoff.after(retries(r, runs))
		var generation int64
		if r.Spec.Trigger != TriggerHandoff {
			generation = r.Spec.Context.Generation
		}
		if r.Spec.Trigger == TriggerDriftCheck {
			after = min(after, c.Spec.Drift.interval())
		}
		due := r.Status.FinishedAt.Add(after)
		if wait := due.Sub(e.now()); wait > 0 {
			return &Result{After: wait}, nil
		}
		again := Run{
			Name: runName(c.Name, r.Name),
			Spec: RunSpec{
				Context: ContextReference{Generation: generation},
				Trigger: r.Spec.Trigger, RetryOf: r.Name, Input: r.Spec.Input,
			},
		}
		return nil, e.replace(ctx, c, &r, again, runs)
	}
	switch {
	case r.Spec.Trigger == TriggerHandoff && r.Status.Phase == PhaseFailed && !waitsForHandoff(c):
		return &Result{}, nil
	case r.Status.Phase == PhaseChecked:
		if done, err := e.repair(ctx, c, r, runs); done || err != nil {
			return nil, err
		}
	}
	return e.nextCheck(ctx, c, &r, runs)
}

// recordApplied stores in the context what its current run applied. The drift
// that an earlier check found is then out of date.
func (e *Engine) recordApplied(ctx context.Context, c Context, r Run) error {
	applied := &LastApplied{Run: r.Name, Time: r.Status.FinishedAt}
	data, problem, err := e.storedPlan(ctx, r)
	if err != nil {
		return err
	}
	if problem == "" {
		plan, err := readPlan(data)
		if err != nil {
			return fmt.Errorf("run %s: %w", r.Name, err)
		}
		applied.Sources = plan.appliedSources()
		c.Status.Orphans = plan.Orphans
	}
	c.Status.LastApplied = applied
	c.Status.Drift = nil
	resumes := c.Status.Condition(ConditionSuspended).Reason == ReasonAwaitingApply && r.Spec.Input.SameAs(c.Spec)
	c.Status.Conditions = slices.DeleteFunc(slices.Clone(c.Status.Conditions), func(old Condition) bool {
		return old.Type == ConditionDrifted || old.Type == ConditionSuspended && resumes
	})
	return e.saveContext(ctx, c)
}

// inputOf copies the input of a context.
func (e *Engine) inputOf(ctx context.Context, c Context) (RunInput, error) {
	input := RunInput{
		ID:        c.Spec.ID,
		Blueprint: c.Spec.Blueprint,
		Prune:     c.Spec.Prune,
		Removals:  c.Spec.Removals,
		Origin:    c.Spec.Origin,
	}
	if c.Spec.Secret != "" {
		secret, err := e.store.Secret(ctx, c.Spec.Secret)
		if err != nil {
			return RunInput{}, fmt.Errorf("read the handoff Secret %s: %w", c.Spec.Secret, err)
		}
		input.Secret = &SecretReference{Name: secret.Name, UID: secret.UID}
	}
	return input, nil
}

// handoffSecret reads the handoff Secret of a run. ok is false when it is gone
// or when another Secret has its name. A run with no Secret is ok.
func (e *Engine) handoffSecret(ctx context.Context, r Run) (secret Secret, ok bool, err error) {
	want := r.Spec.Input.Secret
	if want == nil {
		return Secret{}, true, nil
	}
	secret, err = e.store.Secret(ctx, want.Name)
	switch {
	case errors.Is(err, ErrNotFound):
		return Secret{}, false, nil
	case err != nil:
		return Secret{}, false, fmt.Errorf("read the handoff Secret %s: %w", want.Name, err)
	}
	return secret, secret.UID == want.UID, nil
}

// storedPlan reads the plan document of a run. problem is why the document is
// not the one that the plan command sent, or empty.
func (e *Engine) storedPlan(ctx context.Context, r Run) (data []byte, problem string, err error) {
	data, err = e.store.Plan(ctx, r.Status.PlanRef)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, "the stored plan is gone", nil
	case err != nil:
		return nil, "", fmt.Errorf("read the plan of run %s: %w", r.Name, err)
	case digestOf(data) != r.Status.Plan.Outcome.Digest:
		return nil, "the stored plan changed after windsor wrote it", nil
	}
	return data, "", nil
}

func (e *Engine) failReplaced(ctx context.Context, r Run) error {
	return e.move(ctx, r, PhaseFailed, ReasonSecretReplaced,
		fmt.Sprintf("the handoff Secret %s of this run does not exist any more", r.Spec.Input.Secret.Name))
}

// move changes the phase of a run and stores it. The log line has the reason
// and not the message, because a message can have text from windsor in it.
func (e *Engine) move(ctx context.Context, r Run, to Phase, reason, message string) error {
	if err := r.move(to, seconds(e.now()), reason, message); err != nil {
		return err
	}
	if err := e.saveRun(ctx, r); err != nil {
		return err
	}
	e.log.InfoContext(ctx, "run changed its phase",
		"context", r.Spec.Context.Name, "run", r.Name, "phase", string(to), "reason", reason)
	return nil
}

// saveRun stores the status of a run. A run that was deleted is a conflict, so
// that the next step sees that it is gone.
func (e *Engine) saveRun(ctx context.Context, r Run) error {
	_, err := e.store.UpdateRunStatus(ctx, r)
	if errors.Is(err, ErrNotFound) {
		err = ErrConflict
	}
	if err != nil {
		return fmt.Errorf("update run %s: %w", r.Name, err)
	}
	return nil
}

func (e *Engine) saveContext(ctx context.Context, c Context) error {
	_, err := e.store.UpdateContextStatus(ctx, c)
	if errors.Is(err, ErrNotFound) {
		err = ErrConflict
	}
	if err != nil {
		return fmt.Errorf("update the context: %w", err)
	}
	return nil
}
