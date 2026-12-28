package engine

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

// schemaVersion is the version of the input and outcome documents that the
// engine writes and reads.
const schemaVersion = 1

const (
	// ResultSucceeded is the result of a good command.
	ResultSucceeded = "Succeeded"
	// ResultFailed is the result of a command that reports an error.
	ResultFailed = "Failed"
)

const (
	// ClassPlanDiffers is the error of an apply that found another plan than the
	// one it got. It changed nothing in the cluster.
	ClassPlanDiffers = "PlanDiffers"
	// ClassOutcomeInvalid is the error that the engine stores for a document that
	// it cannot use.
	ClassOutcomeInvalid = "OutcomeInvalid"
	// ClassPlanTooLarge is the error that the engine stores for a plan above the
	// limit of the store.
	ClassPlanTooLarge = "PlanTooLarge"
)

const (
	actionCreate  = "create"
	actionChange  = "change"
	actionDelete  = "delete"
	actionUnknown = "unknown"

	deletesKnown      = "known"
	deletesUnknown    = "unknown"
	deletesNotChecked = "notChecked"
)

// document has the fields of an outcome document that the engine reads. It
// ignores each other field, so that a later windsor can add one.
type document struct {
	SchemaVersion  int              `json:"schemaVersion"`
	Command        CommandKind      `json:"command"`
	WindsorVersion string           `json:"windsorVersion"`
	StartedAt      time.Time        `json:"startedAt"`
	FinishedAt     time.Time        `json:"finishedAt"`
	Result         string           `json:"result"`
	Error          *documentError   `json:"error"`
	ClusterChanged *bool            `json:"clusterChanged"`
	Context        *documentContext `json:"context"`
	PlanDigest     string           `json:"planDigest"`
	Sources        []documentSource `json:"sources"`
	Changes        []documentChange `json:"changes"`
	Kustomizations []documentLayer  `json:"kustomizations"`
	Orphans        []ObjectName     `json:"orphans"`
}

type documentContext struct {
	Name string `json:"name"`
	ID   string `json:"id"`
}

type documentError struct {
	Class     string           `json:"class"`
	Message   string           `json:"message"`
	Retryable bool             `json:"retryable"`
	Object    *ObjectReference `json:"object"`
}

type documentSource struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Digest string `json:"digest"`
	Ref    string `json:"ref"`
}

type documentChange struct {
	Action string `json:"action"`
	ObjectReference
	Recreate bool `json:"recreate"`
	Cascades bool `json:"cascades"`
}

// documentLayer is a Kustomization of the blueprint or of the cluster.
type documentLayer struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Deletes   struct {
		Status string `json:"status"`
	} `json:"deletes"`
	// Force is true when Flux can delete and create objects again in this run.
	Force bool `json:"force"`
}

func (l documentLayer) object() *ObjectReference {
	return &ObjectReference{
		Group: "kustomize.toolkit.fluxcd.io", Kind: "Kustomization", Namespace: l.Namespace, Name: l.Name,
	}
}

var (
	digestPattern  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	versionPattern = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]{0,63}$`)
	groupPattern   = regexp.MustCompile(`^([a-z0-9]([-a-z0-9.]*[a-z0-9])?)?$`)
	kindPattern    = regexp.MustCompile(`^[A-Za-z][-A-Za-z0-9]{0,62}$`)
	nsPattern      = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]*[a-z0-9])?)?$`)
	namePattern    = regexp.MustCompile(`^[^*/%]{1,253}$`)
	classPattern   = regexp.MustCompile(`^[A-Za-z][0-9A-Za-z]{0,63}$`)
)

// digestOf returns the digest of the bytes.
func digestOf(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// readOutcome reads the document that a command of the run sent, and returns
// the part that the run keeps. It reads schemaVersion first, because the other
// fields can have another meaning in another version. A document that the engine
// cannot use gives a failed outcome of the class [ClassOutcomeInvalid]. Its
// message has no other content of the document than versions, because the
// document can be anything.
func readOutcome(r Run, kind CommandKind, report Report) (Outcome, document) {
	outcome := Outcome{Digest: digestOf(report.Document), Result: ResultFailed}
	invalid := func(format string, args ...any) (Outcome, document) {
		outcome.Result = ResultFailed
		outcome.Error = &OutcomeError{Class: ClassOutcomeInvalid, Message: fmt.Sprintf(format, args...)}
		return outcome, document{}
	}

	var head struct {
		SchemaVersion  *int   `json:"schemaVersion"`
		WindsorVersion string `json:"windsorVersion"`
	}
	if err := json.Unmarshal(report.Document, &head); err != nil || head.SchemaVersion == nil {
		return invalid("the outcome is not a JSON document with a schemaVersion")
	}
	if versionPattern.MatchString(head.WindsorVersion) {
		outcome.WindsorVersion = head.WindsorVersion
	}
	if *head.SchemaVersion != schemaVersion {
		return invalid("windsor %s wrote an outcome with the schemaVersion %d, and this controller reads the schemaVersion %d",
			cmp.Or(outcome.WindsorVersion, "(unknown version)"), *head.SchemaVersion, schemaVersion)
	}

	var doc document
	if err := json.Unmarshal(report.Document, &doc); err != nil {
		return invalid("the outcome has a field with a wrong type")
	}
	if problem := doc.problem(r, kind, report.ExitCode); problem != "" {
		return invalid("%s", problem)
	}
	outcome.Result = doc.Result
	outcome.ClusterChanged = doc.ClusterChanged
	outcome.StartedAt = seconds(doc.StartedAt)
	outcome.FinishedAt = seconds(doc.FinishedAt)
	if doc.Error != nil {
		outcome.Error = &OutcomeError{
			Class:     doc.Error.Class,
			Message:   shorten(doc.Error.Message),
			Retryable: doc.Error.Retryable,
			Object:    doc.Error.Object.valid(),
		}
	}
	return outcome, doc
}

// valid returns the reference, or nil when it is not a name that Kubernetes
// permits. The API refuses such a name, and the run could not store its outcome.
func (o *ObjectReference) valid() *ObjectReference {
	if o == nil || len(o.Group) > 253 || len(o.Namespace) > 63 ||
		!groupPattern.MatchString(o.Group) || !kindPattern.MatchString(o.Kind) ||
		!nsPattern.MatchString(o.Namespace) || !namePattern.MatchString(o.Name) {
		return nil
	}
	return o
}

// maxMessage is the number of bytes of a message that a run keeps.
const maxMessage = 4096

func shorten(message string) string {
	if len(message) <= maxMessage {
		return message
	}
	return strings.ToValidUTF8(message[:maxMessage], "") + "..."
}

// problem returns why the engine cannot use the document for a command of the
// run, or an empty text.
func (d document) problem(r Run, kind CommandKind, exitCode int) string {
	switch {
	case d.Command != kind:
		return fmt.Sprintf("the outcome is not from the command %s", kind)
	case d.Result == ResultSucceeded && exitCode == 0:
		return d.goodProblem(r, kind)
	case d.Result == ResultFailed && exitCode == 1:
		if d.Error == nil || !classPattern.MatchString(d.Error.Class) {
			return "the outcome is Failed and has no error with a class"
		}
		return ""
	case d.Result == ResultSucceeded || d.Result == ResultFailed:
		return fmt.Sprintf("the outcome is %s, and the exit code is %d", d.Result, exitCode)
	}
	return "the outcome has an unknown result"
}

func (d document) goodProblem(r Run, kind CommandKind) string {
	switch {
	case d.Error != nil:
		return "the outcome is Succeeded and has an error"
	case d.Context == nil || d.Context.Name != r.Spec.Context.Name || d.Context.ID != r.Spec.Input.ID:
		return "the outcome is for another context"
	case !digestPattern.MatchString(d.PlanDigest):
		return "the outcome has no planDigest"
	case d.Sources == nil || d.Changes == nil || d.Kustomizations == nil || d.Orphans == nil:
		return "the outcome has no sources, changes, kustomizations, or orphans"
	case kind == CommandApply && d.PlanDigest != r.Status.PlanDigest:
		return "the apply reports another planDigest than the plan of the run"
	case kind == CommandPlan:
		return d.listProblem()
	}
	return ""
}

// listProblem returns why a context or a run cannot store an entry of a plan, or
// an empty text. The API refuses such an entry, so the context could never store
// what the run applied, and the run could never store its holds. An apply needs
// no check, because the engine takes the lists from the plan.
func (d document) listProblem() string {
	names := make(map[string]bool, len(d.Sources))
	for _, s := range d.Sources {
		switch {
		case s.Name == "" || s.URL == "":
			return "the outcome has a source with no name or no URL"
		case names[s.Name]:
			return "the outcome has two sources with the same name"
		case s.Digest != "" && !digestPattern.MatchString(s.Digest):
			return "the outcome has a source with a digest that is not valid"
		}
		names[s.Name] = true
	}
	if slices.ContainsFunc(d.Orphans, ObjectName.invalid) {
		return "the outcome has an orphan with a name or a namespace that is not valid"
	}
	for _, c := range d.Changes {
		if c.Action == actionDelete && c.valid() == nil {
			return "the outcome has a delete of an object that is not valid"
		}
	}
	for _, k := range d.Kustomizations {
		if k.Namespace == "" || k.object().valid() == nil {
			return "the outcome has a Kustomization with a name or a namespace that is not valid"
		}
	}
	return ""
}

// layers returns the sorted names of the Kustomizations that match.
func (d document) layers(match func(documentLayer) bool) []string {
	var names []string
	for _, k := range d.Kustomizations {
		if match(k) {
			names = append(names, k.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// invalid is true when the API refuses the name because of its length.
func (n ObjectName) invalid() bool {
	return n.Namespace == "" || len(n.Namespace) > 63 || n.Name == "" || len(n.Name) > 253
}

// readPlan reads a plan document that the store returned.
func readPlan(data []byte) (document, error) {
	var doc document
	if err := json.Unmarshal(data, &doc); err != nil {
		return document{}, errors.New("the stored plan is not a plan document")
	}
	return doc, nil
}

// counts returns the numbers of changes. A change with an action that the engine
// does not know counts as unknown.
func (d document) counts() *ChangeCounts {
	var n ChangeCounts
	add := func(count *int32) {
		if *count < math.MaxInt32 {
			*count++
		}
	}
	for _, c := range d.Changes {
		switch c.Action {
		case actionCreate:
			add(&n.Create)
		case actionChange:
			add(&n.Change)
		case actionDelete:
			add(&n.Delete)
		default:
			add(&n.Unknown)
		}
	}
	return &n
}

func (d document) appliedSources() []AppliedSource {
	sources := make([]AppliedSource, 0, len(d.Sources))
	for _, s := range d.Sources {
		sources = append(sources, AppliedSource(s))
	}
	return sources
}

// inputDocument returns the content of input.json for a run.
func inputDocument(r Run, gitopsNamespace string) ([]byte, error) {
	type inputContext struct {
		Name            string `json:"name"`
		ID              string `json:"id"`
		GitopsNamespace string `json:"gitopsNamespace,omitempty"`
	}
	data, err := json.Marshal(struct {
		SchemaVersion   int             `json:"schemaVersion"`
		Context         inputContext    `json:"context"`
		Prune           bool            `json:"prune"`
		Blueprint       json.RawMessage `json:"blueprint"`
		PreviousSecrets []ObjectName    `json:"previousSecrets,omitempty"`
	}{
		SchemaVersion:   schemaVersion,
		Context:         inputContext{Name: r.Spec.Context.Name, ID: r.Spec.Input.ID, GitopsNamespace: gitopsNamespace},
		Prune:           r.Spec.Input.Prune,
		Blueprint:       r.Spec.Input.Blueprint,
		PreviousSecrets: r.Spec.Input.PreviousSecrets,
	})
	if err != nil {
		return nil, fmt.Errorf("the blueprint of run %s is not JSON", r.Name)
	}
	return data, nil
}

// secretNames returns the names of the Secrets that windsor writes for the
// content of secrets.json. Its error has no content of the document.
func secretNames(values Values) ([]ObjectName, error) {
	var doc struct {
		SchemaVersion int `json:"schemaVersion"`
		Secrets       []struct {
			Name       string   `json:"name"`
			Namespaces []string `json:"namespaces"`
		} `json:"secrets"`
	}
	if err := json.Unmarshal(values, &doc); err != nil {
		return nil, errors.New("the handoff Secret has no valid secrets.json")
	}
	if doc.SchemaVersion != schemaVersion {
		return nil, fmt.Errorf("the secrets.json of the handoff Secret has the schemaVersion %d, and this controller reads the schemaVersion %d",
			doc.SchemaVersion, schemaVersion)
	}
	var names []ObjectName
	for _, s := range doc.Secrets {
		for _, namespace := range s.Namespaces {
			names = append(names, ObjectName{Namespace: namespace, Name: s.Name})
		}
	}
	if slices.ContainsFunc(names, ObjectName.invalid) {
		return nil, errors.New("the secrets.json of the handoff Secret has a name or a namespace that is not valid")
	}
	return sortedNames(names), nil
}

// sortedNames sorts the names and removes those that occur twice.
func sortedNames(names []ObjectName) []ObjectName {
	slices.SortFunc(names, func(a, b ObjectName) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return slices.Compact(names)
}

// seconds returns the time in UTC with the precision that every store keeps.
func seconds(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Truncate(time.Second)
}
