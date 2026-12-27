package engine

import (
	"context"
	"errors"
	"fmt"
)

// Input implements [Exchange]. It reads everything that the command needs, then
// stores that it gave the input, and does nothing that can fail after that. When
// the engine stops in between, the command never gets its input, and the runner
// reports it as lost.
func (e *Engine) Input(ctx context.Context, ref CommandRef) (Input, error) {
	for range maxSteps {
		input, err := e.input(ctx, ref)
		if !errors.Is(err, ErrConflict) {
			return input, err
		}
	}
	return Input{}, fmt.Errorf("run %s still changes after %d tries", ref.Run, maxSteps)
}

func (e *Engine) input(ctx context.Context, ref CommandRef) (Input, error) {
	r, command, err := e.sender(ctx, ref)
	if err != nil {
		return Input{}, err
	}
	switch {
	case r.Status.Phase != phaseOf(ref.Kind):
		return Input{}, fmt.Errorf("run %s is in the phase %q: %w", r.Name, r.Status.Phase, ErrRefused)
	case !command.InputGivenAt.IsZero():
		return Input{}, fmt.Errorf("command %s already got its input: %w", command.Name, ErrRefused)
	}

	document, err := inputDocument(r, e.gitopsNamespace)
	if err != nil {
		return Input{}, fmt.Errorf("%w: %w", err, ErrRefused)
	}
	input := Input{Document: document}
	secret, ok, err := e.handoffSecret(ctx, r)
	if err != nil {
		return Input{}, err
	}
	if !ok {
		return Input{}, fmt.Errorf("the handoff Secret of run %s was replaced: %w", r.Name, ErrRefused)
	}
	input.Secrets = secret.Values
	if ref.Kind == CommandApply {
		plan, problem, err := e.storedPlan(ctx, r)
		if err != nil {
			return Input{}, err
		}
		if problem != "" {
			return Input{}, fmt.Errorf("run %s: %s: %w", r.Name, problem, ErrRefused)
		}
		input.Plan = plan
	}

	command.UID = ref.UID
	command.InputGivenAt = seconds(e.now())
	if err := e.saveRun(ctx, r); err != nil {
		return Input{}, err
	}
	return input, nil
}

// Outcome implements [Exchange]. It stores the plan document before it stores
// the outcome, so that a run with a good plan always has its document. A document
// that the engine cannot use also gives an outcome, which fails the run.
func (e *Engine) Outcome(ctx context.Context, ref CommandRef, report Report) error {
	for range maxSteps {
		if err := e.outcome(ctx, ref, report); !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return fmt.Errorf("run %s still changes after %d tries", ref.Run, maxSteps)
}

func (e *Engine) outcome(ctx context.Context, ref CommandRef, report Report) error {
	r, command, err := e.sender(ctx, ref)
	if err != nil {
		return err
	}
	switch {
	case command.Outcome != nil && command.Outcome.Digest == digestOf(report.Document):
		return nil
	case command.Outcome != nil:
		return fmt.Errorf("command %s already sent another outcome: %w", command.Name, ErrRefused)
	case command.InputGivenAt.IsZero():
		return fmt.Errorf("command %s sent an outcome and got no input: %w", command.Name, ErrRefused)
	case r.Status.Phase != phaseOf(ref.Kind):
		return fmt.Errorf("run %s is in the phase %q: %w", r.Name, r.Status.Phase, ErrRefused)
	}

	outcome, doc := readOutcome(r, ref.Kind, report)
	if ref.Kind == CommandPlan && outcome.Result == ResultSucceeded {
		var tooLarge *TooLargeError
		planRef, err := e.store.CreatePlan(ctx, r.Name, report.Document)
		switch {
		case errors.As(err, &tooLarge):
			outcome.Result = ResultFailed
			outcome.Error = &OutcomeError{Class: ClassPlanTooLarge, Message: tooLarge.Error()}
		case errors.Is(err, ErrExists):
			return fmt.Errorf("run %s already has another plan: %w", r.Name, ErrRefused)
		case err != nil:
			return fmt.Errorf("store the plan of run %s: %w", r.Name, err)
		default:
			r.Status.PlanRef = planRef
			r.Status.PlanDigest = doc.PlanDigest
			r.Status.Changes = doc.counts()
		}
	}
	command.Outcome = &outcome
	return e.saveRun(ctx, r)
}

// sender returns the run and the command that sent a request. It refuses a
// request from any command that the engine did not start.
func (e *Engine) sender(ctx context.Context, ref CommandRef) (Run, *CommandStatus, error) {
	r, err := e.store.Run(ctx, ref.Run)
	if errors.Is(err, ErrNotFound) {
		return Run{}, nil, fmt.Errorf("run %s does not exist: %w", ref.Run, ErrRefused)
	}
	if err != nil {
		return Run{}, nil, fmt.Errorf("read run %s: %w", ref.Run, err)
	}
	command := r.command(ref.Kind)
	if command == nil || ref.UID == "" || (command.UID != "" && command.UID != ref.UID) {
		return Run{}, nil, fmt.Errorf("run %s did not start this %s command: %w", r.Name, ref.Kind, ErrRefused)
	}
	return r, command, nil
}

// phaseOf returns the phase in which a run has a command of the kind.
func phaseOf(kind CommandKind) Phase {
	if kind == CommandApply {
		return PhaseApplying
	}
	return PhasePlanning
}
