// Package stub is a windsor for the tests. It follows the contract of the
// commands plan and apply with an input directory, and a script in the cluster
// says what it finds and how it ends.
package stub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

// Version is the windsorVersion of each document.
const Version = "v0.0.0-stub"

// errNoDocument ends the command with no document.
var errNoDocument = errors.New("the script asks for no document")

type run struct {
	from, plan, outcome string

	input     contract.Input
	secrets   contract.Secrets
	rawInput  []byte
	rawSecret []byte // nil when there is no secrets.json
	mask      *masker
	client    client.Client
	behavior  Behavior
	cluster   Cluster

	doc    contract.Document
	writes int
	stdout *maskedWriter
	stderr *maskedWriter
}

// Run runs the command line in args and returns the exit code. When ctx ends,
// it starts no new write and writes a document with the class Stopped.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	r := &run{mask: newMasker(nil)}
	r.stdout = &maskedWriter{out: stdout, mask: r.mask}
	r.stderr = &maskedWriter{out: stderr, mask: r.mask}
	defer func() { _, _ = r.stdout.Close(), r.stderr.Close() }()

	if err := r.parse(args, r.stderr); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintf(r.stderr, "windsor: %v\n", err)
		}
		return 1
	}
	if err := os.Remove(r.outcome); err != nil && !errors.Is(err, fs.ErrNotExist) {
		_, _ = fmt.Fprintf(r.stderr, "windsor: %v\n", err)
		return 1
	}

	started := time.Now()
	err := r.execute(ctx)
	code := 0
	if err != nil {
		code = 1
	}
	if errors.Is(err, errNoDocument) {
		r.log("Stopping with no document")
	} else if writeErr := r.finish(ctx, err, started, &code); writeErr != nil {
		_, _ = fmt.Fprintf(r.stderr, "windsor: write the outcome: %v\n", writeErr)
		return 1
	}
	if r.behavior.ExitCode != nil {
		code = *r.behavior.ExitCode
	}
	return code
}

func (r *run) log(format string, args ...any) {
	_, _ = fmt.Fprintf(r.stdout, format+"\n", args...)
}

func (r *run) parse(args []string, stderr io.Writer) error {
	if len(args) < 2 || args[1] != "kustomize" || !slices.Contains([]string{contract.CommandPlan, contract.CommandApply}, args[0]) {
		return errors.New("the stub has only the commands plan kustomize and apply kustomize")
	}
	r.doc.Command = args[0]
	flags := flag.NewFlagSet("windsor", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&r.from, "from", "", "the input directory")
	flags.StringVar(&r.outcome, "outcome", "", "the file for the outcome document")
	if r.doc.Command == contract.CommandApply {
		flags.StringVar(&r.plan, "plan", "", "the outcome document of a good plan")
	}
	switch err := flags.Parse(args[2:]); {
	case err != nil:
		return err
	case flags.NArg() > 0:
		return fmt.Errorf("--from does not accept the argument %q", flags.Arg(0))
	case r.from == "":
		return errors.New("the stub needs --from")
	case r.outcome == "":
		return errors.New("--from needs --outcome")
	case r.doc.Command == contract.CommandApply && r.plan == "":
		return errors.New("apply with --from needs --plan")
	}
	return nil
}

func (r *run) execute(ctx context.Context) error {
	if err := r.readInput(); err != nil {
		return err
	}
	list, err := sources(r.input)
	if err != nil {
		return err
	}
	digest, err := contract.InputDigest(r.rawInput, r.rawSecret)
	if err != nil {
		return fail(contract.InputInvalid, "%v", err)
	}
	var plan contract.Document
	if r.doc.Command == contract.CommandApply {
		if plan, err = readPlan(r.plan); err != nil {
			return err
		}
	}
	if err := r.readScript(ctx); err != nil {
		return err
	}
	if err := r.begin(ctx); err != nil {
		return err
	}

	body := contract.Document{
		Context:     &contract.Context{Name: r.input.Context.Name, ID: r.input.Context.ID},
		InputDigest: digest,
		Sources:     list,
	}
	if r.doc.Command == contract.CommandPlan {
		return r.runPlan(ctx, body)
	}
	return r.runApply(ctx, body, plan)
}

func (r *run) readInput() error {
	var err error
	if r.rawInput, err = os.ReadFile(filepath.Join(r.from, "input.json")); err != nil {
		return fail(contract.InputInvalid, "input.json: %v", err)
	}
	if err := json.Unmarshal(r.rawInput, &r.input); err != nil {
		return fail(contract.InputInvalid, "input.json: %v", err)
	}
	if r.input.SchemaVersion != contract.SchemaVersion {
		return fail(contract.InputInvalid, "input.json has schemaVersion %d, and this version reads %d.", r.input.SchemaVersion, contract.SchemaVersion)
	}
	if r.input.Context.Name == "" || r.input.Context.ID == "" {
		return fail(contract.InputInvalid, "input.json has no context name or no context ID.")
	}

	r.rawSecret, err = os.ReadFile(filepath.Join(r.from, "secrets.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fail(contract.InputInvalid, "secrets.json: %v", err)
	}
	if json.Unmarshal(r.rawSecret, &r.secrets) != nil {
		return fail(contract.InputInvalid, "secrets.json is not valid.")
	}
	if r.secrets.SchemaVersion != contract.SchemaVersion {
		return fail(contract.InputInvalid, "secrets.json has schemaVersion %d, and this version reads %d.", r.secrets.SchemaVersion, contract.SchemaVersion)
	}
	if len(r.secrets.Salt) != 32 {
		return fail(contract.InputInvalid, "secrets.json has a salt of %d bytes, and needs 32.", len(r.secrets.Salt))
	}
	var values []string
	for _, secret := range r.secrets.Secrets {
		for _, value := range secret.Data {
			values = append(values, value)
		}
	}
	*r.mask = *newMasker(values)
	return nil
}

func readPlan(path string) (contract.Document, error) {
	var plan contract.Document
	data, err := os.ReadFile(path) //nolint:gosec // The path is an argument of the command.
	if err != nil {
		return plan, fail(contract.InputInvalid, "the plan: %v", err)
	}
	if err := json.Unmarshal(data, &plan); err != nil {
		return plan, fail(contract.InputInvalid, "The plan is not valid: %v", err)
	}
	if plan.SchemaVersion != contract.SchemaVersion {
		return plan, fail(contract.InputInvalid, "The plan has schemaVersion %d, and this version reads %d.", plan.SchemaVersion, contract.SchemaVersion)
	}
	if plan.Command != contract.CommandPlan || plan.Result != contract.ResultSucceeded {
		return plan, fail(contract.InputInvalid, "The file is not the document of a good plan.")
	}
	return plan, nil
}

func (r *run) readScript(ctx context.Context) error {
	path := filepath.Join(r.from, "kubeconfig")
	if _, err := os.Stat(path); err != nil {
		return fail(contract.InputInvalid, "kubeconfig: %v", err)
	}
	var err error
	if r.client, err = connect(path); err != nil {
		return err
	}
	script, err := loadScript(ctx, r.client, r.input.Context.Namespace(), r.input.Context.Name)
	if err != nil {
		return err
	}
	r.behavior, r.cluster = script.Plan, script.Cluster
	if r.doc.Command == contract.CommandApply {
		r.behavior = script.Apply
	}
	if r.behavior.Cluster != nil {
		r.cluster = *r.behavior.Cluster
	}
	return nil
}

// begin does the steps of the script that come before the work.
func (r *run) begin(ctx context.Context) error {
	for _, line := range r.behavior.Log {
		r.log("%s", line)
	}
	if err := r.sleep(ctx, r.behavior.Wait.Duration); err != nil {
		return err
	}
	if r.behavior.UseMemory {
		r.log("Using memory until the kernel stops this process")
		return useMemory(ctx)
	}
	if r.behavior.ExitWithoutDocument {
		return errNoDocument
	}
	if f := r.behavior.Error; f != nil && f.AfterWrites == nil {
		return f.failure()
	}
	return nil
}

func (r *run) sleep(ctx context.Context, d time.Duration) error {
	if d == 0 {
		return ctx.Err()
	}
	r.log("Waiting %s", d)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (f Failure) failure() error {
	out := fail(f.Class, "%s", orDefault(f.Message, "The script of the stub asks for "+f.Class+"."))
	out.info.Object = f.Object
	if f.Retryable != nil {
		out.info.Retryable = *f.Retryable
	}
	return out
}

func (r *run) runPlan(ctx context.Context, body contract.Document) error {
	if !r.behavior.SkipPull {
		if err := r.pullSources(ctx); err != nil {
			return err
		}
	}
	res, err := r.inspect(ctx, r.cluster)
	if err != nil {
		return err
	}
	return r.fill(body, res)
}

// fill puts the result of the command into the document.
func (r *run) fill(body contract.Document, res *result) error {
	body.SchemaVersion, body.Command = contract.SchemaVersion, r.doc.Command
	body.Changes, body.Kustomizations, body.Orphans = res.list(), res.kustomizations, res.orphans
	counts := contract.Count(body.Changes)
	body.Counts = &counts
	digest, err := contract.PlanDigest(body)
	if err != nil {
		return fail(contract.Internal, "%v", err)
	}
	body.PlanDigest = digest
	r.doc = body
	return nil
}

func (r *run) runApply(ctx context.Context, body, plan contract.Document) error {
	res, err := r.checkPlan(ctx, body, plan)
	if err != nil {
		return err
	}
	for i := range res.changes {
		if res.changes[i].By == contract.ByWindsor {
			res.changes[i].Applied = new(bool)
		}
	}
	if err := r.fill(body, res); err != nil {
		return err
	}
	if err := r.writeChanges(ctx, res); err != nil {
		return err
	}
	for _, k := range r.doc.Kustomizations {
		if k.Health != nil && k.Health.Ready != "True" {
			f := fail(contract.NotReady, "Kustomization %s is not ready after %s", k.Name, r.timeout(k.Name))
			f.info.Object = &contract.Object{Group: contract.KustomizeGroup, Kind: "Kustomization", Namespace: k.Namespace, Name: k.Name}
			return f
		}
	}
	return nil
}

// timeout is how long windsor waits for a Kustomization of the input. The stub
// takes the health from its script at once, and only names the time.
func (r *run) timeout(name string) time.Duration {
	for _, k := range r.input.Blueprint.Kustomize {
		if k.Name == name && k.Timeout != nil {
			return k.Timeout.Duration
		}
	}
	return 15 * time.Minute
}

// checkPlan makes sure that the apply does what the plan shows, and returns
// the changes to make. It takes from the plan what an apply cannot find: the
// deletes by Flux, which need the artifact, and the objects that the plan
// could not read.
func (r *run) checkPlan(ctx context.Context, body, plan contract.Document) (*result, error) {
	if body.InputDigest != plan.InputDigest {
		return nil, fail(contract.PlanDiffers, "The input is not the input of the plan.")
	}
	res, err := r.inspect(ctx, r.cluster)
	if err != nil {
		return nil, err
	}

	planned := map[contract.ObjectName]contract.Kustomization{}
	for _, k := range plan.Kustomizations {
		planned[contract.ObjectName{Namespace: k.Namespace, Name: k.Name}] = k
	}
	for i := range res.kustomizations {
		k := &res.kustomizations[i]
		p, ok := planned[contract.ObjectName{Namespace: k.Namespace, Name: k.Name}]
		if !ok {
			continue
		}
		if p.Deletes.Status != contract.DeletesNotChecked && p.InventoryDigest != k.InventoryDigest {
			return nil, fail(contract.PlanDiffers, "The inventory of Kustomization %s is not the inventory of the plan.", k.Name)
		}
		k.Deletes = p.Deletes
	}

	res.changes = slices.DeleteFunc(res.changes, func(p plannedChange) bool { return p.By == contract.ByFlux })
	for _, change := range plan.Changes {
		switch {
		case change.By == contract.ByFlux:
			res.changes = append(res.changes, plannedChange{Change: change})
		case change.Action == contract.ActionUnknown:
			same := func(p plannedChange) bool { return sameObject(p.Change, change) }
			if i := slices.IndexFunc(res.changes, same); i >= 0 {
				res.changes[i].Action = contract.ActionUnknown
				continue
			}
			kept := plannedChange{Change: change}
			if i := slices.IndexFunc(res.objects, same); i >= 0 {
				kept.write = res.objects[i].write
			}
			res.changes = append(res.changes, kept)
		}
	}
	slices.SortFunc(res.changes, func(a, b plannedChange) int { return contract.CompareChanges(a.Change, b.Change) })

	body.SchemaVersion = contract.SchemaVersion
	body.Changes, body.Kustomizations = res.list(), res.kustomizations
	digest, err := contract.PlanDigest(body)
	if err != nil {
		return nil, fail(contract.Internal, "%v", err)
	}
	if digest != plan.PlanDigest {
		return nil, fail(contract.PlanDiffers, "The changes are not the changes of the plan.")
	}
	return res, nil
}

// writeChanges makes the changes by windsor, the deletes last.
func (r *run) writeChanges(ctx context.Context, res *result) error {
	var order []int
	for _, deletes := range []bool{false, true} {
		for i, p := range res.changes {
			if p.By == contract.ByWindsor && (p.Action == contract.ActionDelete) == deletes {
				order = append(order, i)
			}
		}
	}
	scripted := r.behavior.Error
	if scripted != nil && *scripted.AfterWrites > len(order) {
		return fail(contract.Internal, "stub script: apply.error.afterWrites is %d, and the apply has %d writes", *scripted.AfterWrites, len(order))
	}
	if r.behavior.WaitAfterWrite.Duration != 0 && len(order) == 0 {
		return fail(contract.Internal, "stub script: apply.waitAfterWrite is set, and the apply has no writes")
	}

	for n, i := range order {
		if scripted != nil && *scripted.AfterWrites == n {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		p := res.changes[i]
		r.writes++
		r.log("%s %s %s/%s", p.Action, p.Kind, p.Namespace, p.Name)
		if p.write != nil {
			writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
			err := p.write(writeCtx)
			cancel()
			if err != nil {
				return err
			}
		}
		*r.doc.Changes[i].Applied = true
		if n == 0 {
			if err := r.sleep(ctx, r.behavior.WaitAfterWrite.Duration); err != nil {
				return err
			}
		}
	}
	if scripted != nil {
		if scripted.Class != contract.Stopped && scripted.Class != contract.Internal {
			r.writes++
		}
		return scripted.failure()
	}
	return nil
}

// finish writes the document for the result err. It changes the exit code when
// the document has another result.
func (r *run) finish(ctx context.Context, err error, started time.Time, code *int) error {
	r.doc.SchemaVersion, r.doc.WindsorVersion = contract.SchemaVersion, Version
	r.doc.StartedAt = started.UTC().Format(time.RFC3339)
	r.doc.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	r.doc.Result = contract.ResultSucceeded
	if r.doc.Command == contract.CommandApply {
		changed := r.writes > 0
		r.doc.ClusterChanged = &changed
	}
	for i := range r.doc.Kustomizations {
		if h := r.doc.Kustomizations[i].Health; h != nil {
			copied := *h
			copied.Message = r.mask.mask(h.Message)
			r.doc.Kustomizations[i].Health = &copied
		}
	}
	if err != nil {
		r.setError(ctx, err)
	}

	data, marshalErr := json.MarshalIndent(r.doc, "", "  ")
	if marshalErr != nil {
		return marshalErr
	}
	if invalid := contract.Validate(data); invalid != nil {
		*code = 1
		r.doc = contract.Document{
			SchemaVersion: contract.SchemaVersion, WindsorVersion: Version, Command: r.doc.Command,
			StartedAt: r.doc.StartedAt, FinishedAt: r.doc.FinishedAt, ClusterChanged: r.doc.ClusterChanged,
		}
		r.setError(ctx, fail(contract.Internal, "stub script: the document is not valid: %v", invalid))
		if data, marshalErr = json.MarshalIndent(r.doc, "", "  "); marshalErr != nil {
			return marshalErr
		}
	} else if r.behavior.Raw != nil {
		data = []byte(*r.behavior.Raw)
	} else if r.behavior.Patch != nil {
		if data, marshalErr = patchDocument(data, r.behavior.Patch); marshalErr != nil {
			return marshalErr
		}
	}
	return writeFile(r.outcome, append(bytes.TrimRight(data, "\n"), '\n'))
}

func (r *run) setError(ctx context.Context, err error) {
	var f *failure
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		f = fail(contract.Stopped, "windsor received a signal and stopped.")
	} else if !errors.As(err, &f) {
		f = fail(contract.Internal, "%v", err)
	}
	r.doc.Result, r.doc.Error = contract.ResultFailed, &f.info
	r.doc.Error.Message = r.mask.mask(f.info.Message)
	_, _ = fmt.Fprintf(r.stderr, "windsor: %s: %s\n", f.info.Class, f.info.Message)
}

// writeFile writes a file that a reader sees either in full or not at all.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".outcome-*")
	if err != nil {
		return err
	}
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Chmod(0o600), tmp.Close()); err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}
	return os.Rename(tmp.Name(), path)
}
