package probe

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// runAgain starts the command of the running pod of a Job a second time, in the
// same container. The command may end with any exit code, which it prints; it is
// an error when the command did not start.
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
	output, err := cmd.CombinedOutput()
	_, _ = fmt.Fprintf(p.stdout, "%s", output)
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	// kubectl prints this line, with the exit code of the command, only when the
	// command ran. The container runtime gives 126 and 127 when it cannot start.
	const line = "command terminated with exit code "
	code := exit.ExitCode()
	if !strings.Contains(string(output), line) || code == 126 || code == 127 {
		return fmt.Errorf("start the command again: %w", err)
	}
	return nil
}
