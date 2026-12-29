package windsorproject

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/tests/e2e/internal/contract"
	"github.com/windsorcli/controller/tests/e2e/internal/handoff"
)

const (
	recordFile    = "controller.json"
	removeTimeout = 2 * time.Minute
)

// controllerImage matches the image of the controller, with a tag, a digest, or
// neither. The image of a Flux controller has another last part, such as
// source-controller.
var controllerImage = regexp.MustCompile(`(^|/)controller([:@]|$)`)

type object struct {
	Group     string `json:"group,omitempty"`
	Version   string `json:"version"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

func (o object) String() string {
	if o.Namespace == "" {
		return o.Kind + "/" + o.Name
	}
	return o.Namespace + " " + o.Kind + "/" + o.Name
}

var (
	core = schema.GroupVersion{Version: "v1"}
	rbac = rbacv1.SchemeGroupVersion
)

func ref(gv schema.GroupVersion, kind, namespace, name string) object {
	return object{Group: gv.Group, Version: gv.Version, Kind: kind, Namespace: namespace, Name: name}
}

func (p *project) record(ctx context.Context) error {
	cluster, err := p.connect()
	if err != nil {
		return err
	}
	objects, err := controllerObjects(ctx, cluster)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(objects, "", "  ")
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(p.stdout, string(data))
	return os.WriteFile(filepath.Join(p.dir, recordFile), data, 0o600)
}

// controllerObjects finds the objects that exist only for the controller: its
// Deployment, the ServiceAccounts of the controller and its Jobs with their
// rights, the handoff Secrets, the Secret with the certificate of its Service,
// and the stored plans.
func controllerObjects(ctx context.Context, cluster client.Client) ([]object, error) {
	namespace := client.InNamespace(contract.DefaultNamespace)
	var deployments appsv1.DeploymentList
	if err := cluster.List(ctx, &deployments, namespace); err != nil {
		return nil, err
	}
	var controller *appsv1.Deployment
	for i := range deployments.Items {
		if slices.ContainsFunc(deployments.Items[i].Spec.Template.Spec.Containers, func(c corev1.Container) bool {
			return controllerImage.MatchString(c.Image)
		}) {
			controller = &deployments.Items[i]
		}
	}
	if controller == nil {
		return nil, fmt.Errorf("no Deployment in %s has the image of the controller", contract.DefaultNamespace)
	}
	objects := []object{ref(appsv1.SchemeGroupVersion, "Deployment", controller.Namespace, controller.Name)}

	accounts := map[string]bool{controller.Spec.Template.Spec.ServiceAccountName: true}
	var runs v1alpha1.RunList
	if err := cluster.List(ctx, &runs, namespace); err != nil {
		return nil, err
	}
	for _, run := range runs.Items {
		if run.Status.PlanRef != nil {
			objects = append(objects, ref(core, "ConfigMap", run.Namespace, run.Status.PlanRef.Name))
		}
		for _, step := range []*v1alpha1.JobStatus{run.Status.Plan, run.Status.Apply} {
			if step == nil {
				continue
			}
			var job batchv1.Job
			err := cluster.Get(ctx, client.ObjectKey{Namespace: run.Namespace, Name: step.Name}, &job)
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			accounts[job.Spec.Template.Spec.ServiceAccountName] = true
		}
	}
	if len(accounts) != 3 || accounts[""] || accounts["default"] {
		return nil, fmt.Errorf("the controller, the plan Job, and the apply Job do not have three ServiceAccounts of their own: %v", accounts)
	}
	for name := range accounts {
		objects = append(objects, ref(core, "ServiceAccount", controller.Namespace, name))
	}

	rights, err := rightsOf(ctx, cluster, accounts)
	if err != nil {
		return nil, err
	}
	secrets, err := controllerSecrets(ctx, cluster, controller)
	if err != nil {
		return nil, err
	}
	objects = append(append(objects, rights...), secrets...)
	slices.SortFunc(objects, func(a, b object) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(objects), nil
}

// rightsOf returns the bindings of the ServiceAccounts and the roles in them,
// without the ClusterRoles that Kubernetes itself makes.
func rightsOf(ctx context.Context, cluster client.Client, accounts map[string]bool) ([]object, error) {
	isOurs := func(subjects []rbacv1.Subject) bool {
		return slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool {
			return s.Kind == rbacv1.ServiceAccountKind && s.Namespace == contract.DefaultNamespace && accounts[s.Name]
		})
	}
	var objects []object
	addRole := func(namespace string, role rbacv1.RoleRef) error {
		if role.Kind == "Role" {
			objects = append(objects, ref(rbac, "Role", namespace, role.Name))
			return nil
		}
		var clusterRole rbacv1.ClusterRole
		err := cluster.Get(ctx, client.ObjectKey{Name: role.Name}, &clusterRole)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		if err == nil && clusterRole.Labels["kubernetes.io/bootstrapping"] == "" {
			objects = append(objects, ref(rbac, "ClusterRole", "", role.Name))
		}
		return nil
	}

	var bindings rbacv1.RoleBindingList
	if err := cluster.List(ctx, &bindings); err != nil {
		return nil, err
	}
	for _, binding := range bindings.Items {
		if isOurs(binding.Subjects) {
			objects = append(objects, ref(rbac, "RoleBinding", binding.Namespace, binding.Name))
			if err := addRole(binding.Namespace, binding.RoleRef); err != nil {
				return nil, err
			}
		}
	}
	var clusterBindings rbacv1.ClusterRoleBindingList
	if err := cluster.List(ctx, &clusterBindings); err != nil {
		return nil, err
	}
	for _, binding := range clusterBindings.Items {
		if isOurs(binding.Subjects) {
			objects = append(objects, ref(rbac, "ClusterRoleBinding", "", binding.Name))
			if err := addRole("", binding.RoleRef); err != nil {
				return nil, err
			}
		}
	}
	if len(objects) == 0 {
		return nil, errors.New("no RoleBinding or ClusterRoleBinding has a ServiceAccount of the controller")
	}
	return objects, nil
}

func controllerSecrets(ctx context.Context, cluster client.Client, controller *appsv1.Deployment) ([]object, error) {
	namespace := client.InNamespace(controller.Namespace)
	var services corev1.ServiceList
	if err := cluster.List(ctx, &services, namespace); err != nil {
		return nil, err
	}
	var hosts []string
	for _, service := range services.Items {
		if len(service.Spec.Selector) > 0 &&
			labels.SelectorFromSet(service.Spec.Selector).Matches(labels.Set(controller.Spec.Template.Labels)) {
			hosts = append(hosts, service.Name+"."+service.Namespace+".svc")
		}
	}
	var secrets corev1.SecretList
	if err := cluster.List(ctx, &secrets, namespace); err != nil {
		return nil, err
	}
	var objects []object
	var handoffs, certificates int
	for _, secret := range secrets.Items {
		isHandoff := secret.Labels[handoff.Label] != ""
		certificate := hasCertificateFor(secret.Data, hosts)
		if isHandoff {
			handoffs++
		}
		if certificate {
			certificates++
		}
		if isHandoff || certificate {
			objects = append(objects, ref(core, "Secret", secret.Namespace, secret.Name))
		}
	}
	if handoffs == 0 || certificates == 0 {
		return nil, fmt.Errorf("found %d handoff Secrets and %d Secrets with a certificate for %v, and expected one or more of each",
			handoffs, certificates, hosts)
	}
	return objects, nil
}

func hasCertificateFor(data map[string][]byte, hosts []string) bool {
	for _, value := range data {
		for block, rest := pem.Decode(value); block != nil; block, rest = pem.Decode(rest) {
			if block.Type != "CERTIFICATE" {
				continue
			}
			certificate, err := x509.ParseCertificate(block.Bytes)
			if err == nil && slices.ContainsFunc(hosts, func(host string) bool { return slices.Contains(certificate.DNSNames, host) }) {
				return true
			}
		}
	}
	return false
}

// checkRemoved waits until no object of the record is in the cluster, and no
// handoff Secret or Role that windsor writes for the controller is there.
func (p *project) checkRemoved(ctx context.Context) error {
	data, err := os.ReadFile(filepath.Join(p.dir, recordFile))
	if err != nil {
		return err
	}
	var recorded []object
	if err := json.Unmarshal(data, &recorded); err != nil {
		return err
	}
	cluster, err := p.connect()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, removeTimeout)
	defer cancel()
	for {
		left, err := remaining(ctx, cluster, recorded)
		if err == nil && len(left) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			if len(left) == 0 {
				return err
			}
			return fmt.Errorf("objects of the controller are still in the cluster: %s", strings.Join(left, ", "))
		case <-time.After(pollInterval):
		}
	}
}

func remaining(ctx context.Context, cluster client.Client, recorded []object) ([]string, error) {
	var left []string
	for _, o := range recorded {
		var found metav1.PartialObjectMetadata
		found.SetGroupVersionKind(schema.GroupVersionKind{Group: o.Group, Version: o.Version, Kind: o.Kind})
		err := cluster.Get(ctx, client.ObjectKey{Namespace: o.Namespace, Name: o.Name}, &found)
		if err == nil {
			left = append(left, o.String())
		} else if !apierrors.IsNotFound(err) {
			return nil, err
		}
	}
	var secrets corev1.SecretList
	if err := cluster.List(ctx, &secrets, client.HasLabels{handoff.Label}); err != nil {
		return nil, err
	}
	for _, secret := range secrets.Items {
		left = append(left, ref(core, "Secret", secret.Namespace, secret.Name).String())
	}
	var roles rbacv1.RoleList
	if err := cluster.List(ctx, &roles); err != nil {
		return nil, err
	}
	for _, role := range roles.Items {
		if role.Name == "windsor-plan-secrets" || role.Name == "windsor-plan-registry" {
			left = append(left, ref(rbac, "Role", role.Namespace, role.Name).String())
		}
	}
	slices.Sort(left)
	return slices.Compact(left), nil
}
