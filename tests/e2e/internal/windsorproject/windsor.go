package windsorproject

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

const pollInterval = 200 * time.Millisecond

// destroyedFile is in the project after windsor destroyed the context.
const destroyedFile = "destroyed"

// removerImage is a stage of tests/e2e/windsor.Dockerfile.
const removerImage = "windsor-remover:dev"

// environment returns env with no variable that points windsor or its tools at
// another project or cluster. windsor asks a question only outside of a CI job.
func environment(env []string, terminal bool) []string {
	return slices.DeleteFunc(slices.Clone(env), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "KUBECONFIG", "TALOSCONFIG", "DOCKER_CONFIG":
			return true
		case "CI", "TF_BUILD", "GITHUB_ACTIONS":
			return terminal
		}
		return strings.HasPrefix(name, "WINDSOR_") || strings.HasPrefix(name, "TF_VAR_")
	})
}

func (p *project) command(ctx context.Context, terminal bool, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, p.windsor, args...) //nolint:gosec // The tests give the arguments.
	cmd.Dir = p.dir
	cmd.Env = environment(os.Environ(), terminal)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 30 * time.Second
	return cmd
}

// exec runs windsor and writes its output and its errors to stdout. With an
// answer, windsor has a terminal and reads the answer from it.
func (p *project) exec(ctx context.Context, answer string, args ...string) error {
	cmd := p.command(ctx, answer != "", args...)
	var err error
	if answer == "" {
		cmd.Stdout, cmd.Stderr = p.stdout, p.stdout
		err = cmd.Run()
	} else {
		err = runInTerminal(cmd, answer, p.stdout)
	}
	if err != nil {
		return fmt.Errorf("windsor %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

func runInTerminal(cmd *exec.Cmd, answer string, stdout io.Writer) error {
	terminal, err := pty.Start(cmd)
	if err != nil {
		return err
	}
	defer func() { _ = terminal.Close() }()
	if _, err := io.WriteString(terminal, answer+"\n"); err != nil {
		return err
	}
	// Linux returns EIO when the process has closed its side of the terminal.
	if _, err := io.Copy(stdout, terminal); err != nil && !errors.Is(err, syscall.EIO) {
		return errors.Join(err, cmd.Wait())
	}
	return cmd.Wait()
}

func (p *project) bootstrap(ctx context.Context) error {
	if _, err := os.Stat(p.dir); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s exists. Run 'windsor-project down' to remove the context of an earlier test (%w)", p.dir, err)
	}
	if err := os.MkdirAll(p.dir, 0o750); err != nil {
		return err
	}
	// Without this file, windsor uses the project ~/.config/windsor of the user.
	if err := os.WriteFile(filepath.Join(p.dir, "windsor.yaml"), []byte("version: v1alpha2\n"), 0o600); err != nil {
		return err
	}
	args := []string{"bootstrap", contextName, "--platform", "docker", "--blueprint", p.config.Core.From, "--yes"}
	for _, value := range p.config.Set {
		args = append(args, "--set", value)
	}
	return p.exec(ctx, "", args...)
}

func (p *project) down(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(p.dir, destroyedFile)); err != nil {
		if err := p.exec(ctx, "", "destroy", "--confirm="+contextName); err != nil {
			return err
		}
	}
	return p.remove(ctx)
}

// remove deletes the project. On Linux the containers of windsor write their
// caches in it as root, so a container has to delete those files.
func (p *project) remove(ctx context.Context) error {
	err := os.RemoveAll(p.dir)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--volume", p.dir+":/project", removerImage, //nolint:gosec // The path is that of the project.
		"rm", "-rf", "/project/.windsor")
	cmd.Stdout, cmd.Stderr = p.stdout, p.stdout
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("delete the files of root in %s: %w", p.dir, err)
	}
	return os.RemoveAll(p.dir)
}

// killAtRun prints the name of the Run that windsor started.
func (p *project) killAtRun(ctx context.Context, args []string) error {
	cluster, err := p.connect()
	if err != nil {
		return err
	}
	known := map[string]bool{}
	var runs v1alpha1.RunList
	if err := cluster.List(ctx, &runs, client.InNamespace(contract.DefaultNamespace)); err != nil {
		return err
	}
	for _, run := range runs.Items {
		known[run.Name] = true
	}

	var output bytes.Buffer
	cmd := p.command(ctx, false, args...)
	cmd.Stdout, cmd.Stderr = &output, &output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	kill := func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-ended //nolint:errcheck // The error is that of the kill.
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case err := <-ended:
			return fmt.Errorf("windsor %s ended before a run started (%w):\n%s", strings.Join(args, " "), err, output.String())
		case <-ctx.Done():
			kill()
			return ctx.Err()
		case <-ticker.C:
		}
		var runs v1alpha1.RunList
		if err := cluster.List(ctx, &runs, client.InNamespace(contract.DefaultNamespace)); err != nil {
			continue
		}
		for _, run := range runs.Items {
			if known[run.Name] {
				continue
			}
			kill()
			if run.Status.FinishedAt != nil {
				return fmt.Errorf("the run %s ended before windsor was killed", run.Name)
			}
			_, err := fmt.Fprintln(p.stdout, run.Name)
			return err
		}
	}
}

// destroy runs windsor destroy while it follows the Jobs of the controller.
func (p *project) destroy(ctx context.Context) error {
	cluster, err := p.connect()
	if err != nil {
		return err
	}
	jobs := jobLog{}
	var list batchv1.JobList
	if err := cluster.List(ctx, &list, client.InNamespace(contract.DefaultNamespace)); err != nil {
		return err
	}
	jobs.list(list.Items)
	if len(jobs.running()) == 0 {
		return errors.New("no Job runs, so this destroy is not during a run")
	}

	following, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		jobs.follow(following, cluster)
	}()
	err = p.exec(ctx, "", "destroy", "--confirm="+contextName)
	stop()
	<-done
	if err != nil {
		return err
	}
	if cut := append(jobs.cut(), jobs.running()...); len(cut) > 0 {
		return fmt.Errorf("windsor destroy did not wait for the Jobs %s", strings.Join(cut, ", "))
	}
	return os.WriteFile(filepath.Join(p.dir, destroyedFile), nil, 0o600)
}

type jobState int

const (
	jobRunning jobState = iota
	jobEnded
	jobCut
)

// jobLog has the last state of each Job.
type jobLog map[string]jobState

func (l jobLog) with(state jobState) []string {
	var names []string
	for name, s := range l {
		if s == state {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func (l jobLog) running() []string { return l.with(jobRunning) }
func (l jobLog) cut() []string     { return l.with(jobCut) }

func (l jobLog) update(job *batchv1.Job) {
	if l[job.Name] != jobRunning {
		return
	}
	l[job.Name] = jobRunning
	for _, condition := range job.Status.Conditions {
		if (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed) && condition.Status == corev1.ConditionTrue {
			l[job.Name] = jobEnded
		}
	}
}

func (l jobLog) remove(name string) {
	if l[name] == jobRunning {
		l[name] = jobCut
	}
}

func (l jobLog) list(jobs []batchv1.Job) {
	present := map[string]bool{}
	for i := range jobs {
		present[jobs[i].Name] = true
		l.update(&jobs[i])
	}
	for name := range l {
		if !present[name] {
			l.remove(name)
		}
	}
}

// follow updates the log until ctx ends. The API server goes away during a
// destroy, so an error of the API is not an error here.
func (l jobLog) follow(ctx context.Context, cluster client.WithWatch) {
	for ctx.Err() == nil {
		l.followOnce(ctx, cluster)
		select {
		case <-ctx.Done():
		case <-time.After(pollInterval):
		}
	}
}

func (l jobLog) followOnce(ctx context.Context, cluster client.WithWatch) {
	var list batchv1.JobList
	if err := cluster.List(ctx, &list, client.InNamespace(contract.DefaultNamespace)); err != nil {
		return
	}
	l.list(list.Items)
	events, err := cluster.Watch(ctx, &batchv1.JobList{}, client.InNamespace(contract.DefaultNamespace),
		&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: list.ResourceVersion}})
	if err != nil {
		return
	}
	defer events.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-events.ResultChan():
			if !ok {
				return
			}
			job, isJob := event.Object.(*batchv1.Job)
			switch {
			case !isJob:
				return
			case event.Type == watch.Deleted:
				l.update(job)
				l.remove(job.Name)
			default:
				l.update(job)
			}
		}
	}
}
