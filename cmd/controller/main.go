// Command controller applies the cluster layer of a Windsor context from inside
// the cluster.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/rest"

	"github.com/windsorcli/controller/internal/buildinfo"
	"github.com/windsorcli/controller/internal/exchange"
	"github.com/windsorcli/controller/internal/kube"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, func(ctx context.Context, o kube.Options) error {
		config, err := rest.InClusterConfig()
		if err != nil {
			return fmt.Errorf("find the cluster of this pod: %w", err)
		}
		return kube.Run(ctx, config, o)
	})
	stop()
	os.Exit(code)
}

// run reads the arguments and starts the controller. It returns 0 after a
// signal, 2 for a wrong argument, and 1 for any other error.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, start func(context.Context, kube.Options) error) int {
	o, version, err := parse(args, stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	case version:
		_, _ = fmt.Fprintln(stdout, buildinfo.Line("controller"))
		return 0
	}
	o.Log = slog.New(slog.NewJSONHandler(stderr, nil))
	if err := start(ctx, o); err != nil {
		o.Log.Error("the controller stopped", "error", err)
		return 1
	}
	return 0
}

func parse(args []string, stderr io.Writer) (o kube.Options, version bool, err error) {
	flags := flag.NewFlagSet("controller", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.BoolVar(&version, "version", false, "print the version and exit")
	flags.StringVar(&o.Namespace, "namespace", "system-gitops", "namespace of Flux, which has the contexts and their Jobs")
	flags.StringVar(&o.Service, "service", "windsor-controller", "name of the Service in front of the runner endpoint")
	flags.StringVar(&o.EndpointAddress, "endpoint-address", exchange.DefaultAddress, "address of the runner endpoint")
	flags.StringVar(&o.MetricsAddress, "metrics-address", ":8080", "address of the metrics, or 0 to turn them off")
	flags.StringVar(&o.HealthAddress, "health-address", ":8081", "address of the health probes")
	flags.StringVar(&o.Job.Image, "runner-image", "", "image of the Jobs, which has the runner and windsor (required)")
	flags.StringVar(&o.Job.PlanServiceAccount, "plan-service-account", "windsor-plan", "ServiceAccount of the plan Jobs")
	flags.StringVar(&o.Job.ApplyServiceAccount, "apply-service-account", "windsor-apply", "ServiceAccount of the apply Jobs")
	flags.DurationVar(&o.UnusedSecretAge, "unused-secret-age", time.Hour, "age at which a handoff Secret that nothing uses is deleted")
	flags.StringVar(&o.AlertSecret, "alert-secret", "windsor-alerts",
		"Secret with the keys slack-url, webhook-url, and webhook-key; empty turns alerts off")
	flags.DurationVar(&o.Job.PlanTimeout, "plan-timeout", 10*time.Minute, "time limit of a plan Job")
	flags.DurationVar(&o.Job.ApplyTimeout, "apply-timeout", time.Hour, "time limit of an apply Job")
	flags.DurationVar(&o.Job.StopTimeout, "stop-timeout", time.Minute, "time that a stopped Job has to end windsor and send its outcome")
	o.Job.Memory = resource.MustParse("1Gi")
	flags.Func("job-memory", "memory limit of a Job (default 1Gi)", func(value string) error {
		quantity, err := resource.ParseQuantity(value)
		o.Job.Memory = quantity
		return err
	})

	if err := flags.Parse(args); err != nil {
		return o, false, err
	}
	problem := ""
	switch {
	case flags.NArg() > 0:
		problem = fmt.Sprintf("unexpected argument %q", flags.Arg(0))
	case !version && o.Job.Image == "":
		problem = "--runner-image is missing"
	}
	if problem != "" {
		_, _ = fmt.Fprintf(stderr, "controller: %s\n", problem)
		return o, false, errors.New(problem)
	}
	return o, version, nil
}
