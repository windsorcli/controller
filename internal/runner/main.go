package runner

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/windsorcli/controller/internal/buildinfo"
	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/exchange"
)

// The exit codes of the program. ExitOK and ExitFailed mean that the controller
// accepted the outcome.
const (
	// ExitOK means that windsor ended with the exit code 0.
	ExitOK = 0
	// ExitFailed means that windsor ended with another exit code.
	ExitFailed = 1
	// ExitUsage means that an argument is not valid.
	ExitUsage = 2
	// ExitNotStarted means that windsor did not start. The controller refused the
	// input, a signal came first, or the container is not set up correctly.
	ExitNotStarted = 3
	// ExitNoOutcome means that windsor ended and wrote no outcome document.
	ExitNoOutcome = 4
	// ExitNotAccepted means that the controller refused the outcome.
	ExitNotAccepted = 5
)

// Main is the program. It returns the exit code. Windsor writes to the same two
// files. rights gives the plan Job its rights after an apply. An argument MUST NOT
// have a secret value in it, because every process in the container can read the
// arguments.
func Main(args []string, stdout, stderr *os.File, rights PlanRights) int {
	signals := make(chan os.Signal, 16)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)

	flags := flag.NewFlagSet("runner", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var (
		o       options
		step    string
		account string
	)
	version := flags.Bool("version", false, "print the version and exit")
	flags.StringVar(&o.client.URL, "controller", "https://windsor-controller.system-gitops.svc", "the `URL` of the controller")
	flags.StringVar(&o.client.Run, "run", "", "the `name` of the run")
	flags.StringVar(&step, "step", "", "the step of the run: plan or apply")
	flags.StringVar(&o.client.TokenFile, "token-file", "/var/run/secrets/windsor-controller/token", "the `file` with the token for the controller")
	flags.StringVar(&o.client.CAFile, "ca-file", "/var/run/secrets/windsor-controller/ca.crt", "the `file` with the CA certificate of the controller")
	flags.StringVar(&o.kubeconfig, "kubeconfig", "", "the kubeconfig `file` for windsor. The default is the service account of the pod")
	flags.StringVar(&o.windsor, "windsor", "/usr/local/bin/windsor", "the `file` of the windsor program")
	flags.StringVar(&o.workDir, "work-dir", "/var/run/windsor", "the `directory` for the input and the outcome. It holds secret values, so it needs to be in memory")
	flags.StringVar(&account, "plan-service-account", "", "the `namespace/name` of the ServiceAccount that gets the right to read the Secrets of windsor after an apply. The default is none")
	switch err := flags.Parse(args); {
	case errors.Is(err, flag.ErrHelp):
		return ExitOK
	case err != nil:
		return ExitUsage
	case flags.NArg() > 0:
		_, _ = fmt.Fprintf(stderr, "runner: unexpected argument %q\n", flags.Arg(0))
		return ExitUsage
	case *version:
		_, _ = fmt.Fprintln(stdout, buildinfo.Line("runner"))
		return ExitOK
	}
	if account != "" {
		namespace, name, ok := strings.Cut(account, "/")
		if !ok || namespace == "" || name == "" || strings.Contains(name, "/") {
			_, _ = fmt.Fprintf(stderr, "runner: --plan-service-account is %q and has to be namespace/name\n", account)
			return ExitUsage
		}
		o.planAccount = engine.ObjectName{Namespace: namespace, Name: name}
	}
	o.client.Kind = engine.CommandKind(step)
	client, err := exchange.NewClient(o.client)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "runner: %v\n", err)
		return ExitUsage
	}

	r := &runner{
		options: o,
		client:  client,
		rights:  rights,
		log:     slog.New(slog.NewTextHandler(stderr, nil)),
		stdout:  stdout,
		stderr:  stderr,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.relay.stop = cancel
	go func() {
		for s := range signals {
			r.log.Info("the runner got a signal", "signal", s.String())
			r.relay.deliver(s)
		}
	}()
	return r.run(ctx)
}
