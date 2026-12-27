// Package probe checks parts of the test cluster that a Chainsaw assertion
// cannot read.
package probe

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

// ControllerLabel selects the pods of the controller.
const ControllerLabel = "e2e.windsorcli.dev/controller=true"

const usage = `usage:
  probe metrics [--timeout 30s] '<name>{<label>="<value>"} =|>|< <number or time>'...
  probe leaks --value <file>
  probe rights --as <user> --expect <file>
  probe run-again <job>
`

type prober struct {
	config    *rest.Config
	client    kubernetes.Interface
	dynamic   dynamic.Interface
	namespace string
	stdout    io.Writer
}

// Run runs one check. It returns 0 when the check holds, 1 when it does not, and
// 2 when the arguments are wrong. run-again returns the exit code of the
// command that it runs.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { _, _ = fmt.Fprint(stderr, usage) }
	timeout := flags.Duration("timeout", 30*time.Second, "")
	value := flags.String("value", "", "")
	user := flags.String("as", "", "")
	expect := flags.String("expect", "", "")
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}

	var check func(p *prober) error
	switch rest := flags.Args(); {
	case args[0] == "metrics" && len(rest) > 0:
		expected, err := parseExpectations(rest)
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 2
		}
		check = func(p *prober) error { return p.metrics(ctx, expected, *timeout) }
	case args[0] == "leaks" && *value != "" && len(rest) == 0:
		check = func(p *prober) error { return p.leaks(ctx, *value) }
	case args[0] == "rights" && *user != "" && *expect != "" && len(rest) == 0:
		check = func(p *prober) error { return p.rights(ctx, *user, *expect) }
	case args[0] == "run-again" && len(rest) == 1:
		check = func(p *prober) error { return p.runAgain(ctx, rest[0]) }
	default:
		flags.Usage()
		return 2
	}

	p, err := connect(stdout)
	if err == nil {
		err = check(p)
	}
	var exit exitError
	if errors.As(err, &exit) {
		return exit.code
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func connect(stdout io.Writer) (*prober, error) {
	path := os.Getenv("KUBECONFIG")
	if path == "" {
		return nil, errors.New("KUBECONFIG is not set. Set it to the kubeconfig of the test cluster")
	}
	config, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		return nil, err
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	objects, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	return &prober{config: config, client: client, dynamic: objects, namespace: contract.DefaultNamespace, stdout: stdout}, nil
}

func (p *prober) pods(ctx context.Context, selector string) ([]corev1.Pod, error) {
	list, err := p.client.CoreV1().Pods(p.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}
