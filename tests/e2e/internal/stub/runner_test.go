package stub

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/engine/memory"
	"github.com/windsorcli/controller/internal/runner"
	"github.com/windsorcli/controller/internal/runner/runnertest"
)

const (
	runnerSecret = "correct-horse-battery-staple"
	// runnerCluster is a cluster that gives a plan which the engine applies.
	runnerCluster = `
cluster:
  changes: [{action: create, by: windsor, kind: ConfigMap, namespace: system-gitops, name: values}]
  kustomizations: [{name: dns, inventory: []}]
`
)

// controller is an engine with a store in memory, its endpoint, and a runner
// that starts the runner program with the stub as windsor. A test with one runs
// at the same time as the others.
type controller struct {
	t        *testing.T
	store    *memory.Store
	engine   *engine.Engine
	endpoint *runnertest.Endpoint
	runner   *runnertest.Runner
	options  engine.Options
}

func newController(t *testing.T, program, script string) *controller {
	t.Helper()
	t.Parallel()
	f := newFixture(t, runnerCluster+script)
	c := &controller{t: t, store: memory.New(0), endpoint: runnertest.NewEndpoint(t, nil)}
	c.runner = runnertest.NewRunner(t, runnertest.Options{
		Endpoint: c.endpoint, Program: program, Windsor: binary,
		Args: []string{"--kubeconfig", filepath.Join(f.dir, "kubeconfig")},
	})
	c.options = engine.Options{Store: c.store, Runner: c.runner, Now: time.Now, GitopsNamespace: f.namespace}
	c.restart()
	c.handOff("test")
	return c
}

// restart replaces the engine, which keeps nothing in memory between two
// controllers.
func (c *controller) restart() {
	c.engine = engine.New(c.options)
	c.endpoint.Use(c.engine)
}

func (c *controller) handOff(name string) {
	c.t.Helper()
	values, err := json.Marshal(map[string]any{
		"schemaVersion": 1, "salt": make([]byte, 32),
		"secrets": []any{map[string]any{
			"name": "db", "namespaces": []string{"default"},
			"data": map[string]any{"password": []byte(runnerSecret)},
		}},
	})
	if err != nil {
		c.t.Fatal(err)
	}
	if err := errors.Join(
		c.store.CreateSecret(c.t.Context(), name+"-secrets", engine.Values(values)),
		c.store.WriteContext(c.t.Context(), name, engine.ContextSpec{
			ID: name + "1", Secret: name + "-secrets",
			Blueprint: json.RawMessage(`{"sources":[{"name":"core","url":"oci://registry.test/core","digest":"sha256:` + strings.Repeat("a", 64) + `"}],"kustomize":[{"name":"dns","source":"core","path":"dns"}]}`),
		}),
	); err != nil {
		c.t.Fatal(err)
	}
}

// next reconciles the context and returns the command that its run waits for.
func (c *controller) next(name string) string {
	c.t.Helper()
	result, err := c.engine.Reconcile(c.t.Context(), name)
	if err != nil {
		c.t.Fatal(err)
	}
	return result.Command
}

// finish reconciles the context until its run ends.
func (c *controller) finish(name string) engine.Run {
	c.t.Helper()
	for command := c.next(name); command != ""; command = c.next(name) {
		if _, err := c.runner.Wait(c.t.Context(), command); err != nil {
			c.t.Fatal(err)
		}
	}
	return c.run(name)
}

func (c *controller) run(name string) engine.Run {
	c.t.Helper()
	current, err := c.store.Context(c.t.Context(), name)
	if err != nil {
		c.t.Fatal(err)
	}
	r, err := c.store.Run(c.t.Context(), current.Status.CurrentRun)
	if err != nil {
		c.t.Fatal(err)
	}
	status, err := json.Marshal(r.Status)
	if err != nil {
		c.t.Fatal(err)
	}
	if strings.Contains(string(status), runnerSecret) {
		c.t.Error("the status of the run has a secret value")
	}
	return r
}

// started waits until windsor runs, and returns the process of the runner.
func (c *controller) started(command string) *runnertest.Process {
	c.t.Helper()
	p, err := c.runner.Process(command)
	if err != nil {
		c.t.Fatal(err)
	}
	for !strings.Contains(p.Output(), "Waiting") {
		if _, err := p.Wait(shortly(c.t)); err == nil {
			c.t.Fatalf("the runner ended before windsor waited:\n%s", p.Output())
		}
	}
	return p
}

func shortly(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

// wantExit wants the exit code of a process, and no secret value in its output.
func wantExit(t *testing.T, p *runnertest.Process, want int) {
	t.Helper()
	code, err := p.Wait(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if code != want {
		t.Errorf("the exit code of the runner is %d, want %d:\n%s", code, want, p.Output())
	}
	if strings.Contains(p.Output(), runnerSecret) {
		t.Error("the output has a secret value")
	}
}

func wantPhase(t *testing.T, r engine.Run, want engine.Phase) {
	t.Helper()
	if r.Status.Phase != want {
		status, _ := json.Marshal(r.Status)
		t.Fatalf("the phase is %s, want %s: %s", r.Status.Phase, want, status)
	}
}

// TestRunner runs the engine, its endpoint, the runner program, and the stub.
func TestRunner(t *testing.T) {
	program := filepath.Join(t.TempDir(), "runner")
	build := exec.Command("go", "build", "-o", program, "github.com/windsorcli/controller/cmd/runner") //nolint:gosec // The path is a new directory.
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the runner: %v\n%s", err, out)
	}

	t.Run("applies", func(t *testing.T) {
		c := newController(t, program, "plan: {skipPull: true}")
		wantPhase(t, c.finish("test"), engine.PhaseApplied)
	})

	t.Run("signal", func(t *testing.T) {
		c := newController(t, program, "plan: {skipPull: true, wait: 5m}")
		command := c.next("test")
		p := c.started(command)
		if err := c.runner.Stop(t.Context(), command); err != nil {
			t.Fatal(err)
		}
		wantExit(t, p, runner.ExitFailed)
		r := c.finish("test")
		wantPhase(t, r, engine.PhaseFailed)
		if o := r.Status.Plan.Outcome; o == nil || o.Error == nil || o.Error.Class != "Stopped" {
			t.Errorf("the outcome is %+v, want the one that windsor wrote after the signal", o)
		}
	})

	t.Run("second process", func(t *testing.T) {
		c := newController(t, program, "plan: {skipPull: true, wait: 5s}")
		command := c.next("test")
		first := c.started(command)
		second, err := c.runner.Again(command)
		if err != nil {
			t.Fatal(err)
		}
		wantExit(t, second, runner.ExitNotStarted)
		if strings.Contains(second.Output(), "Waiting") {
			t.Errorf("the second process started windsor:\n%s", second.Output())
		}
		if _, err := first.Wait(shortly(t)); err == nil {
			t.Error("the first process ended before the second one, so the test shows nothing")
		}
		wantExit(t, first, runner.ExitOK)
		wantPhase(t, c.finish("test"), engine.PhaseApplied)
	})

	t.Run("unknown schema version", func(t *testing.T) {
		c := newController(t, program, "plan: {skipPull: true, patch: {schemaVersion: 99}}")
		r := c.finish("test")
		wantPhase(t, r, engine.PhaseFailed)
		message := r.Status.Condition(engine.ConditionReady).Message
		if !strings.Contains(message, "schemaVersion 99") || !strings.Contains(message, "schemaVersion 1") {
			t.Errorf("the message does not have both versions: %s", message)
		}
	})

	t.Run("wrong sender", func(t *testing.T) {
		c := newController(t, program, "plan: {skipPull: true, wait: 5s}")
		first := c.started(c.next("test"))
		run := c.run("test")

		c.handOff("other")
		other, err := c.runner.Process(c.next("other"))
		if err != nil {
			t.Fatal(err)
		}
		for name, test := range map[string]struct {
			token, run, step string
			want             int
		}{
			"no token":       {"", run.Name, "plan", http.StatusUnauthorized},
			"unknown sender": {"unknown", run.Name, "plan", http.StatusUnauthorized},
			"another run":    {"token-" + other.UID, run.Name, "plan", http.StatusForbidden},
			"another step":   {"token-" + first.UID, run.Name, "apply", http.StatusForbidden},
		} {
			if got := c.send(test.token, test.run, test.step); got != test.want {
				t.Errorf("%s: the status is %d, want %d", name, got, test.want)
			}
		}
		if o := c.run("test").Status.Plan.Outcome; o != nil {
			t.Errorf("the run took an outcome of a wrong sender: %+v", o)
		}
		wantExit(t, first, runner.ExitOK)
		wantPhase(t, c.finish("test"), engine.PhaseApplied)
		c.finish("other")
	})

	t.Run("lost answer to an outcome", func(t *testing.T) {
		c := newController(t, program, "plan: {skipPull: true}")
		c.endpoint.LoseOutcome(1)
		wantPhase(t, c.finish("test"), engine.PhaseApplied)
		if _, outcomes := c.endpoint.Requests(); outcomes != 3 {
			t.Errorf("the endpoint got %d outcomes, want two for the plan and one for the apply", outcomes)
		}
	})

	t.Run("restart of the controller", func(t *testing.T) {
		c := newController(t, program, "plan: {skipPull: true, wait: 1s}")
		p := c.started(c.next("test"))
		c.endpoint.Stop()
		for !strings.Contains(p.Output(), "the controller did not answer") {
			if _, err := p.Wait(shortly(t)); err == nil {
				t.Fatalf("the runner ended while the controller was away:\n%s", p.Output())
			}
		}
		c.restart()
		c.endpoint.Start()
		wantExit(t, p, runner.ExitOK)
		wantPhase(t, c.finish("test"), engine.PhaseApplied)
	})

	t.Run("lost answer to the input", func(t *testing.T) {
		c := newController(t, program, "plan: {skipPull: true}")
		c.endpoint.LoseInput(1)
		r := c.finish("test")
		wantPhase(t, r, engine.PhaseFailed)
		if reason := r.Status.Condition(engine.ConditionReady).Reason; reason != engine.ReasonCommandLost {
			t.Errorf("the reason is %s, want %s", reason, engine.ReasonCommandLost)
		}
	})

	t.Run("no outcome", func(t *testing.T) {
		c := newController(t, program, "plan: {exitWithoutDocument: true}")
		command := c.next("test")
		p, err := c.runner.Process(command)
		if err != nil {
			t.Fatal(err)
		}
		wantExit(t, p, runner.ExitNoOutcome)
		wantPhase(t, c.finish("test"), engine.PhaseFailed)
		if _, outcomes := c.endpoint.Requests(); outcomes != 0 {
			t.Errorf("the runner sent %d outcomes, want none", outcomes)
		}
	})
}

// send sends an outcome that is not from a runner, and returns the status.
func (c *controller) send(token, run, step string) int {
	c.t.Helper()
	ca, err := os.ReadFile(c.endpoint.CAFile)
	if err != nil {
		c.t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13},
	}}
	request, err := http.NewRequestWithContext(c.t.Context(), http.MethodPost,
		c.endpoint.URL+"/runs/"+run+"/"+step+"/outcome", strings.NewReader(`{"schemaVersion":1,"result":"Failed"}`))
	if err != nil {
		c.t.Fatal(err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	answer, err := client.Do(request)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = answer.Body.Close() }()
	_, _ = io.Copy(io.Discard, answer.Body)
	return answer.StatusCode
}
