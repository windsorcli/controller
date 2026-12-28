package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/exchange"
)

// The runner sends a request again after firstDelay, and doubles the delay after
// each try up to lastDelay.
const (
	firstDelay = time.Second
	lastDelay  = 10 * time.Second
	// rightsTimeout is how long the outcome can wait for the rights of the plan
	// Job. It is a part of the time that a stopped container has to end.
	rightsTimeout = 10 * time.Second

	noAnswer = "the controller did not answer"
)

// podKubeconfig uses the service account of the pod. It names the token file, so
// windsor reads a new token when Kubernetes replaces it.
const podKubeconfig = `apiVersion: v1
kind: Config
clusters:
  - name: cluster
    cluster:
      server: https://kubernetes.default.svc
      certificate-authority: /var/run/secrets/kubernetes.io/serviceaccount/ca.crt
users:
  - name: pod
    user:
      tokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
contexts:
  - name: pod
    context:
      cluster: cluster
      user: pod
current-context: pod
`

// PlanRights lets a ServiceAccount read the Secrets, and takes away its right to
// read any other Secret that an earlier call gave. It connects to the cluster
// with the kubeconfig. Its error MUST have no secret value.
type PlanRights func(ctx context.Context, kubeconfig []byte, account engine.ObjectName, secrets []engine.ObjectName) error

type options struct {
	client      exchange.ClientOptions
	kubeconfig  string
	windsor     string
	workDir     string
	planAccount engine.ObjectName
}

type runner struct {
	options
	client         *exchange.Client
	rights         PlanRights
	log            *slog.Logger
	stdout, stderr *os.File
	relay          relay
}

// run is one command. The context ends at the first signal, and only the input
// request stops with it: windsor gets the signal itself, and the runner sends an
// outcome until the controller accepts or refuses it, or until the container is
// killed.
func (r *runner) run(ctx context.Context) int {
	report, code := r.command(ctx)
	if code != ExitOK {
		return code
	}
	err := r.retry(context.WithoutCancel(ctx), noAnswer, "outcome", func(ctx context.Context) error {
		return r.client.Outcome(ctx, report)
	})
	if err != nil {
		r.log.Error("the controller refused the outcome", "error", err)
		return ExitNotAccepted
	}
	r.log.Info("the controller has the outcome")
	if report.ExitCode != 0 {
		return ExitFailed
	}
	return ExitOK
}

// command gets the input, runs windsor, and returns its report, or an exit code
// of the runner when there is none. It checks everything that it can before it
// asks for the input, because the controller gives the input once. The files are
// in a new directory, so they never meet those of another process of the same
// container. The directory is gone when command returns.
func (r *runner) command(ctx context.Context) (engine.Report, int) {
	files, err := r.prepare()
	if err != nil {
		r.log.Error("windsor cannot start", "error", err)
		return engine.Report{}, ExitNotStarted
	}
	defer func() {
		if err := os.RemoveAll(files.dir); err != nil {
			r.log.Error("the files of windsor are still there", "error", err)
		}
	}()

	var input engine.Input
	err = r.retry(ctx, noAnswer, "input", func(ctx context.Context) (err error) {
		input, err = r.client.Input(ctx)
		return err
	})
	switch {
	case ctx.Err() != nil:
		r.log.Error("the runner was stopped before windsor started")
		return engine.Report{}, ExitNotStarted
	case err != nil:
		r.log.Error("the controller refused to give the input, so windsor does not start", "error", err)
		return engine.Report{}, ExitNotStarted
	}
	if err := files.write(input, r.client.Kind()); err != nil {
		r.log.Error("windsor cannot start", "error", err)
		return engine.Report{}, ExitNotStarted
	}

	exitCode, err := r.windsorCommand(files)
	if err != nil {
		r.log.Error("windsor did not start", "error", err)
		return engine.Report{}, ExitNotStarted
	}
	document, err := os.ReadFile(files.outcome())
	if r.client.Kind() == engine.CommandApply {
		r.permitPlan(ctx, files.kubeconfig, input, err == nil && exitCode == 0)
	}
	if err != nil {
		r.log.Error("windsor ended and left no outcome document", "exitCode", exitCode, "error", err)
		return engine.Report{}, ExitNoOutcome
	}
	r.log.Info("windsor ended", "exitCode", exitCode)
	return engine.Report{ExitCode: exitCode, Document: document}, ExitOK
}

// permitPlan lets the plan Job read the Secrets that windsor wrote, also after an
// apply that failed. An error does not change the outcome, because the apply is
// done, and the next one writes the rights again.
func (r *runner) permitPlan(ctx context.Context, kubeconfig []byte, input engine.Input, applied bool) {
	if r.planAccount == (engine.ObjectName{}) {
		return
	}
	secrets, err := input.WrittenSecrets(applied)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rightsTimeout)
		defer cancel()
		err = r.retry(ctx, "the API server did not accept the rights of the plan Job", "rights", func(ctx context.Context) error {
			return r.rights(ctx, kubeconfig, r.planAccount, secrets)
		})
	}
	if err != nil {
		r.log.Error("the plan Job cannot read each Secret that windsor wrote", "error", err)
	}
}

// retry sends a request until it succeeds, or the controller refuses it, or ctx
// ends. It has no other limit, because the controller can be away for as long as
// the command is allowed to run. It logs the problem after each try that failed.
func (r *runner) retry(ctx context.Context, problem, what string, send func(context.Context) error) error {
	for delay := firstDelay; ; delay = min(2*delay, lastDelay) {
		err := send(ctx)
		if err == nil || errors.Is(err, engine.ErrRefused) || ctx.Err() != nil {
			return err
		}
		r.log.Warn(problem, "request", what, "nextTry", delay, "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// files are the files of one command. Only the user of the runner can read them.
type files struct {
	dir        string
	kubeconfig []byte
}

func (f files) input() string   { return filepath.Join(f.dir, "input") }
func (f files) temp() string    { return filepath.Join(f.dir, "tmp") }
func (f files) plan() string    { return filepath.Join(f.dir, "plan.json") }
func (f files) outcome() string { return filepath.Join(f.dir, "outcome.json") }

// prepare makes the directories and checks what windsor needs besides the input.
func (r *runner) prepare() (files, error) {
	program, err := os.Stat(r.windsor)
	if err != nil {
		return files{}, fmt.Errorf("find windsor: %w", err)
	}
	if !program.Mode().IsRegular() || program.Mode().Perm()&0o111 == 0 {
		return files{}, fmt.Errorf("the file %s is not a program", r.windsor)
	}
	f := files{kubeconfig: []byte(podKubeconfig)}
	if r.kubeconfig != "" {
		if f.kubeconfig, err = os.ReadFile(r.kubeconfig); err != nil {
			return files{}, fmt.Errorf("read the kubeconfig: %w", err)
		}
	}
	if f.dir, err = os.MkdirTemp(r.workDir, "command-"); err != nil {
		return files{}, fmt.Errorf("make the directory for windsor: %w", err)
	}
	for _, dir := range []string{f.input(), f.temp()} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			_ = os.RemoveAll(f.dir)
			return files{}, fmt.Errorf("make the directory for windsor: %w", err)
		}
	}
	return f, nil
}

func (f files) write(input engine.Input, kind engine.CommandKind) error {
	contents := map[string][]byte{
		filepath.Join(f.input(), "input.json"): input.Document,
		filepath.Join(f.input(), "kubeconfig"): f.kubeconfig,
	}
	if len(input.Secrets) > 0 {
		contents[filepath.Join(f.input(), "secrets.json")] = input.Secrets
	}
	if kind == engine.CommandApply {
		contents[f.plan()] = input.Plan
	}
	for path, data := range contents {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return fmt.Errorf("write the input: %w", err)
		}
	}
	return nil
}
