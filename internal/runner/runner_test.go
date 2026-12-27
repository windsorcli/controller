package runner_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/engine/enginetest"
	"github.com/windsorcli/controller/internal/runner"
	"github.com/windsorcli/controller/internal/runner/runnertest"
)

// behaviorVariable makes the test binary act as the runner program, or as
// windsor when the second argument is kustomize. Its value is a behavior in JSON.
const behaviorVariable = "RUNNER_TEST_BEHAVIOR"

const (
	secret         = "correct-horse-battery-staple"
	stoppedOutcome = `{"error": "stopped"}`
)

// behavior is what the stand-in for windsor does.
type behavior struct {
	enginetest.Behavior
	// Look makes the stand-in write what it finds as its outcome.
	Look bool
	// Gate makes the stand-in wait until the file exists. After a signal it
	// writes stoppedOutcome and ends with the exit code 1.
	Gate string
	// Orphan makes the stand-in leave a child that ignores the signal to stop.
	// The file gets its process ID.
	Orphan string
	// Started is a file that the stand-in makes when it starts.
	Started string
	// Rights is a file that gets the rights of the plan Job.
	Rights string
	// RightsAway makes the first try to give the rights fail, and RightsRefused
	// makes each try fail. The error of a refusal ends the tries.
	RightsAway, RightsRefused bool
}

// rights are the arguments of a [runner.PlanRights].
type rights struct {
	Kubeconfig string
	Account    engine.ObjectName
	Secrets    []engine.ObjectName
}

func rightsOf(data string) runner.PlanRights {
	var b behavior
	if err := json.Unmarshal([]byte(data), &b); err != nil {
		panic(err)
	}
	return func(_ context.Context, kubeconfig []byte, account engine.ObjectName, secrets []engine.ObjectName) error {
		if b.RightsRefused {
			return fmt.Errorf("no rights: %w", engine.ErrRefused)
		}
		if b.RightsAway {
			b.RightsAway = false
			return errors.New("the API server is away")
		}
		got, err := json.Marshal(rights{Kubeconfig: string(kubeconfig), Account: account, Secrets: secrets})
		if err != nil {
			return err
		}
		return os.WriteFile(b.Rights, got, 0o600)
	}
}

// view is what the stand-in for windsor finds.
type view struct {
	Args  []string
	Env   []string
	Files map[string]file
}

type file struct {
	Mode fs.FileMode
	Data string
}

func TestMain(m *testing.M) {
	data := os.Getenv(behaviorVariable)
	switch {
	case data == "":
		os.Exit(m.Run())
	case len(os.Args) > 2 && os.Args[2] == "kustomize":
		os.Exit(standIn(data))
	default:
		os.Exit(runner.Main(os.Args[1:], os.Stdout, os.Stderr, rightsOf(data)))
	}
}

func standIn(data string) int {
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, syscall.SIGTERM)
	var b behavior
	if err := json.Unmarshal([]byte(data), &b); err != nil {
		return 100
	}
	if b.Orphan != "" {
		child := exec.Command("/bin/sh", "-c", `trap "" TERM; echo $$ >"$1.new"; mv "$1.new" "$1"; while :; do sleep 1; done`, "child", b.Orphan) //nolint:gosec // The test gives the path.
		if err := child.Start(); err != nil {
			return 101
		}
		for !exists(b.Orphan) {
			time.Sleep(time.Millisecond)
		}
	}
	if b.Started != "" {
		if err := os.WriteFile(b.Started, nil, 0o600); err != nil {
			return 102
		}
	}
	if b.Hold {
		<-stopped
		return 143
	}
	for b.Gate != "" && !exists(b.Gate) {
		select {
		case <-stopped:
			b.Outcome, b.ExitCode, b.Gate = []byte(stoppedOutcome), 1, ""
		case <-time.After(5 * time.Millisecond):
		}
	}
	if b.Look {
		found, err := look()
		if err != nil {
			return 103
		}
		b.Outcome = found
	}
	if b.Outcome != nil {
		path := os.Args[slices.Index(os.Args, "--outcome")+1]
		if err := os.WriteFile(path, b.Outcome, 0o600); err != nil { //nolint:gosec // The runner gives the path.
			return 104
		}
	}
	return b.ExitCode
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func look() ([]byte, error) {
	v := view{Args: os.Args[1:], Env: os.Environ(), Files: map[string]file{}}
	dir := filepath.Dir(os.Args[slices.Index(os.Args, "--from")+1])
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error { //nolint:gosec // The runner gives the path.
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		f := file{Mode: info.Mode()}
		if !entry.IsDir() {
			data, err := os.ReadFile(path) //nolint:gosec // The runner made the directory.
			if err != nil {
				return err
			}
			f.Data = string(data)
		}
		name, err := filepath.Rel(dir, path)
		v.Files[name] = f
		return err
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// once is an exchange that gives the input of a command once and keeps each
// outcome, as the engine does.
type once struct {
	mu       sync.Mutex
	input    engine.Input
	given    bool
	refuse   bool
	outcomes []engine.Report
}

func (o *once) Input(context.Context, engine.CommandRef) (engine.Input, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.given {
		return engine.Input{}, fmt.Errorf("the input was given before: %w", engine.ErrRefused)
	}
	o.given = true
	return o.input, nil
}

func (o *once) Outcome(_ context.Context, _ engine.CommandRef, report engine.Report) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.refuse {
		return fmt.Errorf("the run has another outcome: %w", engine.ErrRefused)
	}
	o.outcomes = append(o.outcomes, report)
	return nil
}

func (o *once) reports() []engine.Report {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.outcomes)
}

// fixture is one command that no test started yet.
type fixture struct {
	*testing.T
	ctx      context.Context
	exchange *once
	endpoint *runnertest.Endpoint
	runner   *runnertest.Runner
	command  engine.Command
	// started exists when the stand-in for windsor started.
	started string
}

func newFixture(t *testing.T, kind engine.CommandKind, b behavior, args ...string) *fixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	f := &fixture{
		T: t, ctx: ctx,
		exchange: &once{input: engine.Input{
			Document: []byte(`{"schemaVersion": 1}`),
			Secrets:  engine.Values(`{"secrets": ["` + secret + `"]}`),
		}},
		command: engine.Command{Name: "prod-1-" + string(kind), Run: "prod-1", Kind: kind},
		started: filepath.Join(t.TempDir(), "started"),
	}
	if kind == engine.CommandApply {
		f.exchange.input.Plan = []byte(`{"command":  "plan"}` + "\n")
	}
	b.Started = f.started
	f.endpoint = runnertest.NewEndpoint(t, f.exchange)
	f.runner = newRunner(t, f.endpoint, func(engine.Command) behavior { return b }, args...)
	return f
}

func newRunner(t *testing.T, endpoint *runnertest.Endpoint, of func(engine.Command) behavior, args ...string) *runnertest.Runner {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return runnertest.NewRunner(t, runnertest.Options{
		Endpoint: endpoint, Program: program, Windsor: program, Args: args,
		Env: func(c engine.Command) []string {
			data, err := json.Marshal(of(c))
			if err != nil {
				panic(err)
			}
			// A program with the race detector sleeps for a second before it exits.
			return []string{behaviorVariable + "=" + string(data), "GORACE=atexit_sleep_ms=0"}
		},
	})
}

func (f *fixture) start() *runnertest.Process {
	f.Helper()
	if _, err := f.runner.Start(f.ctx, f.command); err != nil {
		f.Fatal(err)
	}
	p, err := f.runner.Process(f.command.Name)
	if err != nil {
		f.Fatal(err)
	}
	return p
}

// wantExit waits for the process. No output of the runner has the secret in it.
func (f *fixture) wantExit(p *runnertest.Process, want int) {
	f.Helper()
	code, err := p.Wait(f.ctx)
	if err != nil {
		f.Fatalf("the runner did not end: %v\n%s", err, p.Output())
	}
	if code != want {
		f.Errorf("the exit code is %d, want %d", code, want)
	}
	output := p.Output()
	for _, value := range []string{secret, base64.StdEncoding.EncodeToString([]byte(secret)), "token-" + p.UID} {
		if strings.Contains(output, value) {
			f.Errorf("the output of the runner has the secret value %q", value)
		}
	}
}

func (f *fixture) wantReports(want ...engine.Report) {
	f.Helper()
	got := f.exchange.reports()
	if len(got) != len(want) {
		f.Fatalf("the exchange got %d outcomes, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].ExitCode != want[i].ExitCode || string(got[i].Document) != string(want[i].Document) {
			f.Errorf("outcome %d is %d %q, want %d %q", i, got[i].ExitCode, got[i].Document, want[i].ExitCode, want[i].Document)
		}
	}
}

func (f *fixture) wantStarted(want bool) {
	f.Helper()
	if got := exists(f.started); got != want {
		f.Errorf("windsor started: %t, want %t", got, want)
	}
}

// waitFor waits until the condition is true.
func (f *fixture) waitFor(what string, condition func() bool) {
	f.Helper()
	for !condition() {
		select {
		case <-f.ctx.Done():
			f.Fatalf("waited too long for %s", what)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (f *fixture) waitForWindsor() {
	f.Helper()
	f.waitFor("windsor", func() bool { return exists(f.started) })
}

func (f *fixture) waitForOutput(p *runnertest.Process, text string) {
	f.Helper()
	f.waitFor(fmt.Sprintf("the output %q", text), func() bool { return strings.Contains(p.Output(), text) })
}

func (f *fixture) stop() {
	f.Helper()
	if err := f.runner.Stop(f.ctx, f.command.Name); err != nil {
		f.Fatal(err)
	}
}

func TestRunner(t *testing.T) {
	enginetest.TestRunner(t, func(t *testing.T, exchange engine.Exchange) enginetest.RunnerAdapter {
		var (
			mu   sync.Mutex
			list = map[string]behavior{}
		)
		r := newRunner(t, runnertest.NewEndpoint(t, exchange), func(c engine.Command) behavior {
			mu.Lock()
			defer mu.Unlock()
			return list[c.Name]
		})
		return enginetest.RunnerAdapter{
			Open: func() engine.Runner { return r },
			Prepare: func(_ context.Context, c engine.Command, b enginetest.Behavior) error {
				mu.Lock()
				defer mu.Unlock()
				list[c.Name] = behavior{Behavior: b}
				return nil
			},
		}
	})
}

// TestFiles wants the input in files that only the user of the runner can read,
// and nowhere else.
func TestFiles(t *testing.T) {
	for _, kind := range []engine.CommandKind{engine.CommandPlan, engine.CommandApply} {
		t.Run(string(kind), func(t *testing.T) {
			f := newFixture(t, kind, behavior{Look: true})
			f.wantExit(f.start(), runner.ExitOK)
			reports := f.exchange.reports()
			if len(reports) != 1 {
				t.Fatalf("the exchange got %d outcomes, want 1", len(reports))
			}
			var v view
			if err := json.Unmarshal(reports[0].Document, &v); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{
				"input/input.json":   string(f.exchange.input.Document),
				"input/secrets.json": string(f.exchange.input.Secrets),
			}
			if kind == engine.CommandApply {
				want["plan.json"] = string(f.exchange.input.Plan)
			}
			for name, data := range want {
				if v.Files[name].Data != data {
					t.Errorf("the file %s has %q, want %q", name, v.Files[name].Data, data)
				}
			}
			if !strings.Contains(v.Files["input/kubeconfig"].Data, "/var/run/secrets/kubernetes.io/serviceaccount/token") {
				t.Error("the kubeconfig does not name the token file of the pod")
			}
			for name, found := range v.Files {
				if found.Mode.Perm()&0o077 != 0 {
					t.Errorf("the file %s has the mode %s", name, found.Mode)
				}
			}
			if all := fmt.Sprint(v.Args, v.Env); strings.Contains(all, secret) || strings.Contains(all, "token-uid") {
				t.Error("an argument or an environment variable has a secret value")
			}
			if len(v.Args) < 2 || v.Args[0] != string(kind) || slices.Contains(v.Args, "--plan") != (kind == engine.CommandApply) {
				t.Errorf("the arguments of windsor are %q", v.Args)
			}
		})
	}
}

// TestKubeconfig wants the kubeconfig of the flag instead of the one for the pod.
func TestKubeconfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte("kind: Config # given"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, engine.CommandPlan, behavior{Look: true}, "--kubeconfig", path)
	f.wantExit(f.start(), runner.ExitOK)
	var v view
	if err := json.Unmarshal(f.exchange.reports()[0].Document, &v); err != nil {
		t.Fatal(err)
	}
	if got := v.Files["input/kubeconfig"].Data; got != "kind: Config # given" {
		t.Errorf("the kubeconfig is %q", got)
	}
}

// TestNoWindsor wants the input to stay with the controller when windsor cannot
// start.
func TestNoWindsor(t *testing.T) {
	f := newFixture(t, engine.CommandPlan, behavior{}, "--windsor", "/does/not/exist")
	f.wantExit(f.start(), runner.ExitNotStarted)
	if inputs, _ := f.endpoint.Requests(); inputs != 0 {
		t.Errorf("the runner asked for its input %d times, want 0", inputs)
	}
}

// TestLostInputAnswer loses the answer to the input request. The next request is
// refused, so windsor MUST NOT start.
func TestLostInputAnswer(t *testing.T) {
	f := newFixture(t, engine.CommandApply, behavior{Behavior: enginetest.Behavior{Outcome: []byte("{}")}})
	f.endpoint.LoseInput(1)
	f.wantExit(f.start(), runner.ExitNotStarted)
	f.wantStarted(false)
	f.wantReports()
	if inputs, _ := f.endpoint.Requests(); inputs != 2 {
		t.Errorf("the runner asked for its input %d times, want 2", inputs)
	}
}

// TestControllerAwayForInput starts a command while the controller is away.
func TestControllerAwayForInput(t *testing.T) {
	f := newFixture(t, engine.CommandPlan, behavior{Behavior: enginetest.Behavior{Outcome: []byte("{}")}})
	f.endpoint.Stop()
	p := f.start()
	f.waitForOutput(p, "nextTry=2s")
	f.endpoint.Start()
	f.wantExit(p, runner.ExitOK)
	f.wantReports(engine.Report{Document: []byte("{}")})
}

// TestLostOutcomeAnswer wants the same bytes again after an answer got lost.
func TestLostOutcomeAnswer(t *testing.T) {
	document := []byte("{ \"b\":1,\n\"a\": 2.0 }\n\n")
	f := newFixture(t, engine.CommandPlan, behavior{Behavior: enginetest.Behavior{Outcome: document, ExitCode: 1}})
	f.endpoint.LoseOutcome(1)
	f.wantExit(f.start(), runner.ExitFailed)
	report := engine.Report{ExitCode: 1, Document: document}
	f.wantReports(report, report)
}

// TestControllerAwayForOutcome keeps the controller away when windsor ends, and
// replaces the token before the controller is back. The signal to stop comes in
// between, and the runner still sends the outcome.
func TestControllerAwayForOutcome(t *testing.T) {
	document := []byte(`{"result":"Succeeded"}`)
	gate := filepath.Join(t.TempDir(), "gate")
	f := newFixture(t, engine.CommandPlan, behavior{Behavior: enginetest.Behavior{Outcome: document}, Gate: gate})
	p := f.start()
	f.waitForWindsor()
	f.endpoint.Stop()
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.waitForOutput(p, "request=outcome")
	f.stop()
	f.waitForOutput(p, "the runner got a signal")
	f.endpoint.Revoke("token-" + p.UID)
	f.endpoint.Token("token-new", engine.CommandRef{Run: f.command.Run, Kind: f.command.Kind, UID: p.UID})
	if err := os.WriteFile(p.TokenFile, []byte("token-new"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.endpoint.Start()
	f.wantExit(p, runner.ExitOK)
	f.wantReports(engine.Report{Document: document})
}

// TestRefusedOutcome wants one try after a refusal, and an exit code that says
// that the controller does not have the outcome.
func TestRefusedOutcome(t *testing.T) {
	f := newFixture(t, engine.CommandPlan, behavior{Behavior: enginetest.Behavior{Outcome: []byte("{}")}})
	f.exchange.refuse = true
	f.wantExit(f.start(), runner.ExitNotAccepted)
	if _, outcomes := f.endpoint.Requests(); outcomes != 1 {
		t.Errorf("the runner sent its outcome %d times, want 1", outcomes)
	}
}

// TestNoOutcome wants no report when windsor writes no document, also after the
// exit code 0.
func TestNoOutcome(t *testing.T) {
	for _, code := range []int{0, 1, 137} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			f := newFixture(t, engine.CommandPlan, behavior{Behavior: enginetest.Behavior{ExitCode: code}})
			f.wantExit(f.start(), runner.ExitNoOutcome)
			f.wantReports()
		})
	}
}

// TestPlanRights wants the rights to be there before the controller has the
// outcome of the apply, because the next plan can start then.
func TestPlanRights(t *testing.T) {
	var (
		document = []byte(`{"result":"any"}`)
		token    = engine.ObjectName{Namespace: "apps", Name: "token"}
		old      = engine.ObjectName{Namespace: "apps", Name: "old"}
		account  = engine.ObjectName{Namespace: "system-gitops", Name: "windsor-plan"}
	)
	for name, test := range map[string]struct {
		kind    engine.CommandKind
		b       behavior
		exit    int
		want    []engine.ObjectName
		problem string
	}{
		"applied":     {kind: engine.CommandApply, b: behavior{Behavior: enginetest.Behavior{Outcome: document}}, want: []engine.ObjectName{token}},
		"failed":      {kind: engine.CommandApply, b: behavior{Behavior: enginetest.Behavior{Outcome: document, ExitCode: 1}}, exit: runner.ExitFailed, want: []engine.ObjectName{old, token}},
		"no outcome":  {kind: engine.CommandApply, exit: runner.ExitNoOutcome, want: []engine.ObjectName{old, token}},
		"server away": {kind: engine.CommandApply, b: behavior{Behavior: enginetest.Behavior{Outcome: document}, RightsAway: true}, want: []engine.ObjectName{token}, problem: "the API server did not accept"},
		"refused":     {kind: engine.CommandApply, b: behavior{Behavior: enginetest.Behavior{Outcome: document}, RightsRefused: true}, problem: "cannot read each Secret"},
		"plan":        {kind: engine.CommandPlan, b: behavior{Behavior: enginetest.Behavior{Outcome: document}}},
	} {
		t.Run(name, func(t *testing.T) {
			test.b.Rights = filepath.Join(t.TempDir(), "rights")
			f := newFixture(t, test.kind, test.b, "--plan-service-account=system-gitops/windsor-plan")
			f.exchange.input.Document = []byte(`{"schemaVersion": 1, "previousSecrets": [{"namespace": "apps", "name": "old"}]}`)
			f.exchange.input.Secrets = engine.Values(`{"schemaVersion": 1, "secrets": [{"name": "token", "namespaces": ["apps"], "data": {"key": "` + secret + `"}}]}`)
			p := f.start()
			f.wantExit(p, test.exit)
			if test.b.Outcome != nil {
				f.wantReports(engine.Report{ExitCode: test.b.ExitCode, Document: document})
			}
			if test.problem != "" {
				f.waitForOutput(p, test.problem)
			}

			data, err := os.ReadFile(test.b.Rights)
			if test.want == nil {
				if !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("the plan Job got the rights %s (%v), want none", data, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got rights
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if got.Account != account || !slices.Equal(got.Secrets, test.want) || got.Kubeconfig == "" {
				t.Errorf("the rights are %+v, want %v for %v", got, test.want, account)
			}
		})
	}
}

// TestSignal wants the outcome that windsor writes after the signal.
func TestSignal(t *testing.T) {
	f := newFixture(t, engine.CommandApply, behavior{Gate: filepath.Join(t.TempDir(), "never")})
	p := f.start()
	f.waitForWindsor()
	f.stop()
	f.wantExit(p, runner.ExitFailed)
	f.wantReports(engine.Report{ExitCode: 1, Document: []byte(stoppedOutcome)})
}

// TestSignalBeforeWindsor sends the signal while the runner waits for a
// controller that is away.
func TestSignalBeforeWindsor(t *testing.T) {
	f := newFixture(t, engine.CommandPlan, behavior{})
	f.endpoint.Stop()
	p := f.start()
	f.waitForOutput(p, "request=input")
	f.stop()
	f.wantExit(p, runner.ExitNotStarted)
	f.wantStarted(false)
}

// TestSecondProcess starts a command again while the first process runs. The
// second one ends, and the first one keeps its files and sends its outcome.
func TestSecondProcess(t *testing.T) {
	document := []byte(`{"result":"Succeeded"}`)
	gate := filepath.Join(t.TempDir(), "gate")
	f := newFixture(t, engine.CommandPlan, behavior{Behavior: enginetest.Behavior{Outcome: document}, Gate: gate})
	first := f.start()
	f.waitForWindsor()
	if err := os.Remove(f.started); err != nil {
		t.Fatal(err)
	}
	second, err := f.runner.Again(f.command.Name)
	if err != nil {
		t.Fatal(err)
	}
	f.wantExit(second, runner.ExitNotStarted)
	f.wantStarted(false)
	f.wantReports()
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.wantExit(first, runner.ExitOK)
	f.wantReports(engine.Report{Document: document})
}

// TestLeftoverProcess wants every process of windsor to end before the runner
// sends the outcome.
func TestLeftoverProcess(t *testing.T) {
	file := filepath.Join(t.TempDir(), "pid")
	f := newFixture(t, engine.CommandApply, behavior{Behavior: enginetest.Behavior{Outcome: []byte("{}")}, Orphan: file})
	f.wantExit(f.start(), runner.ExitOK)
	data, err := os.ReadFile(file) //nolint:gosec // The test made the path.
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	f.waitFor("the end of the child", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
}

func TestUsage(t *testing.T) {
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		args   []string
		code   int
		output string
	}{
		"version":        {[]string{"--version"}, runner.ExitOK, "runner "},
		"no run":         {[]string{"--step", "plan"}, runner.ExitUsage, "run"},
		"no step":        {[]string{"--run", "prod-1"}, runner.ExitUsage, "step"},
		"another step":   {[]string{"--run", "prod-1", "--step", "destroy"}, runner.ExitUsage, "destroy"},
		"no TLS":         {[]string{"--run", "prod-1", "--step", "plan", "--controller", "http://localhost"}, runner.ExitUsage, "https"},
		"wrong account":  {[]string{"--run", "prod-1", "--step", "apply", "--plan-service-account", "windsor-plan"}, runner.ExitUsage, "namespace/name"},
		"more arguments": {[]string{"--run", "prod-1", "--step", "plan", "more"}, runner.ExitUsage, `"more"`},
	} {
		t.Run(name, func(t *testing.T) {
			c := exec.Command(program, test.args...) //nolint:gosec // The program is this test.
			c.Env = append(os.Environ(), behaviorVariable+"={}", "GORACE=atexit_sleep_ms=0")
			output, _ := c.CombinedOutput()
			if code := c.ProcessState.ExitCode(); code != test.code {
				t.Errorf("the exit code is %d, want %d", code, test.code)
			}
			if !strings.Contains(string(output), test.output) {
				t.Errorf("the output is %q, want %q in it", output, test.output)
			}
		})
	}
}
