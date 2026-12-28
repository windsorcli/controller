package engine

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// evidence is what the rules decide from.
type evidence struct {
	context Context
	run     Run
	plan    document
	// runs are the other runs of the same context.
	runs []Run
}

// verdict is what happens to a run with a good plan. The zero value applies the
// plan.
type verdict struct {
	// refuse is why no rule can judge the plan. It fails the run.
	refuse string
	// holds are the reasons to wait for an approval.
	holds []Hold
}

// maxDeleteHolds is the largest number of deletes that a run lists as holds, so
// that a run with very many deletes stays below the size limit of an object.
const maxDeleteHolds = 500

// judge decides if a good plan may be applied. It returns every reason to hold
// the run, and refuses a plan that no rule covers. The messages of the holds
// have only the names and digests of the input, whose format the store checked,
// and no text of windsor.
func judge(e evidence) verdict {
	refuse := func(format string, args ...any) verdict {
		return verdict{refuse: fmt.Sprintf(format, args...)}
	}
	if t := e.run.Spec.Trigger; t != TriggerHandoff && t != TriggerRepair {
		return refuse("no rule judges a plan with the trigger %s", t)
	}
	if problem := e.plan.unjudged(); problem != "" {
		return refuse("%s", problem)
	}
	input, err := readBlueprint(e.run.Spec.Input.Blueprint)
	if err != nil {
		return refuse("%s", err)
	}
	changed, err := e.changedSources(input)
	if err != nil {
		return refuse("%s", err)
	}
	emptied, err := e.emptied(input)
	if err != nil {
		return refuse("%s", err)
	}
	return verdict{holds: slices.Concat(emptied, changed, e.tooManyChanges(), e.unknownDeletes(), e.deletesNotShown())}
}

// unjudged says why no rule covers the plan, or is empty.
func (d document) unjudged() string {
	for _, c := range d.Changes {
		switch c.Action {
		case actionCreate, actionChange, actionDelete, actionUnknown:
		default:
			return "the plan has a change with an unknown action"
		}
	}
	for _, k := range d.Kustomizations {
		switch k.Deletes.Status {
		case deletesKnown, deletesUnknown, deletesNotChecked:
		default:
			return "the plan has a Kustomization with an unknown status of its deletes"
		}
	}
	return ""
}

// tooManyChanges holds a repair that writes more objects than the context
// permits.
func (e evidence) tooManyChanges() []Hold {
	if e.run.Spec.Trigger != TriggerRepair {
		return nil
	}
	n, limit := e.plan.counts(), e.context.Spec.Drift.maxChanges()
	if n.Create+n.Change <= limit {
		return nil
	}
	return []Hold{{
		Reason:  HoldTooManyChanges,
		Message: fmt.Sprintf("the repair changes %d objects, and the limit is %d", n.Create+n.Change, limit),
	}}
}

// deletesNotShown holds each delete whose object is not in the removals of the
// input. An entry covers one object: the entry of a Kustomization does not cover
// the objects that Flux deletes with it.
func (e evidence) deletesNotShown() []Hold {
	shown := make(map[ObjectReference]bool, len(e.run.Spec.Input.Removals))
	for _, object := range e.run.Spec.Input.Removals {
		shown[object] = true
	}
	var holds []Hold
	var more int
	var rest Hold
	for _, c := range e.plan.Changes {
		if c.Action != actionDelete || shown[c.ObjectReference] {
			continue
		}
		if len(holds) == maxDeleteHolds {
			more++
			rest.Cascades = rest.Cascades || c.Cascades
			rest.Recreate = rest.Recreate || c.Recreate
			continue
		}
		object := c.ObjectReference
		holds = append(holds, Hold{
			Reason: HoldDeleteNotShown, Message: "windsor did not show this delete to a user",
			Object: &object, Cascades: c.Cascades, Recreate: c.Recreate,
		})
	}
	if more > 0 {
		rest.Reason = HoldDeleteNotShown
		rest.Message = fmt.Sprintf("windsor did not show %d more deletes to a user; the stored plan lists them", more)
		holds = append(holds, rest)
	}
	return holds
}

// unknownDeletes holds each Kustomization whose deletes windsor could not find
// out.
func (e evidence) unknownDeletes() []Hold {
	var holds []Hold
	for _, k := range e.plan.Kustomizations {
		if k.Deletes.Status == deletesUnknown {
			holds = append(holds, Hold{
				Reason: HoldPlanUnknown, Message: "the plan does not know what this Kustomization deletes", Object: k.object(),
			})
		}
	}
	return holds
}

// changedSources holds each source that has another digest than an earlier run
// applied for the same URL and version. The message has no URL, because a URL
// can have a password in it.
func (e evidence) changedSources(input blueprint) ([]Hold, error) {
	var holds []Hold
	for _, s := range input.Sources {
		earlier, err := e.earlierDigests(s)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(earlier, func(digest string) bool { return digest != s.Digest })
		if i < 0 {
			continue
		}
		holds = append(holds, Hold{
			Reason: HoldSourceChanged,
			Message: fmt.Sprintf("the source %s has the digest %s, and an earlier run applied %s for the same version",
				s.Name, cmp.Or(s.Digest, "(none)"), cmp.Or(earlier[i], "(none)")),
		})
	}
	return holds, nil
}

// emptied holds an input with no Kustomizations when the last applied run, or a
// later run that started an apply, had some. It also holds when nobody can tell,
// because somebody deleted the last applied run.
func (e evidence) emptied(input blueprint) ([]Hold, error) {
	if len(input.Kustomize) > 0 {
		return nil, nil
	}
	hold := []Hold{{
		Reason: HoldEmptyInput, Message: "the input has no Kustomizations, and an earlier run applied some",
	}}
	last := e.context.Status.LastApplied
	for _, r := range e.started() {
		earlier, err := readBlueprint(r.Spec.Input.Blueprint)
		if err != nil {
			return nil, err
		}
		if len(earlier.Kustomize) > 0 {
			return hold, nil
		}
		if last != nil && last.Run == r.Name {
			return nil, nil
		}
	}
	if last == nil {
		return nil, nil
	}
	return hold, nil
}

// started returns the runs that started an apply, the newest first.
func (e evidence) started() []Run {
	started := slices.DeleteFunc(slices.Clone(e.runs), func(r Run) bool { return r.Status.Apply == nil })
	slices.SortFunc(started, func(a, b Run) int {
		return cmp.Or(
			b.Status.StartedAt.Compare(a.Status.StartedAt),
			cmp.Compare(b.Spec.Context.Generation, a.Spec.Context.Generation),
		)
	})
	return started
}

// earlierDigests returns the digests that two earlier runs had for the version of
// the source: the newest run that started an apply with this version, and the
// last applied run.
func (e evidence) earlierDigests(s blueprintSource) ([]string, error) {
	var digests []string
	for _, r := range e.started() {
		last := e.context.Status.LastApplied
		if len(digests) > 0 && (last == nil || last.Run != r.Name) {
			continue
		}
		input, err := readBlueprint(r.Spec.Input.Blueprint)
		if err != nil {
			return nil, err
		}
		for _, old := range input.Sources {
			if old.URL == s.URL && old.version() == s.version() {
				digests = append(digests, old.Digest)
			}
		}
	}
	return digests, nil
}

// blueprint has the fields of a blueprint that the rules read.
type blueprint struct {
	Sources   []blueprintSource `json:"sources"`
	Kustomize []json.RawMessage `json:"kustomize"`
}

type blueprintSource struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Digest string `json:"digest"`
	// Ref is nil when the URL has the version.
	Ref *blueprintRef `json:"ref"`
}

// version returns the part of the version that is not in the URL.
func (s blueprintSource) version() blueprintRef {
	if s.Ref == nil {
		return blueprintRef{}
	}
	return *s.Ref
}

type blueprintRef struct {
	Branch string `json:"branch"`
	Tag    string `json:"tag"`
	SemVer string `json:"semver"`
	Name   string `json:"name"`
	Commit string `json:"commit"`
}

func readBlueprint(data []byte) (blueprint, error) {
	var b blueprint
	if err := json.Unmarshal(data, &b); err != nil {
		return blueprint{}, errors.New("the blueprint is not valid")
	}
	return b, nil
}
