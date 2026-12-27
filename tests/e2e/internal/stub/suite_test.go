package stub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

var (
	k8s client.Client
	// admin and reader are kubeconfigs. A reader has only the rights that a
	// test grants to the group readers.
	admin, reader []byte
	// binary is the compiled stub, for the tests that need a process.
	binary string
)

func TestMain(m *testing.M) {
	log.SetLogger(logr.Discard())
	code, err := runSuite(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func runSuite(m *testing.M) (code int, err error) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		return 1, fmt.Errorf("KUBEBUILDER_ASSETS is not set. Run 'task test', which downloads the API server and sets it")
	}
	dir, err := os.MkdirTemp("", "stub-")
	if err != nil {
		return 1, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	binary = filepath.Join(dir, "windsor")
	build := exec.Command("go", "build", "-o", binary, "../../cmd/windsor") //nolint:gosec // The path is a new directory.
	if out, err := build.CombinedOutput(); err != nil {
		return 1, fmt.Errorf("build the stub: %w\n%s", err, out)
	}

	env := &envtest.Environment{}
	config, err := env.Start()
	if err != nil {
		return 1, fmt.Errorf("start the API server: %w", err)
	}
	defer func() {
		if stopErr := env.Stop(); stopErr != nil {
			fmt.Fprintln(os.Stderr, "stop the API server:", stopErr)
		}
	}()
	if k8s, err = client.New(config, client.Options{}); err != nil {
		return 1, err
	}
	for name, kubeconfig := range map[string]*[]byte{"admin": &admin, "reader": &reader} {
		group := "readers"
		if name == "admin" {
			group = "system:masters"
		}
		user, err := env.AddUser(envtest.User{Name: name, Groups: []string{group}}, nil)
		if err != nil {
			return 1, err
		}
		if *kubeconfig, err = user.KubeConfig(); err != nil {
			return 1, err
		}
	}
	return m.Run(), nil
}

// fixture is an input directory, with its script in the namespace of Flux.
type fixture struct {
	t         *testing.T
	dir       string
	namespace string
	input     contract.Input
}

// newFixture writes an input for a context in a new namespace. The input has
// one Git source, so that a plan pulls nothing, and no Kustomization.
func newFixture(t *testing.T, script string) *fixture {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "stub-"}}
	if err := k8s.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, dir: t.TempDir(), namespace: ns.Name}
	f.input = contract.Input{
		SchemaVersion: contract.SchemaVersion,
		Context:       contract.InputContext{Name: "test", ID: "test1", GitopsNamespace: ns.Name},
		Prune:         true,
	}
	f.writeInput()
	f.write("kubeconfig", admin)
	f.script(script)
	return f
}

func (f *fixture) write(name string, data []byte) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), data, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) writeInput() {
	f.t.Helper()
	data, err := json.Marshal(f.input)
	if err != nil {
		f.t.Fatal(err)
	}
	f.write("input.json", data)
}

// script creates or replaces the script of the context.
func (f *fixture) script(text string) {
	f.t.Helper()
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: ScriptName(f.input.Context.Name)},
		Data:       map[string]string{scriptKey: text},
	}
	err := k8s.Create(f.t.Context(), cm)
	if errors.IsAlreadyExists(err) {
		err = k8s.Update(f.t.Context(), cm)
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) args(command string) []string {
	args := []string{command, "kustomize", "--from", f.dir, "--outcome", f.path(command)}
	if command == contract.CommandApply {
		args = append(args, "--plan", f.path(contract.CommandPlan))
	}
	return args
}

func (f *fixture) path(command string) string { return filepath.Join(f.dir, command+".json") }

// outcome is the end of one command. doc is nil when there is no document.
type outcome struct {
	code           int
	doc            *contract.Document
	raw            []byte
	stdout, stderr string
}

// run runs a command in this process, and checks its document.
func (f *fixture) run(command string) outcome {
	f.t.Helper()
	return f.runContext(f.t.Context(), command)
}

func (f *fixture) runContext(ctx context.Context, command string) outcome {
	f.t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(ctx, f.args(command), &stdout, &stderr)
	return f.read(command, code, stdout.String(), stderr.String())
}

func (f *fixture) read(command string, code int, stdout, stderr string) outcome {
	f.t.Helper()
	out := outcome{code: code, stdout: stdout, stderr: stderr}
	data, err := os.ReadFile(f.path(command))
	if os.IsNotExist(err) {
		return out
	}
	if err != nil {
		f.t.Fatal(err)
	}
	out.raw, out.doc = data, &contract.Document{}
	if err := json.Unmarshal(data, out.doc); err != nil {
		out.doc = nil
	}
	return out
}

// good runs a command that must succeed with a valid document.
func (f *fixture) good(command string) contract.Document {
	f.t.Helper()
	out := f.run(command)
	if out.code != 0 || out.doc == nil || out.doc.Result != contract.ResultSucceeded {
		f.t.Fatalf("%s: exit code %d, stderr %s, document %s", command, out.code, out.stderr, out.raw)
	}
	if err := contract.Validate(out.raw); err != nil {
		f.t.Fatal(err)
	}
	return *out.doc
}

// bad runs a command that must fail with a class and a valid document.
func (f *fixture) bad(command, class string) contract.Document {
	f.t.Helper()
	return f.failed(f.run(command), class)
}

func (f *fixture) failed(out outcome, class string) contract.Document {
	f.t.Helper()
	if out.code != 1 || out.doc == nil || out.doc.Error == nil || out.doc.Error.Class != class {
		f.t.Fatalf("want %s: exit code %d, stderr %s, document %s", class, out.code, out.stderr, out.raw)
	}
	if err := contract.Validate(out.raw); err != nil {
		f.t.Fatal(err)
	}
	return *out.doc
}
