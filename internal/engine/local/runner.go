//go:build unix

// Package local is an [engine.Runner] for tests that starts each command as a
// process on this computer. It MUST NOT get into an image, which lint enforces.
package local

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/windsorcli/controller/internal/engine"
)

// Options are what a [Runner] needs.
type Options struct {
	Exchange engine.Exchange
	// Program is the path of windsor.
	Program string
	// Env returns more environment variables for a command. It can be nil.
	Env func(engine.Command) []string
	// Dir is the directory for the files of the commands. The runner removes the
	// files of a command before the command ends.
	Dir string
	// Grace is the time between the signal to stop and the signal to kill. The
	// default is 10 seconds.
	Grace time.Duration
}

// Runner starts processes. A command is the leader of a process group, and the
// runner kills the group when the leader ends. A process that leaves the group
// keeps running.
//
// The runner remembers its commands only in memory. Call [Runner.Close] before
// the program ends.
type Runner struct {
	options Options

	mu       sync.Mutex
	commands map[string]*command
	closed   bool
}

type command struct {
	engine.Command
	uid  string
	stop context.CancelFunc
	// done is closed when the command ended. The fields after it are set before.
	done    chan struct{}
	state   engine.State
	message string
}

var _ engine.Runner = (*Runner)(nil)

// New returns a runner with no commands.
func New(o Options) *Runner {
	if o.Grace == 0 {
		o.Grace = 10 * time.Second
	}
	return &Runner{options: o, commands: map[string]*command{}}
}

// Start implements [engine.Runner]. The command outlives ctx.
func (r *Runner) Start(_ context.Context, c engine.Command) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if started, ok := r.commands[c.Name]; ok {
		return started.uid, nil
	}
	if r.closed {
		return "", errors.New("the runner is closed")
	}
	ctx, stop := context.WithCancel(context.Background())
	started := &command{Command: c, uid: rand.Text(), stop: stop, done: make(chan struct{})}
	r.commands[c.Name] = started
	go func() {
		defer stop()
		defer close(started.done)
		started.state, started.message = r.run(ctx, started)
	}()
	return started.uid, nil
}

// Status implements [engine.Runner].
func (r *Runner) Status(_ context.Context, name string) (engine.Status, error) {
	c, err := r.find(name)
	if err != nil {
		return engine.Status{}, err
	}
	select {
	case <-c.done:
		return engine.Status{UID: c.uid, State: c.state, Message: c.message}, nil
	default:
		return engine.Status{UID: c.uid, State: engine.StateRunning}, nil
	}
}

// Wait implements [engine.Runner].
func (r *Runner) Wait(ctx context.Context, name string) (engine.Status, error) {
	c, err := r.find(name)
	if err != nil {
		return engine.Status{}, err
	}
	select {
	case <-c.done:
		return r.Status(ctx, name)
	case <-ctx.Done():
		return engine.Status{}, ctx.Err()
	}
}

// Stop implements [engine.Runner].
func (r *Runner) Stop(_ context.Context, name string) error {
	if c, err := r.find(name); err == nil {
		c.stop()
	}
	return nil
}

// Close stops every command and waits until they ended.
func (r *Runner) Close() {
	r.mu.Lock()
	r.closed = true
	commands := make([]*command, 0, len(r.commands))
	for _, c := range r.commands {
		commands = append(commands, c)
	}
	r.mu.Unlock()
	for _, c := range commands {
		c.stop()
	}
	for _, c := range commands {
		<-c.done
	}
}

func (r *Runner) find(name string) (*command, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.commands[name]
	if !ok {
		return nil, fmt.Errorf("command %s: %w", name, engine.ErrNotFound)
	}
	return c, nil
}

// run gets the input, runs the process, and sends the outcome. The process gets
// a signal when ctx ends.
func (r *Runner) run(ctx context.Context, c *command) (engine.State, string) {
	ref := engine.CommandRef{Run: c.Run, Kind: c.Kind, UID: c.uid}
	input, err := r.options.Exchange.Input(ctx, ref)
	if err != nil {
		return engine.StateLost, "it got no input"
	}
	dir, err := os.MkdirTemp(r.options.Dir, "command-")
	if err != nil {
		return engine.StateLost, "the runner cannot make a directory"
	}
	defer func() { _ = os.RemoveAll(dir) }()

	process, err := r.process(ctx, c, dir, input)
	if err != nil {
		return engine.StateLost, "the runner cannot write the input"
	}
	if err := process.Start(); err != nil {
		return engine.StateLost, "the process does not start"
	}
	err = process.Wait()
	// The group outlives its leader while another process is in it.
	_ = syscall.Kill(-process.Process.Pid, syscall.SIGKILL)

	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) && ctx.Err() == nil {
		return engine.StateLost, "the runner lost the process"
	}
	code := process.ProcessState.ExitCode()
	document, err := os.ReadFile(filepath.Join(dir, "outcome.json")) //nolint:gosec // The runner made the directory.
	switch {
	case err == nil:
		// The report belongs to a command that ended, so it does not stop with ctx.
		report := engine.Report{ExitCode: code, Document: document}
		if err := r.options.Exchange.Outcome(context.WithoutCancel(ctx), ref, report); err != nil {
			return engine.StateLost, "its outcome was not accepted"
		}
	case ctx.Err() != nil:
		return engine.StateLost, "it was stopped"
	case code < 0:
		return engine.StateExited, "a signal ended it"
	}
	return engine.StateExited, fmt.Sprintf("its exit code is %d", code)
}

// process writes the input to the directory and returns the process that reads
// it.
func (r *Runner) process(ctx context.Context, c *command, dir string, input engine.Input) (*exec.Cmd, error) {
	from := filepath.Join(dir, "input")
	if err := os.Mkdir(from, 0o700); err != nil {
		return nil, err
	}
	args := []string{string(c.Kind), "--from", from, "--outcome", filepath.Join(dir, "outcome.json")}
	files := map[string][]byte{filepath.Join(from, "input.json"): input.Document}
	if len(input.Secrets) > 0 {
		files[filepath.Join(from, "secrets.json")] = input.Secrets
	}
	if c.Kind == engine.CommandApply {
		plan := filepath.Join(dir, "plan.json")
		files[plan] = input.Plan
		args = append(args, "--plan", plan)
	}
	for path, data := range files {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return nil, err
		}
	}

	process := exec.CommandContext(ctx, r.options.Program, args...) //nolint:gosec // The test chooses the program.
	process.Dir = dir
	process.Env = os.Environ()
	if r.options.Env != nil {
		process.Env = append(process.Env, r.options.Env(c.Command)...)
	}
	process.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	process.Cancel = func() error { return syscall.Kill(-process.Process.Pid, syscall.SIGTERM) }
	process.WaitDelay = r.options.Grace
	return process, nil
}
