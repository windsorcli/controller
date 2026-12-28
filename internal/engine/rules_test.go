package engine_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/engine"
)

const fluxGroup = "kustomize.toolkit.fluxcd.io"

func object(group, kind, namespace, name string) engine.ObjectReference {
	return engine.ObjectReference{Group: group, Kind: kind, Namespace: namespace, Name: name}
}

// deleteOf returns the change of a plan that deletes the object, with the extra
// fields.
func deleteOf(o engine.ObjectReference, extra ...string) map[string]any {
	c := map[string]any{"action": "delete", "by": "flux", "kind": o.Kind, "name": o.Name}
	if o.Group != "" {
		c["group"] = o.Group
	}
	if o.Namespace != "" {
		c["namespace"] = o.Namespace
	}
	for _, field := range extra {
		c[field] = true
	}
	return c
}

// deletesOf returns an edit that sets the deletes status of the Kustomization
// dns.
func deletesOf(status string) func(map[string]any) {
	return func(d map[string]any) {
		d["kustomizations"] = []any{map[string]any{
			"name": "dns", "namespace": "system-gitops", "deletes": map[string]any{"status": status, "reason": canary},
		}}
	}
}

func withChanges(changes ...map[string]any) func(map[string]any) {
	return func(d map[string]any) { d["changes"] = append([]map[string]any{}, changes...) }
}

// blueprintOf returns a blueprint with one OCI source and the Kustomizations.
func blueprintOf(url, digest string, kustomizations ...string) json.RawMessage {
	items := []string{}
	for _, name := range kustomizations {
		items = append(items, fmt.Sprintf(`{"name":%q,"path":"dns"}`, name))
	}
	return json.RawMessage(fmt.Sprintf(`{"sources":[{"name":"core","url":%q,"digest":%q}],"kustomize":[%s]}`,
		url, digest, strings.Join(items, ",")))
}

// hand gives the context the blueprint and brings the run to rest.
func (w *world) hand(blueprint json.RawMessage, removals ...engine.ObjectReference) engine.Run {
	w.Helper()
	spec := inputSpec("v1")
	spec.Blueprint, spec.Removals = blueprint, removals
	w.write(spec)
	w.settle()
	return w.current()
}

// wantHeld wants that the run waits for an approval with these holds, in any
// order and without a look at their messages, and that windsor did not apply it.
func (w *world) wantHeld(r engine.Run, want ...engine.Hold) {
	w.Helper()
	w.wantPhase(r.Name, engine.PhaseHeld, engine.ReasonHeld)
	message := r.Status.Condition(engine.ConditionReady).Message
	if !strings.Contains(message, "windsor approve "+r.Name) {
		w.Errorf("the message %q does not say how to approve the run", message)
	}
	if r.Status.Apply != nil || slices.Contains(w.windsor.applied(), r.Name) {
		w.Error("windsor applied the held run")
	}
	describe := func(holds []engine.Hold) []string {
		var lines []string
		for _, h := range holds {
			o := engine.ObjectReference{}
			if h.Object != nil {
				o = *h.Object
			}
			lines = append(lines, fmt.Sprintf("%s %+v cascades=%t recreate=%t", h.Reason, o, h.Cascades, h.Recreate))
		}
		slices.Sort(lines)
		return lines
	}
	if got, want := describe(r.Status.Holds), describe(want); !slices.Equal(got, want) {
		w.Errorf("the holds are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, h := range r.Status.Holds {
		if h.Message == "" || strings.Contains(h.Message, canary) {
			w.Errorf("the hold %s has the message %q", h.Reason, h.Message)
		}
	}
}

func (w *world) wantRan(r engine.Run) {
	w.Helper()
	w.wantPhase(r.Name, engine.PhaseApplied, engine.ReasonApplied)
	if len(r.Status.Holds) != 0 {
		w.Errorf("the run has the holds %+v", r.Status.Holds)
	}
}

func TestDeleteRule(t *testing.T) {
	configMap := object("", "ConfigMap", "apps", "old")
	secret := object("", "Secret", "apps", "token")
	source := object("source.toolkit.fluxcd.io", "OCIRepository", "system-gitops", "core")
	namespace := object("", "Namespace", "", "apps")
	ingress := object("networking.k8s.io", "Ingress", "apps", "site")
	service := object("serving.knative.dev", "Service", "apps", "web")
	layer := object(fluxGroup, "Kustomization", "system-gitops", "old-app")
	shown := func(objects ...engine.ObjectReference) []engine.ObjectReference { return objects }
	held := func(o engine.ObjectReference) engine.Hold {
		return engine.Hold{Reason: engine.HoldDeleteNotShown, Object: &o}
	}
	cascades := func(h engine.Hold) engine.Hold { h.Cascades = true; return h }
	recreate := func(h engine.Hold) engine.Hold { h.Recreate = true; return h }

	for _, test := range []struct {
		name     string
		changes  []map[string]any
		removals []engine.ObjectReference
		want     []engine.Hold
	}{
		{"every delete is shown",
			[]map[string]any{deleteOf(configMap), deleteOf(layer, "cascades"), deleteOf(secret, "recreate")},
			shown(secret, layer, configMap), nil},
		{"a removal that the plan does not delete", nil, shown(configMap), nil},
		{"no delete is shown",
			[]map[string]any{deleteOf(configMap), deleteOf(source)}, nil,
			[]engine.Hold{held(configMap), held(source)}},
		{"one of two is shown",
			[]map[string]any{deleteOf(configMap), deleteOf(secret)}, shown(configMap),
			[]engine.Hold{held(secret)}},
		{"another group", []map[string]any{deleteOf(ingress)},
			shown(object("extensions", "Ingress", "apps", "site")), []engine.Hold{held(ingress)}},
		{"a removal with no group is of the core group", []map[string]any{deleteOf(service)},
			shown(object("", "Service", "apps", "web")), []engine.Hold{held(service)}},
		{"another kind", []map[string]any{deleteOf(configMap)},
			shown(object("", "Secret", "apps", "old")), []engine.Hold{held(configMap)}},
		{"another namespace", []map[string]any{deleteOf(configMap)},
			shown(object("", "ConfigMap", "web", "old")), []engine.Hold{held(configMap)}},
		{"another name", []map[string]any{deleteOf(configMap)},
			shown(object("", "ConfigMap", "apps", "older")), []engine.Hold{held(configMap)}},
		{"a shown Kustomization does not cover its objects",
			[]map[string]any{deleteOf(layer, "cascades"), deleteOf(configMap)}, shown(layer),
			[]engine.Hold{held(configMap)}},
		{"a delete that cascades", []map[string]any{deleteOf(namespace, "cascades")}, nil,
			[]engine.Hold{cascades(held(namespace))}},
		{"an object that windsor creates again", []map[string]any{deleteOf(secret, "recreate")}, nil,
			[]engine.Hold{recreate(held(secret))}},
		{"an unknown action of a Secret is no delete",
			[]map[string]any{{"action": "unknown", "by": "windsor", "kind": "Secret", "name": "token", "namespace": "apps"}}, nil, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := newWorld(t)
			w.windsor.act = editDocument(engine.CommandPlan, withChanges(test.changes...))
			r := w.hand(inputSpec("v1").Blueprint, test.removals...)
			if test.want == nil {
				w.wantRan(r)
				return
			}
			w.wantHeld(r, test.want...)
		})
	}
}

func TestManyDeletesFitInARun(t *testing.T) {
	const deletes, listed = 1200, 500
	var changes []map[string]any
	for i := range deletes {
		c := deleteOf(object("", "ConfigMap", "apps", fmt.Sprintf("old-%d", i)))
		if i == deletes-1 {
			c["cascades"] = true
		}
		changes = append(changes, c)
	}
	w := newWorld(t)
	w.windsor.act = editDocument(engine.CommandPlan, withChanges(changes...))
	r := w.hand(inputSpec("v1").Blueprint)
	w.wantPhase(r.Name, engine.PhaseHeld, engine.ReasonHeld)
	if n := len(r.Status.Holds); n != listed+1 {
		t.Fatalf("the run has %d holds, want %d", n, listed+1)
	}
	last := r.Status.Holds[listed]
	if last.Object != nil || !last.Cascades || !strings.Contains(last.Message, "700") {
		t.Errorf("the last hold is %+v, want one for the other 700 deletes", last)
	}
}

func TestInvalidObjectsOfAPlan(t *testing.T) {
	for name, edit := range map[string]func(map[string]any){
		"a delete with no object":  withChanges(map[string]any{"action": "delete"}),
		"a delete of a wrong name": withChanges(deleteOf(object("", "ConfigMap", "apps", "old/"+canary))),
		"a Kustomization with no namespace": func(d map[string]any) {
			d["kustomizations"] = []any{map[string]any{"name": "dns", "deletes": map[string]any{"status": "unknown"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.windsor.act = editDocument(engine.CommandPlan, edit)
			r := w.hand(inputSpec("v1").Blueprint)
			w.wantPhase(r.Name, engine.PhaseFailed, engine.ReasonPlanFailed)
			if message := r.Status.Condition(engine.ConditionReady).Message; strings.Contains(message, canary) {
				t.Errorf("the message %q has text of the document", message)
			}
		})
	}
}

func TestUnknownDeletes(t *testing.T) {
	w := newWorld(t)
	w.windsor.act = editDocument(engine.CommandPlan, deletesOf("unknown"))
	r := w.hand(inputSpec("v1").Blueprint)
	o := object(fluxGroup, "Kustomization", "system-gitops", "dns")
	w.wantHeld(r, engine.Hold{Reason: engine.HoldPlanUnknown, Object: &o})
}

func TestDeletesNotChecked(t *testing.T) {
	want := func(w *world, names ...string) {
		w.Helper()
		if got := w.context().Status.DeletesNotChecked; !slices.Equal(got, names) {
			w.Errorf("the context lists %q as not checked, want %q", got, names)
		}
	}
	t.Run("a run applies", func(t *testing.T) {
		w := newWorld(t)
		w.windsor.act = editDocument(engine.CommandPlan, deletesOf("notChecked"))
		w.wantRan(w.hand(inputSpec("v1").Blueprint))
		want(w, "dns")

		w.windsor.act = goodWindsor
		w.wantRan(w.hand(inputSpec("v2").Blueprint))
		want(w)
	})
	t.Run("a run is held", func(t *testing.T) {
		w := newWorld(t)
		configMap := object("", "ConfigMap", "apps", "old")
		w.windsor.act = editDocument(engine.CommandPlan, func(d map[string]any) {
			deletesOf("notChecked")(d)
			withChanges(deleteOf(configMap))(d)
		})
		w.wantHeld(w.hand(inputSpec("v1").Blueprint), engine.Hold{Reason: engine.HoldDeleteNotShown, Object: &configMap})
		want(w, "dns")
	})
}

func TestSourceRule(t *testing.T) {
	const url = "oci://ghcr.io/windsorcli/core:v1"
	hold := engine.Hold{Reason: engine.HoldSourceChanged}
	t.Run("another digest for the same version", func(t *testing.T) {
		w := newWorld(t)
		w.wantRan(w.hand(blueprintOf(url, digest("v1"), "dns")))
		r := w.hand(blueprintOf(url, digest("moved"), "dns"))
		w.wantHeld(r, hold)
		if message := r.Status.Holds[0].Message; !strings.Contains(message, "core") || strings.Contains(message, "ghcr.io") {
			t.Errorf("the message is %q, want the name of the source and no URL", message)
		}
		w.wantRan(w.hand(blueprintOf(url, digest("v1"), "dns", "web")))
	})
	t.Run("another digest for another version", func(t *testing.T) {
		w := newWorld(t)
		w.wantRan(w.hand(blueprintOf(url, digest("v1"), "dns")))
		w.wantRan(w.hand(blueprintOf("oci://ghcr.io/windsorcli/core:v2", digest("v2"), "dns")))
	})
	t.Run("a version from before the last applied one", func(t *testing.T) {
		w := newWorld(t)
		w.wantRan(w.hand(blueprintOf(url, digest("v1"), "dns")))
		w.pass(time.Minute)
		w.wantRan(w.hand(blueprintOf("oci://ghcr.io/windsorcli/core:v2", digest("v2"), "dns")))
		w.pass(time.Minute)
		w.wantHeld(w.hand(blueprintOf(url, digest("moved"), "dns")), hold)
	})
	t.Run("a digest that was planned and never applied", func(t *testing.T) {
		w := newWorld(t)
		w.windsor.act = failWith(engine.CommandPlan, "Internal", false)
		w.hand(blueprintOf(url, digest("v1"), "dns"))
		w.windsor.act = goodWindsor
		w.wantRan(w.hand(blueprintOf(url, digest("moved"), "dns")))
	})
	t.Run("a digest whose apply failed", func(t *testing.T) {
		w := newWorld(t)
		w.windsor.act = failWith(engine.CommandApply, "NotReady", false)
		w.hand(blueprintOf(url, digest("v1"), "dns"))
		w.windsor.act = goodWindsor
		w.wantHeld(w.hand(blueprintOf(url, digest("moved"), "dns")), hold)
	})
}

func TestEmptyInputRule(t *testing.T) {
	const url = "oci://ghcr.io/windsorcli/core:v1"
	empty := blueprintOf(url, digest("v1"))
	full := blueprintOf(url, digest("v1"), "dns")
	hold := engine.Hold{Reason: engine.HoldEmptyInput}
	layer := object(fluxGroup, "Kustomization", "system-gitops", "dns")
	deletes := editDocument(engine.CommandPlan, withChanges(deleteOf(layer, "cascades")))

	t.Run("after a run that had some", func(t *testing.T) {
		w := newWorld(t)
		w.wantRan(w.hand(full))
		w.windsor.act = deletes
		w.wantHeld(w.hand(empty, layer), hold)
	})
	t.Run("the first input", func(t *testing.T) {
		w := newWorld(t)
		w.wantRan(w.hand(empty))
	})
	t.Run("after a run that had none", func(t *testing.T) {
		w := newWorld(t)
		w.wantRan(w.hand(empty))
		w.wantRan(w.hand(blueprintOf("oci://ghcr.io/windsorcli/core:v2", digest("v2"))))
	})
	t.Run("one Kustomization stays", func(t *testing.T) {
		w := newWorld(t)
		w.wantRan(w.hand(blueprintOf(url, digest("v1"), "dns", "web")))
		w.wantRan(w.hand(full))
	})
	t.Run("after an apply that failed", func(t *testing.T) {
		w := newWorld(t)
		w.windsor.act = failWith(engine.CommandApply, "NotReady", false)
		w.hand(full)
		w.windsor.act = goodWindsor
		w.wantHeld(w.hand(empty), hold)
	})
	t.Run("somebody deleted the last applied run", func(t *testing.T) {
		w := newWorld(t)
		applied := w.hand(empty)
		w.wantRan(applied)
		w.must(w.store.DeleteRun(w.ctx, applied.Name))
		w.wantHeld(w.hand(blueprintOf("oci://ghcr.io/windsorcli/core:v2", digest("v2"))), hold)
	})
}

func TestEveryReasonIsAHold(t *testing.T) {
	const url = "oci://ghcr.io/windsorcli/core:v1"
	w := newWorld(t)
	w.wantRan(w.hand(blueprintOf(url, digest("v1"), "dns")))
	configMap := object("", "ConfigMap", "apps", "old")
	layer := object(fluxGroup, "Kustomization", "system-gitops", "dns")
	w.windsor.act = editDocument(engine.CommandPlan, func(d map[string]any) {
		deletesOf("unknown")(d)
		withChanges(deleteOf(configMap))(d)
	})
	w.wantHeld(w.hand(blueprintOf(url, digest("moved"))),
		engine.Hold{Reason: engine.HoldEmptyInput},
		engine.Hold{Reason: engine.HoldSourceChanged},
		engine.Hold{Reason: engine.HoldPlanUnknown, Object: &layer},
		engine.Hold{Reason: engine.HoldDeleteNotShown, Object: &configMap})
}

func TestForceIsReported(t *testing.T) {
	w := newWorld(t)
	w.wantRan(w.hand(inputSpec("v1").Blueprint))
	if len(w.forced) != 0 {
		t.Errorf("the engine reported %q for a plan with no force", w.forced)
	}
	w.windsor.act = editDocument(engine.CommandPlan, func(d map[string]any) {
		d["kustomizations"].([]any)[0].(map[string]any)["force"] = true
	})
	r := w.hand(inputSpec("v2").Blueprint)
	w.wantRan(r)
	if want := []string{r.Name + ": dns"}; !slices.Equal(w.forced, want) {
		t.Errorf("the engine reported %q, want %q", w.forced, want)
	}
}

func TestANewerInputReplacesAHeldDelete(t *testing.T) {
	w := newWorld(t)
	w.windsor.act = editDocument(engine.CommandPlan, withChanges(deleteOf(object("", "ConfigMap", "apps", "old"))))
	held := w.hand(inputSpec("v1").Blueprint)
	w.wantPhase(held.Name, engine.PhaseHeld, engine.ReasonHeld)
	w.windsor.act = goodWindsor
	w.wantRan(w.hand(inputSpec("v2").Blueprint))
	w.wantPhase(held.Name, engine.PhaseSuperseded, engine.ReasonSuperseded)
	if applied := w.windsor.applied(); slices.Contains(applied, held.Name) {
		t.Errorf("windsor applied the runs %q", applied)
	}
}
