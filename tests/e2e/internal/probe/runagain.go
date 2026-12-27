package probe

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
)

type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit code %d", e.code) }

// runAgain starts the command of the running pod of a Job a second time, in the
// same container.
func (p *prober) runAgain(ctx context.Context, job string) error {
	pods, err := p.pods(ctx, "batch.kubernetes.io/job-name="+job)
	if err != nil {
		return err
	}
	if len(pods) != 1 {
		return fmt.Errorf("the Job %s has %d pods, and not 1", job, len(pods))
	}
	container := pods[0].Spec.Containers[0]
	command := container.Command
	if len(command) == 0 {
		command = []string{"/runner"}
	}
	args := append([]string{"exec", "--namespace", p.namespace, pods[0].Name, "--container", container.Name, "--"}, command...)
	cmd := exec.CommandContext(ctx, "kubectl", append(args, container.Args...)...) //nolint:gosec // The command comes from the test cluster.
	cmd.Stdout, cmd.Stderr = p.stdout, p.stdout
	var exit *exec.ExitError
	if err := cmd.Run(); errors.As(err, &exit) {
		return exitError{exit.ExitCode()}
	} else if err != nil {
		return err
	}
	return nil
}
