package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"github.com/windsorcli/controller/internal/engine"
)

// relay sends each signal of the runner to windsor.
type relay struct {
	// stop ends the wait for the input.
	stop context.CancelFunc

	mu      sync.Mutex
	stopped bool
	process *os.Process
}

// deliver sends the signal to windsor while it runs. A signal that comes before
// windsor starts keeps it from starting, and one that comes after windsor ended
// changes nothing.
func (r *relay) deliver(s os.Signal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	r.stop()
	if r.process != nil {
		_ = r.process.Signal(s)
	}
}

// start starts the process, or returns an error when a signal came first.
func (r *relay) start(c *exec.Cmd) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return errors.New("a signal came first")
	}
	if err := c.Start(); err != nil {
		return err
	}
	r.process = c.Process
	return nil
}

// ended makes the relay forget the process.
func (r *relay) ended() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.process = nil
}

// windsorCommand runs windsor on the files and returns its exit code. The output
// of windsor goes to the output of the runner. Windsor leads a process group, and
// the runner kills what is left of the group when windsor ends, so that no
// process of the command changes the cluster after the outcome.
func (r *runner) windsorCommand(f files) (int, error) {
	kind := r.client.Kind()
	args := []string{string(kind), "kustomize", "--from", f.input(), "--outcome", f.outcome()}
	if kind == engine.CommandApply {
		args = append(args, "--plan", f.plan())
	}
	c := exec.Command(r.windsor, args...) //nolint:gosec // The arguments of the container name the program.
	c.Dir = f.dir
	c.Env = append(os.Environ(), "TMPDIR="+f.temp())
	c.Stdout = r.stdout
	c.Stderr = r.stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := r.relay.start(c); err != nil {
		return 0, err
	}
	r.log.Info("windsor started", "command", string(kind))
	status, err := waitFor(c.Process.Pid)
	r.relay.ended()
	_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	if err != nil {
		return 0, err
	}
	if status.Signaled() {
		return 128 + int(status.Signal()), nil
	}
	return status.ExitStatus(), nil
}

// waitFor waits until the child process pid ended, and returns how. It takes the
// status of every other child that ends before, because process 1 of a container
// gets children that it did not start, and an ended child stays in the process
// table until its parent takes its status. The program MUST NOT wait for a child
// anywhere else, because this loop can take its status first.
func waitFor(pid int) (syscall.WaitStatus, error) {
	for {
		var status syscall.WaitStatus
		ended, err := syscall.Wait4(-1, &status, 0, nil)
		switch {
		case errors.Is(err, syscall.EINTR):
		case err != nil:
			return 0, fmt.Errorf("wait for windsor: %w", err)
		case ended == pid:
			return status, nil
		}
	}
}
