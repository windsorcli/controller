package runnertest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/runner"
)

// Options are what a [Runner] needs.
type Options struct {
	Endpoint *Endpoint
	// Program is the runner program, and Windsor is the program that it starts.
	Program string
	Windsor string
	// Args are more arguments for the runner program.
	Args []string
	// Env returns more environment variables for a command. It MAY be nil.
	Env func(engine.Command) []string
}

// Runner is an [engine.Runner] that runs the runner program as a local process.
type Runner struct {
	options Options
	t       testing.TB
	dir     string

	mu       sync.Mutex
	commands map[string]*Process
}

// Process is one process of the runner program.
type Process struct {
	UID string
	// TokenFile is the file that the process reads its token from.
	TokenFile string

	command engine.Command
	cmd     *exec.Cmd
	output  string
	ended   chan struct{}
	stopped bool
}

// NewRunner returns a runner. At the end of the test it kills the processes that
// still run, and wants a work directory with no files.
func NewRunner(t testing.TB, o Options) *Runner {
	t.Helper()
	r := &Runner{options: o, t: t, dir: t.TempDir(), commands: map[string]*Process{}}
	if err := os.Mkdir(r.workDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, p := range r.commands {
			select {
			case <-p.ended:
				continue
			default:
			}
			t.Errorf("the command %s still runs", p.command.Name)
			_ = p.cmd.Process.Kill()
			<-p.ended
		}
		entries, err := os.ReadDir(r.workDir())
		if err != nil || len(entries) != 0 {
			t.Errorf("the runner left the files %v: %v", entries, err)
		}
		if t.Failed() {
			for name, p := range r.commands {
				t.Logf("the output of %s:\n%s", name, p.Output())
			}
		}
	})
	return r
}

func (r *Runner) workDir() string { return filepath.Join(r.dir, "work") }

// Start implements [engine.Runner].
func (r *Runner) Start(_ context.Context, c engine.Command) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.commands[c.Name]; ok {
		return p.UID, nil
	}
	uid := fmt.Sprintf("uid-%d", len(r.commands)+1)
	token := filepath.Join(r.dir, uid+".token")
	r.options.Endpoint.Token("token-"+uid, engine.CommandRef{Run: c.Run, Kind: c.Kind, UID: uid})
	if err := os.WriteFile(token, []byte("token-"+uid+"\n"), 0o600); err != nil {
		return "", err
	}
	p, err := r.start(c, uid, token, uid+".log")
	if err != nil {
		return "", err
	}
	r.commands[c.Name] = p
	return uid, nil
}

// Again starts a second process of a command, which has the token, the work
// directory, and the arguments of the first one.
func (r *Runner) Again(name string) (*Process, error) {
	first, err := r.Process(name)
	if err != nil {
		return nil, err
	}
	return r.start(first.command, first.UID, first.TokenFile, first.UID+"-again.log")
}

func (r *Runner) start(c engine.Command, uid, token, output string) (*Process, error) {
	args := append([]string{
		"--controller", r.options.Endpoint.URL, "--ca-file", r.options.Endpoint.CAFile, "--token-file", token,
		"--run", c.Run, "--step", string(c.Kind), "--windsor", r.options.Windsor, "--work-dir", r.workDir(),
	}, r.options.Args...)
	p := &Process{
		UID: uid, TokenFile: token, command: c,
		cmd:    exec.Command(r.options.Program, args...), //nolint:gosec // The test gives the program.
		output: filepath.Join(r.dir, output),
		ended:  make(chan struct{}),
	}
	p.cmd.Env = os.Environ()
	if r.options.Env != nil {
		p.cmd.Env = append(p.cmd.Env, r.options.Env(c)...)
	}
	file, err := os.OpenFile(p.output, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	p.cmd.Stdout, p.cmd.Stderr = file, file
	if err := p.cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		_ = p.cmd.Wait()
		close(p.ended)
	}()
	return p, nil
}

// Process returns the first process of a command.
func (r *Runner) Process(name string) (*Process, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.commands[name]
	if !ok {
		return nil, engine.ErrNotFound
	}
	return p, nil
}

// Status implements [engine.Runner].
func (r *Runner) Status(_ context.Context, name string) (engine.Status, error) {
	p, err := r.Process(name)
	if err != nil {
		return engine.Status{}, err
	}
	select {
	case <-p.ended:
	default:
		return engine.Status{UID: p.UID, State: engine.StateRunning}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	status := engine.Status{UID: p.UID, State: engine.StateExited}
	switch code := p.cmd.ProcessState.ExitCode(); {
	case code == runner.ExitNotStarted || code == runner.ExitNotAccepted:
		status.State, status.Message = engine.StateLost, fmt.Sprintf("the runner ended with the exit code %d", code)
	case p.stopped && code != runner.ExitOK && code != runner.ExitFailed:
		status.State, status.Message = engine.StateLost, "it was stopped"
	default:
		status.Message = fmt.Sprintf("the runner ended with the exit code %d", code)
	}
	return status, nil
}

// Wait implements [engine.Runner].
func (r *Runner) Wait(ctx context.Context, name string) (engine.Status, error) {
	p, err := r.Process(name)
	if err != nil {
		return engine.Status{}, err
	}
	if _, err := p.Wait(ctx); err != nil {
		return engine.Status{}, err
	}
	return r.Status(ctx, name)
}

// Stop implements [engine.Runner]. It sends the signal of a stopped container.
func (r *Runner) Stop(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.commands[name]
	if !ok {
		return nil
	}
	p.stopped = true
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

// Wait returns the exit code when the process ends.
func (p *Process) Wait(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	select {
	case <-p.ended:
		return p.cmd.ProcessState.ExitCode(), nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// Output returns what the process and its windsor wrote.
func (p *Process) Output() string {
	data, err := os.ReadFile(p.output)
	if err != nil {
		return err.Error()
	}
	return string(data)
}
