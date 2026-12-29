package windsorproject

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/tests/e2e/internal/contract"
	"github.com/windsorcli/controller/tests/e2e/internal/handoff"
)

// TestMain runs this program as windsor when FAKE_WINDSOR is set, and as
// docker when its name is docker.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "docker" {
		os.Exit(removeAsRoot(os.Args[1:]))
	}
	switch os.Getenv("FAKE_WINDSOR") {
	case "":
		os.Exit(m.Run())
	case "print":
		fmt.Println(strings.Join(os.Args[1:], " "))
	case "ask":
		if info, err := os.Stdin.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 || os.Getenv("CI") != "" {
			fmt.Println("no terminal")
			os.Exit(1)
		}
		fmt.Print("Delete it? [y/N] ")
		if line, _ := bufio.NewReader(os.Stdin).ReadString('\n'); strings.TrimSpace(line) != "y" {
			os.Exit(1)
		}
		fmt.Println("approved")
	case "hang":
		time.Sleep(time.Minute)
	default:
		os.Exit(1)
	}
}

func newProject(t *testing.T, mode string, objects ...client.Object) (*project, client.WithWatch, *bytes.Buffer) {
	t.Helper()
	t.Setenv("FAKE_WINDSOR", mode)
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, v1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	cluster := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	var out bytes.Buffer
	p := &project{
		windsor: os.Args[0],
		dir:     filepath.Join(t.TempDir(), "project"),
		stdout:  &out,
		connect: func() (client.WithWatch, error) { return cluster, nil },
	}
	return p, cluster, &out
}

func TestRunNeedsWindsor(t *testing.T) {
	p := &project{dir: t.TempDir(), stdout: io.Discard}
	for _, args := range [][]string{{"bootstrap"}, {"windsor", "--", "apply"}, {"upgrade"}, {"destroy"}, {"down"}} {
		var stderr bytes.Buffer
		if code := p.run(t.Context(), args, "../../shared/windsor-context.yaml", &stderr); code != 1 || !strings.Contains(stderr.String(), "E2E_WINDSOR is not set") {
			t.Errorf("%v: exit code %d, stderr %q", args, code, stderr.String())
		}
	}
}

func TestRunArguments(t *testing.T) {
	p := &project{windsor: "windsor", dir: filepath.Join(t.TempDir(), "absent"), stdout: io.Discard}
	for name, test := range map[string]struct {
		args []string
		code int
	}{
		"no command":              {nil, 2},
		"unknown command":         {[]string{"other"}, 2},
		"windsor with no args":    {[]string{"windsor"}, 2},
		"answer and kill":         {[]string{"windsor", "--answer", "y", "--kill-at-run", "--", "apply"}, 2},
		"argument after upgrade":  {[]string{"upgrade", "now"}, 2},
		"down without a project":  {[]string{"down"}, 0},
		"set without a key value": {[]string{"set"}, 2},
	} {
		if code := p.run(t.Context(), test.args, "../../shared/windsor-context.yaml", io.Discard); code != test.code {
			t.Errorf("%s: exit code %d, want %d", name, code, test.code)
		}
	}
}

func TestEnvironment(t *testing.T) {
	env := []string{"PATH=/bin", "KUBECONFIG=a", "DOCKER_CONFIG=b", "TALOSCONFIG=c", "WINDSOR_CONTEXT=d", "TF_VAR_x=e", "CI=true", "HOME=/h"}
	if diff := cmp.Diff([]string{"PATH=/bin", "CI=true", "HOME=/h"}, environment(env, false)); diff != "" {
		t.Error(diff)
	}
	if diff := cmp.Diff([]string{"PATH=/bin", "HOME=/h"}, environment(env, true)); diff != "" {
		t.Error(diff)
	}
}

func TestSet(t *testing.T) {
	p, _, _ := newProject(t, "print")
	if err := os.MkdirAll(p.contextDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := p.set([]string{"controller.enabled=true", "name=a=b"}); err != nil {
		t.Fatal(err)
	}
	if err := p.set([]string{"controller.enabled=false", "controller.drift.action=Repair"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(p.contextDir(), "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	want := "controller:\n  drift:\n    action: Repair\n  enabled: false\nname: a=b\n"
	if diff := cmp.Diff(want, string(data)); diff != "" {
		t.Error(diff)
	}
	if err := p.set([]string{"no value"}); err == nil {
		t.Error("a pair without = gave no error")
	}
}

func TestBootstrapAndDown(t *testing.T) {
	p, _, out := newProject(t, "print")
	p.config.Core.From = "oci://example.test/core:v1"
	p.config.Set = []string{"a=1"}
	if err := p.bootstrap(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := "bootstrap e2e --platform docker --blueprint oci://example.test/core:v1 --yes --set a=1\n"
	if diff := cmp.Diff(want, out.String()); diff != "" {
		t.Error(diff)
	}
	if _, err := os.Stat(filepath.Join(p.dir, "windsor.yaml")); err != nil {
		t.Error(err)
	}
	if err := p.bootstrap(t.Context()); err == nil {
		t.Error("a second bootstrap gave no error")
	}

	out.Reset()
	if err := p.down(t.Context()); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff("destroy --confirm=e2e\n", out.String()); diff != "" {
		t.Error(diff)
	}
	if _, err := os.Stat(p.dir); !os.IsNotExist(err) {
		t.Errorf("the project is still there: %v", err)
	}
}

// removeAsRoot does what the container of a docker run with one volume does.
func removeAsRoot(args []string) int {
	i := slices.Index(args, "--volume")
	dir, target, _ := strings.Cut(args[i+1], ":")
	want := []string{"run", "--rm", "--volume", dir + ":" + target, removerImage, "rm", "-rf", target + "/.windsor"}
	if !slices.Equal(args, want) {
		fmt.Println("unexpected arguments", args)
		return 1
	}
	if err := os.Chmod(filepath.Join(dir, ".windsor", "cache"), 0o700); err != nil { //nolint:gosec // A folder needs the x bit.
		fmt.Println(err)
		return 1
	}
	if err := os.RemoveAll(filepath.Join(dir, ".windsor")); err != nil { //nolint:gosec // The test sets the path.
		fmt.Println(err)
		return 1
	}
	return 0
}

func TestDownRemovesFilesOfRoot(t *testing.T) {
	p, _, out := newProject(t, "print")
	cache := filepath.Join(p.dir, ".windsor", "cache")
	if err := os.MkdirAll(filepath.Join(cache, "docker"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cache, 0o500); err != nil { //nolint:gosec // A folder needs the x bit.
		t.Fatal(err)
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(program, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if err := p.down(t.Context()); err != nil {
		t.Fatalf("%v, output %q", err, out.String())
	}
	if _, err := os.Stat(p.dir); !os.IsNotExist(err) {
		t.Errorf("the project is still there: %v", err)
	}
}

func TestDownKeepsProjectWhenDestroyFails(t *testing.T) {
	p, _, _ := newProject(t, "fail")
	if err := os.MkdirAll(p.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := p.down(t.Context()); err == nil {
		t.Error("a failed destroy gave no error")
	}
	if _, err := os.Stat(p.dir); err != nil {
		t.Error("the project is gone, so nobody can destroy the context")
	}
}

func TestAnswer(t *testing.T) {
	t.Setenv("CI", "true")
	p, _, out := newProject(t, "ask")
	if err := os.MkdirAll(p.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := p.exec(t.Context(), "y", "approve", "run"); err != nil || !strings.Contains(out.String(), "approved") {
		t.Errorf("answer y: %v, output %q", err, out.String())
	}
	if err := p.exec(t.Context(), "n", "approve", "run"); err == nil {
		t.Error("answer n gave no error")
	}
	if err := p.exec(t.Context(), "", "approve", "run"); err == nil {
		t.Error("no terminal gave no error")
	}
}

func newRun(name string) *v1alpha1.Run {
	return &v1alpha1.Run{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: contract.DefaultNamespace}}
}

func TestKillAtRun(t *testing.T) {
	p, cluster, out := newProject(t, "hang", newRun("old"))
	if err := os.MkdirAll(p.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	created := make(chan error, 1)
	go func() {
		time.Sleep(2 * pollInterval)
		created <- cluster.Create(context.Background(), newRun("new"))
	}()
	start := time.Now()
	if err := p.killAtRun(t.Context(), []string{"apply"}); err != nil {
		t.Fatal(err)
	}
	if err := <-created; err != nil {
		t.Fatal(err)
	}
	if out.String() != "new\n" || time.Since(start) > 30*time.Second {
		t.Errorf("output %q after %s", out.String(), time.Since(start))
	}
}

func TestKillAtRunFails(t *testing.T) {
	t.Run("windsor ends first", func(t *testing.T) {
		p, _, _ := newProject(t, "print")
		if err := os.MkdirAll(p.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := p.killAtRun(t.Context(), []string{"apply"}); err == nil || !strings.Contains(err.Error(), "ended before a run started") {
			t.Errorf("error %v", err)
		}
	})
	t.Run("run ends first", func(t *testing.T) {
		p, cluster, _ := newProject(t, "hang")
		if err := os.MkdirAll(p.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(2 * pollInterval)
			run := newRun("new")
			run.Status.FinishedAt = &metav1.Time{Time: time.Now()}
			_ = cluster.Create(context.Background(), run)
		}()
		if err := p.killAtRun(t.Context(), []string{"apply"}); err == nil || !strings.Contains(err.Error(), "ended before windsor was killed") {
			t.Errorf("error %v", err)
		}
	})
}

func newJob(name, account string, done bool) *batchv1.Job {
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: contract.DefaultNamespace}}
	job.Spec.Template.Spec.ServiceAccountName = account
	if done {
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	}
	return job
}

func TestJobLog(t *testing.T) {
	log := jobLog{}
	log.list([]batchv1.Job{*newJob("a", "", false), *newJob("b", "", false), *newJob("c", "", true)})
	if diff := cmp.Diff([]string{"a", "b"}, log.running()); diff != "" {
		t.Error(diff)
	}
	log.update(newJob("a", "", true))
	log.remove("a")
	log.list([]batchv1.Job{*newJob("d", "", false)})
	if diff := cmp.Diff([]string{"b"}, log.cut()); diff != "" {
		t.Error(diff)
	}
	if diff := cmp.Diff([]string{"d"}, log.running()); diff != "" {
		t.Error(diff)
	}
}

func TestDestroy(t *testing.T) {
	t.Run("no Job", func(t *testing.T) {
		p, _, _ := newProject(t, "print", newJob("a", "", true))
		if err := p.destroy(t.Context()); err == nil || !strings.Contains(err.Error(), "no Job runs") {
			t.Errorf("error %v", err)
		}
	})
	t.Run("Job still runs", func(t *testing.T) {
		p, _, _ := newProject(t, "print", newJob("a", "", false))
		if err := os.MkdirAll(p.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := p.destroy(t.Context()); err == nil || !strings.Contains(err.Error(), "did not wait for the Jobs a") {
			t.Errorf("error %v", err)
		}
	})
}

func certificate(t *testing.T, host string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{host}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestRecordAndCheckRemoved(t *testing.T) {
	const ns = contract.DefaultNamespace
	meta := func(namespace, name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: namespace, Name: name}
	}
	account := func(name string) []rbacv1.Subject {
		return []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: ns, Name: name}}
	}
	deployment := func(name, image, account string) *appsv1.Deployment {
		d := &appsv1.Deployment{ObjectMeta: meta(ns, name)}
		d.Spec.Template.Labels = map[string]string{"app": name}
		d.Spec.Template.Spec.ServiceAccountName = account
		d.Spec.Template.Spec.Containers = []corev1.Container{{Image: image}}
		return d
	}
	run := newRun("run-1")
	run.Status.PlanRef = &v1alpha1.ConfigMapReference{Name: "run-1-plan"}
	run.Status.Plan = &v1alpha1.JobStatus{Name: "plan-1"}
	run.Status.Apply = &v1alpha1.JobStatus{Name: "apply-1"}
	handoffSecret := &corev1.Secret{ObjectMeta: meta(ns, "e2e-secrets-1")}
	handoffSecret.Labels = map[string]string{handoff.Label: "true"}
	bootstrapRole := &rbacv1.ClusterRole{ObjectMeta: meta("", "system:auth-delegator")}
	bootstrapRole.Labels = map[string]string{"kubernetes.io/bootstrapping": "rbac-defaults"}

	service := &corev1.Service{ObjectMeta: meta(ns, "windsor-controller")}
	service.Spec.Selector = map[string]string{"app": "windsor-controller"}
	own := []client.Object{
		deployment("windsor-controller", "ghcr.io/windsorcli/controller@sha256:abc", "windsor-controller"),
		&corev1.ServiceAccount{ObjectMeta: meta(ns, "windsor-controller")},
		&corev1.ServiceAccount{ObjectMeta: meta(ns, "windsor-plan")},
		&corev1.ServiceAccount{ObjectMeta: meta(ns, "windsor-apply")},
		&corev1.ConfigMap{ObjectMeta: meta(ns, "run-1-plan")},
		&rbacv1.Role{ObjectMeta: meta("apps", "windsor-plan-secrets")},
		&rbacv1.RoleBinding{
			ObjectMeta: meta("apps", "windsor-plan-secrets"), Subjects: account("windsor-plan"),
			RoleRef: rbacv1.RoleRef{Kind: "Role", Name: "windsor-plan-secrets"},
		},
		&rbacv1.ClusterRole{ObjectMeta: meta("", "windsor-apply")},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: meta("", "windsor-apply"), Subjects: account("windsor-apply"),
			RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", Name: "windsor-apply"},
		},
		&rbacv1.ClusterRoleBinding{
			ObjectMeta: meta("", "windsor-token-review"), Subjects: account("windsor-controller"),
			RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", Name: "system:auth-delegator"},
		},
		handoffSecret,
		&corev1.Secret{ObjectMeta: meta(ns, "tls"), Data: map[string][]byte{"tls.crt": certificate(t, "windsor-controller."+ns+".svc")}},
	}
	others := []client.Object{
		deployment("source-controller", "ghcr.io/fluxcd/source-controller:v1", "source-controller"),
		&corev1.ServiceAccount{ObjectMeta: meta(ns, "source-controller")},
		&corev1.Secret{ObjectMeta: meta(ns, "other-tls"), Data: map[string][]byte{"tls.crt": certificate(t, "other.test")}},
		bootstrapRole, service, run, newJob("plan-1", "windsor-plan", true), newJob("apply-1", "windsor-apply", true),
	}
	p, cluster, _ := newProject(t, "print", slices.Concat(own, others)...)
	if err := os.MkdirAll(p.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	objects, err := controllerObjects(t.Context(), cluster)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range objects {
		names = append(names, o.String())
	}
	want := []string{
		"ClusterRole/windsor-apply",
		"ClusterRoleBinding/windsor-apply",
		"ClusterRoleBinding/windsor-token-review",
		"apps Role/windsor-plan-secrets",
		"apps RoleBinding/windsor-plan-secrets",
		"system-gitops ConfigMap/run-1-plan",
		"system-gitops Deployment/windsor-controller",
		"system-gitops Secret/e2e-secrets-1",
		"system-gitops Secret/tls",
		"system-gitops ServiceAccount/windsor-apply",
		"system-gitops ServiceAccount/windsor-controller",
		"system-gitops ServiceAccount/windsor-plan",
	}
	if diff := cmp.Diff(want, names); diff != "" {
		t.Fatal(diff)
	}
	if err := p.record(t.Context()); err != nil {
		t.Fatal(err)
	}

	left, err := remaining(t.Context(), cluster, objects)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(want, left); diff != "" {
		t.Error(diff)
	}
	for _, o := range own {
		if err := cluster.Delete(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.checkRemoved(t.Context()); err != nil {
		t.Error(err)
	}

	late := &rbacv1.Role{ObjectMeta: meta("default", "windsor-plan-secrets")}
	if err := cluster.Create(t.Context(), late); err != nil {
		t.Fatal(err)
	}
	if left, err = remaining(t.Context(), cluster, objects); err != nil || len(left) != 1 {
		t.Errorf("left %v, error %v", left, err)
	}
}
