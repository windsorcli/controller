// Package windsorproject runs a released windsor in a project of its own, with a
// cluster that windsor makes in Docker. The tests with a name that starts with
// windsor- use it.
package windsorproject

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/windsorcli/controller/api/v1alpha1"
)

const usage = `Usage:
  windsor-project bootstrap
  windsor-project windsor [--answer <text>] [--kill-at-run] -- <argument>...
  windsor-project upgrade
  windsor-project set <key>=<value>...
  windsor-project change
  windsor-project destroy
  windsor-project record
  windsor-project check-removed
  windsor-project down

bootstrap makes the project and runs windsor bootstrap.
windsor runs windsor in the project. With --answer, windsor gets a terminal, and
the text is the answer to its question. With --kill-at-run, windsor gets SIGKILL
when a new Run is in the cluster and has not ended, and the output is the name of the Run.
upgrade runs windsor upgrade with the newer version of the source core.
set changes values.yaml of the context. change sets the values that add a
Kustomization to the context.
destroy runs windsor destroy, and fails when no Job runs at the start or when a
Job disappears before it ends.
record writes a list of the objects that the controller needs. check-removed
fails when one of them is in the cluster.
down destroys the context and removes the project. With no project, it does nothing.

The environment variable E2E_WINDSOR has the path of windsor.
`

// contextName is the name of the Windsor context. Each test uses the kubeconfig
// in the folder of this context.
const contextName = "e2e"

// Paths from the folder of a test, which is the working directory of its commands.
const (
	projectDir = "../../../bin/e2e-windsor-project"
	configFile = "../shared/windsor-context.yaml"
)

type config struct {
	// Core has the two versions of the source core.
	Core struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"core"`
	// Set has the values of the context at bootstrap, as <key>=<value>.
	Set []string `json:"set"`
	// Change has values that add a Kustomization, as <key>=<value>.
	Change []string `json:"change"`
}

type project struct {
	windsor string
	dir     string
	config  config
	stdout  io.Writer
	connect func() (client.WithWatch, error)
}

// Run runs the command line in args and returns the exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	dir, err := filepath.Abs(projectDir)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	p := &project{windsor: os.Getenv("E2E_WINDSOR"), dir: dir, stdout: stdout}
	p.connect = p.cluster
	return p.run(ctx, args, configFile, stderr)
}

func (p *project) run(ctx context.Context, args []string, configFile string, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	flags := flag.NewFlagSet("windsor-project "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { _, _ = fmt.Fprint(stderr, usage) }
	var answer string
	var killAtRun bool
	if args[0] == "windsor" {
		flags.StringVar(&answer, "answer", "", "")
		flags.BoolVar(&killAtRun, "kill-at-run", false, "")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}

	rest := flags.Args()
	needsWindsor := true
	var command func(context.Context) error
	switch {
	case args[0] == "windsor" && len(rest) > 0 && killAtRun && answer == "":
		command = func(ctx context.Context) error { return p.killAtRun(ctx, rest) }
	case args[0] == "windsor" && len(rest) > 0 && !killAtRun:
		command = func(ctx context.Context) error { return p.exec(ctx, answer, rest...) }
	case args[0] == "set" && len(rest) > 0:
		needsWindsor = false
		command = func(context.Context) error { return p.set(rest) }
	case len(rest) > 0:
		flags.Usage()
		return 2
	case args[0] == "bootstrap":
		command = p.bootstrap
	case args[0] == "upgrade":
		command = func(ctx context.Context) error {
			return p.exec(ctx, "", "upgrade", "--yes", "--source", "core="+p.config.Core.To)
		}
	case args[0] == "change":
		needsWindsor = false
		command = func(context.Context) error { return p.set(p.config.Change) }
	case args[0] == "destroy":
		command = p.destroy
	case args[0] == "record":
		needsWindsor = false
		command = p.record
	case args[0] == "check-removed":
		needsWindsor = false
		command = p.checkRemoved
	case args[0] == "down":
		if _, err := os.Stat(p.dir); errors.Is(err, os.ErrNotExist) {
			return 0
		}
		command = p.down
	default:
		flags.Usage()
		return 2
	}

	err := p.load(configFile, needsWindsor)
	if err == nil {
		err = command(ctx)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func (p *project) load(configFile string, needsWindsor bool) error {
	if needsWindsor && p.windsor == "" {
		return errors.New("E2E_WINDSOR is not set. Set it to the path of a released windsor that can hand over to the controller")
	}
	data, err := os.ReadFile(configFile) //nolint:gosec // The path is a constant.
	if err != nil {
		return err
	}
	if err := yaml.UnmarshalStrict(data, &p.config); err != nil {
		return fmt.Errorf("%s: %w", configFile, err)
	}
	return nil
}

func (p *project) contextDir() string {
	return filepath.Join(p.dir, "contexts", contextName)
}

func (p *project) cluster() (client.WithWatch, error) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			return nil, err
		}
	}
	config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(p.contextDir(), ".kube", "config"))
	if err != nil {
		return nil, err
	}
	return client.NewWithWatch(config, client.Options{Scheme: scheme})
}

// set writes each <key>=<value> to values.yaml. The dots of a key separate the
// levels, and a value is YAML.
func (p *project) set(pairs []string) error {
	file := filepath.Join(p.contextDir(), "values.yaml")
	data, err := os.ReadFile(file) //nolint:gosec // The path is in the project.
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	values := map[string]any{}
	if err := yaml.Unmarshal(data, &values); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if values == nil {
		values = map[string]any{}
	}
	for _, pair := range pairs {
		key, text, ok := strings.Cut(pair, "=")
		if !ok || key == "" {
			return fmt.Errorf("%q is not <key>=<value>", pair)
		}
		var value any
		if err := yaml.Unmarshal([]byte(text), &value); err != nil {
			return fmt.Errorf("the value of %s: %w", key, err)
		}
		levels := strings.Split(key, ".")
		parent := values
		for _, level := range levels[:len(levels)-1] {
			child, ok := parent[level].(map[string]any)
			if !ok {
				child = map[string]any{}
				parent[level] = child
			}
			parent = child
		}
		parent[levels[len(levels)-1]] = value
	}
	if data, err = yaml.Marshal(values); err != nil {
		return err
	}
	return os.WriteFile(file, data, 0o600)
}
