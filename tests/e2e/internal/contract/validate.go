package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Validate checks an outcome document against each rule of the contract that
// the document alone can show, and returns every violation. It refuses an
// unknown field, which a reader of the document must ignore.
func Validate(data []byte) error {
	var doc Document
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&doc); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	c := &checker{}
	c.document(doc, fields)
	return errors.Join(c.errs...)
}

type checker struct{ errs []error }

func (c *checker) check(ok bool, format string, args ...any) {
	if !ok {
		c.errs = append(c.errs, fmt.Errorf(format, args...))
	}
}

func (c *checker) oneOf(field, value string, values ...string) {
	c.check(slices.Contains(values, value), "%s is %q, and must be one of %s", field, value, strings.Join(values, ", "))
}

func (c *checker) digest(field, value string) {
	c.check(digestPattern.MatchString(value), "%s is %q, which is not a digest", field, value)
}

// planFields are the fields that a failed plan must not have.
var planFields = []string{"planDigest", "changes", "counts", "kustomizations", "orphans"}

func (c *checker) document(doc Document, fields map[string]json.RawMessage) {
	has := func(name string) bool {
		value, ok := fields[name]
		return ok && string(value) != "null"
	}

	c.check(doc.SchemaVersion == SchemaVersion, "schemaVersion is %d", doc.SchemaVersion)
	c.oneOf("command", doc.Command, CommandPlan, CommandApply)
	c.oneOf("result", doc.Result, ResultSucceeded, ResultFailed)
	c.check(doc.WindsorVersion != "", "windsorVersion is empty")
	started, startErr := time.Parse(time.RFC3339, doc.StartedAt)
	finished, finishErr := time.Parse(time.RFC3339, doc.FinishedAt)
	c.check(startErr == nil && finishErr == nil && !finished.Before(started),
		"startedAt %q and finishedAt %q are not two times in order", doc.StartedAt, doc.FinishedAt)

	failed := doc.Result == ResultFailed
	c.check(has("error") == failed, "result is %s, and error is present: %t", doc.Result, has("error"))
	c.check(has("clusterChanged") == (doc.Command == CommandApply),
		"command is %s, and clusterChanged is present: %t", doc.Command, has("clusterChanged"))
	if doc.Error != nil {
		c.failure(doc)
	}

	full := append([]string{"context", "inputDigest", "sources"}, planFields...)
	present := 0
	for _, name := range full {
		if has(name) {
			present++
		}
	}
	switch {
	case !failed:
		c.check(present == len(full), "a good %s must have %s", doc.Command, strings.Join(full, ", "))
	case doc.Command == CommandPlan:
		for _, name := range planFields {
			c.check(!has(name), "a failed plan must not have %s", name)
		}
		return
	default:
		c.check(present == 0 || present == len(full), "a failed apply must have all or none of %s", strings.Join(full, ", "))
	}
	if present == len(full) {
		c.body(doc)
	}
}

func (c *checker) failure(doc Document) {
	c.check(doc.Error.Class != "" && doc.Error.Message != "", "error must have a class and a message")
	if class, ok := Classes[doc.Error.Class]; ok {
		c.check(slices.Contains(class.Commands, doc.Command), "%s has the class %s", doc.Command, doc.Error.Class)
		c.check(doc.Error.Retryable == class.Retryable, "%s has retryable %t", doc.Error.Class, doc.Error.Retryable)
	}
	if o := doc.Error.Object; o != nil {
		c.check(o.Kind != "" && o.Name != "", "error.object must have a kind and a name")
	}
	if doc.ClusterChanged != nil && doc.Error.Class == PlanDiffers {
		c.check(!*doc.ClusterChanged, "PlanDiffers has clusterChanged true")
	}
}

func (c *checker) body(doc Document) {
	c.check(doc.Context.Name != "" && doc.Context.ID != "", "context must have a name and an ID")
	c.digest("inputDigest", doc.InputDigest)
	c.digest("planDigest", doc.PlanDigest)
	want, err := PlanDigest(doc)
	c.check(err == nil && doc.PlanDigest == want, "planDigest is %s, and the contents give %s", doc.PlanDigest, want)

	for _, s := range doc.Sources {
		c.oneOf("the type of source "+s.Name, s.Type, SourceOCI, SourceGit)
		c.check(s.Name != "" && s.URL != "", "a source must have a name and a URL")
		if s.Type == SourceOCI {
			c.digest("the digest of source "+s.Name, s.Digest)
		}
	}

	known := map[string]string{}
	for _, k := range doc.Kustomizations {
		known[k.Name] = k.Deletes.Status
		c.kustomization(k, doc)
	}
	c.check(slices.IsSortedFunc(doc.Changes, CompareChanges), "changes are not in order")
	c.check(*doc.Counts == Count(doc.Changes), "counts do not match changes")
	for _, change := range doc.Changes {
		c.change(change, doc.Command, known)
	}
	for _, o := range doc.Orphans {
		c.check(o.Name != "" && o.Namespace != "", "an orphan must have a name and a namespace")
		_, listed := known[o.Name]
		c.check(!listed, "orphan %s is also in kustomizations", o.Name)
	}
}

func (c *checker) kustomization(k Kustomization, doc Document) {
	c.check(k.Name != "" && k.Namespace != "", "a Kustomization must have a name and a namespace")
	c.oneOf("deletes.status of "+k.Name, k.Deletes.Status, DeletesKnown, DeletesUnknown, DeletesNotChecked)
	c.check((k.Deletes.Reason == "") == (k.Deletes.Status == DeletesKnown),
		"%s has the status %s with the reason %q", k.Name, k.Deletes.Status, k.Deletes.Reason)
	if k.InventoryDigest != "" {
		c.digest("inventoryDigest of "+k.Name, k.InventoryDigest)
		c.check(k.Deletes.Status != DeletesNotChecked, "%s is notChecked and has an inventoryDigest", k.Name)
		c.check(k.Deletes.Reason != ReasonInventoryMissing, "%s is InventoryMissing and has an inventoryDigest", k.Name)
	}

	removed := slices.ContainsFunc(doc.Changes, func(change Change) bool {
		return change.By == ByWindsor && change.Action == ActionDelete && change.Kind == "Kustomization" &&
			change.Name == k.Name && change.Namespace == k.Namespace
	})
	wantHealth := doc.Command == CommandApply && !removed
	c.check((k.Health != nil) == wantHealth, "%s has health: %t", k.Name, k.Health != nil)
	if k.Health != nil {
		c.oneOf("health.ready of "+k.Name, k.Health.Ready, "True", "False", "Unknown")
		c.check(k.Health.Reason != "", "the health of %s has no reason", k.Name)
		c.check(doc.Result == ResultFailed || k.Health.Ready == "True", "the apply is good, and %s is not ready", k.Name)
	}
}

func (c *checker) change(change Change, command string, known map[string]string) {
	id := change.Kind + "/" + change.Name
	c.oneOf("the action of "+id, change.Action, ActionCreate, ActionChange, ActionDelete, ActionUnknown)
	c.oneOf("by of "+id, change.By, ByWindsor, ByFlux)
	c.check(change.Kind != "" && change.Name != "", "a change must have a kind and a name")
	c.check((change.Kustomization != "") == (change.By == ByFlux), "%s is by %s with the Kustomization %q", id, change.By, change.Kustomization)
	c.check((change.Applied != nil) == (change.By == ByWindsor && command == CommandApply),
		"%s by %s has applied: %t", id, change.By, change.Applied != nil)
	c.check(!change.Recreate || change.Action == ActionDelete, "%s has recreate and the action %s", id, change.Action)
	c.check(change.Cascades == Cascades(change), "%s has cascades %t", id, change.Cascades)
	if change.By == ByFlux {
		c.check(change.Action == ActionDelete, "Flux has the action %s for %s", change.Action, id)
		c.check(known[change.Kustomization] == DeletesKnown, "Kustomization %q of %s must be listed with known deletes", change.Kustomization, id)
	}
}
