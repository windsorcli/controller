package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

// maxRunName leaves space for "-apply" in a name of 63 characters, which is the
// limit for a value of a Kubernetes label.
const maxRunName = 57

// runName returns the name of the run of a context for a cause: a generation, or
// the run that it plans again. The same cause always gives the same name, so an
// engine that stopped after it created the run finds that run.
func runName(contextName, cause string) string {
	sum := sha256.Sum256([]byte(cause))
	suffix := "-" + hex.EncodeToString(sum[:])[:10]
	prefix := strings.ReplaceAll(contextName, ".", "-")
	if len(prefix) > maxRunName-len(suffix) {
		prefix = strings.TrimRight(prefix[:maxRunName-len(suffix)], "-")
	}
	return prefix + suffix
}

func commandName(run string, kind CommandKind) string {
	return run + "-" + string(kind)
}

// command returns the command of the kind, or nil when the run has none yet.
func (r *Run) command(kind CommandKind) *CommandStatus {
	switch kind {
	case CommandPlan:
		return r.Status.Plan
	case CommandApply:
		return r.Status.Apply
	}
	return nil
}

// sameAs is true when a run with the spec would have the same input. The names
// of earlier Secrets are not part of the comparison, because the engine adds
// them.
func (i RunInput) sameAs(s ContextSpec) bool {
	secret := ""
	if i.Secret != nil {
		secret = i.Secret.Name
	}
	return i.ID == s.ID &&
		bytes.Equal(i.Blueprint, s.Blueprint) &&
		secret == s.Secret &&
		i.Prune == s.Prune &&
		slices.Equal(i.Removals, s.Removals) &&
		(i.Origin == nil) == (s.Origin == nil) && (i.Origin == nil || *i.Origin == *s.Origin)
}

// canRetry is true when the same input can succeed in a new run. A command that
// ended with no outcome, such as one that reached a limit of time or memory, can
// not: it would reach the limit again.
func (r Run) canRetry() bool {
	if r.Status.Phase != PhaseFailed {
		return false
	}
	if r.Status.Condition(ConditionReady).Reason == ReasonCommandLost {
		return true
	}
	last := r.Status.Plan
	if r.Status.Apply != nil {
		last = r.Status.Apply
	}
	if last == nil || last.Outcome == nil || last.Outcome.Error == nil {
		return false
	}
	return last.Outcome.Error.Retryable || last.Outcome.Error.Class == ClassPlanDiffers
}

// retries returns how many runs in the list the run plans again, directly or
// through another run.
func retries(r Run, runs []Run) int {
	n := 0
	for r.Spec.RetryOf != "" && n < len(runs) {
		i := slices.IndexFunc(runs, func(other Run) bool { return other.Name == r.Spec.RetryOf })
		if i < 0 {
			break
		}
		r = runs[i]
		n++
	}
	return n
}

// previousSecrets returns the Secrets that windsor may delete in a new run: those
// of the last applied run, and those of each later run that started an apply.
// Such an apply can have failed after it wrote a Secret, or before it deleted
// one.
func previousSecrets(c Context, runs []Run) []ObjectName {
	runs = otherRuns(Run{Spec: RunSpec{Context: ContextReference{UID: c.UID}}}, runs)
	var last Run
	if c.Status.LastApplied != nil {
		for _, r := range runs {
			if r.Name == c.Status.LastApplied.Run {
				last = r
			}
		}
	}
	var names []ObjectName
	for _, r := range runs {
		switch {
		case r.Name == last.Name:
			names = append(names, r.Status.Secrets...)
		case r.Status.Apply != nil && !r.Status.FinishedAt.Before(last.Status.FinishedAt):
			names = append(names, r.Status.Secrets...)
			names = append(names, r.Spec.Input.PreviousSecrets...)
		}
	}
	return sortedNames(names)
}

// otherRuns returns the other runs of the context with the same UID.
func otherRuns(r Run, runs []Run) []Run {
	return slices.DeleteFunc(slices.Clone(runs), func(other Run) bool {
		return other.Name == r.Name || other.Spec.Context.UID != r.Spec.Context.UID
	})
}

// describe returns the class and the message of an error.
func (o *OutcomeError) describe() string {
	switch {
	case o == nil:
		return "windsor reported no error"
	case o.Message == "":
		return o.Class
	}
	return o.Class + ": " + o.Message
}
