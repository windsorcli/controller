package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

const usage = `Usage:
  handoff apply --context <file> [--patch <yaml>] [--secrets <file>] [--digest <source>=<digest>]...
  handoff input --name <context> [--namespace <namespace>]

apply writes the Secret and the Context, and prints their names as JSON. It
first applies the merge patch of --patch, in YAML or JSON, to the Context in the file.
input prints the input.json of a Context in the cluster.
Both use the cluster of the environment variable KUBECONFIG.
`

type options struct {
	contextFile, secretsFile string
	patch                    string
	digests                  map[string]string
	namespace, name          string
}

// Run runs the command line in args and returns the exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	opts := options{digests: map[string]string{}}
	flags := flag.NewFlagSet("handoff "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { _, _ = fmt.Fprint(stderr, usage) }

	var command func(context.Context, client.Client, options) (any, error)
	switch args[0] {
	case "apply":
		command = runApply
		flags.StringVar(&opts.contextFile, "context", "", "the YAML file of the Context")
		flags.StringVar(&opts.patch, "patch", "", "a merge patch for the Context, in YAML or JSON")
		flags.StringVar(&opts.secretsFile, "secrets", "", "the YAML file with the secret values")
		flags.Func("digest", "set the digest of a source", func(value string) error {
			name, digest, ok := strings.Cut(value, "=")
			if !ok || name == "" || digest == "" {
				return errors.New("write it as <source>=<digest>")
			}
			opts.digests[name] = digest
			return nil
		})
	case "input":
		command = runInput
		flags.StringVar(&opts.name, "name", "", "the name of the Context")
		flags.StringVar(&opts.namespace, "namespace", contract.DefaultNamespace, "the namespace of the Context")
	default:
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	switch err := flags.Parse(args[1:]); {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	case flags.NArg() > 0:
		_, _ = fmt.Fprintf(stderr, "handoff: unexpected argument %q\n", flags.Arg(0))
		return 2
	}

	c, err := connect()
	if err == nil {
		var result any
		if result, err = command(ctx, c, opts); err == nil {
			err = json.NewEncoder(stdout).Encode(result)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "handoff: %v\n", err)
		return 1
	}
	return 0
}

// connect refuses to use the default kubeconfig, because its current context
// can be a cluster that is not for tests.
func connect() (client.Client, error) {
	path := os.Getenv("KUBECONFIG")
	if path == "" {
		return nil, errors.New("KUBECONFIG is not set. Set it to the kubeconfig of the test cluster")
	}
	config, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		return nil, err
	}
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		return nil, err
	}
	return client.New(config, client.Options{Scheme: scheme})
}

func runApply(ctx context.Context, c client.Client, opts options) (any, error) {
	if opts.contextFile == "" {
		return nil, errors.New("apply needs --context")
	}
	var want v1alpha1.Context
	if err := readContext(opts.contextFile, opts.patch, &want); err != nil {
		return nil, err
	}
	if want.APIVersion != v1alpha1.GroupVersion.String() || want.Kind != "Context" {
		return nil, fmt.Errorf("%s is not a Context of %s", opts.contextFile, v1alpha1.GroupVersion)
	}
	if err := setDigests(want.Spec.Blueprint.Sources, opts.digests); err != nil {
		return nil, err
	}
	var file struct {
		Secrets []contract.Secret `json:"secrets"`
	}
	if opts.secretsFile != "" {
		if err := readYAML(opts.secretsFile, &file); err != nil {
			return nil, err
		}
	}
	return Apply(ctx, c, &want, file.Secrets)
}

func runInput(ctx context.Context, c client.Client, opts options) (any, error) {
	if opts.name == "" {
		return nil, errors.New("input needs --name")
	}
	return Input(ctx, c, opts.namespace, opts.name)
}

// readContext refuses a field in the file or the patch that a Context does not
// have.
func readContext(path, patch string, want *v1alpha1.Context) error {
	data, err := os.ReadFile(path) //nolint:gosec // The path is an argument of the command.
	if err != nil {
		return err
	}
	if patch != "" {
		var object, change map[string]any
		if err := yaml.Unmarshal(data, &object); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err := yaml.Unmarshal([]byte(patch), &change); err != nil {
			return fmt.Errorf("--patch: %w", err)
		}
		if data, err = json.Marshal(contract.MergePatch(object, change)); err != nil {
			return err
		}
	}
	if err := yaml.UnmarshalStrict(data, want); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func setDigests(sources []v1alpha1.Source, digests map[string]string) error {
	found := 0
	for i := range sources {
		if digest, ok := digests[sources[i].Name]; ok {
			sources[i].Digest = v1alpha1.Digest(digest)
			found++
		}
	}
	if found != len(digests) {
		return errors.New("--digest names a source that the blueprint does not have")
	}
	return nil
}

func readYAML(path string, v any) error {
	data, err := os.ReadFile(path) //nolint:gosec // The path is an argument of the command.
	if err != nil {
		return err
	}
	if err := yaml.UnmarshalStrict(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
