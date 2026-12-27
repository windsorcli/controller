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

// judge decides if a good plan may be applied. No rule for a hold exists yet, so
// it refuses each plan that such a rule has to look at. A rule for a hold
// replaces the refusal of the same case here and returns a [Hold] in the
// verdict.
func judge(e evidence) verdict {
	refuse := func(format string, args ...any) verdict {
		return verdict{refuse: fmt.Sprintf(format, args...)}
	}
	if e.run.Spec.Trigger != TriggerHandoff {
		return refuse("this version cannot judge a plan with the trigger %s", e.run.Spec.Trigger)
	}
	for _, c := range e.plan.Changes {
		switch c.Action {
		case actionCreate, actionChange, actionUnknown:
		case actionDelete:
			return refuse("the plan has %d deletes, and this version cannot judge a delete", e.plan.counts().Delete)
		default:
			return refuse("the plan has a change with an unknown action")
		}
	}
	for _, k := range e.plan.Kustomizations {
		if k.Deletes.Status != deletesKnown {
			return refuse("the plan does not know the deletes of a Kustomization")
		}
	}
	input, err := readBlueprint(e.run.Spec.Input.Blueprint)
	if err != nil {
		return refuse("%s", err)
	}
	if len(input.Kustomize) == 0 && e.context.Status.LastApplied != nil {
		return refuse("the input has no Kustomizations, and an earlier run applied some")
	}
	for _, s := range input.Sources {
		earlier, err := e.earlierDigests(s)
		if err != nil {
			return refuse("%s", err)
		}
		if slices.ContainsFunc(earlier, func(digest string) bool { return digest != s.Digest }) {
			return refuse("the source %s has another digest than an earlier run applied for the same version", s.Name)
		}
	}
	return verdict{}
}

// earlierDigests returns the digests that two earlier runs had for the version of
// the source: the newest run that started an apply with this version, and the
// last applied run.
func (e evidence) earlierDigests(s blueprintSource) ([]string, error) {
	started := slices.DeleteFunc(slices.Clone(e.runs), func(r Run) bool { return r.Status.Apply == nil })
	slices.SortFunc(started, func(a, b Run) int {
		return cmp.Or(
			b.Status.StartedAt.Compare(a.Status.StartedAt),
			cmp.Compare(b.Spec.Context.Generation, a.Spec.Context.Generation),
		)
	})
	var digests []string
	for _, r := range started {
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
