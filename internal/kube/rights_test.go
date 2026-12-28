package kube_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/kube"
)

// kubeconfig has the rights of the test on its API server.
func kubeconfig() ([]byte, error) {
	config := clientcmdapi.NewConfig()
	config.Clusters["test"] = &clientcmdapi.Cluster{Server: restConfig.Host, CertificateAuthorityData: restConfig.CAData}
	config.AuthInfos["test"] = &clientcmdapi.AuthInfo{ClientCertificateData: restConfig.CertData, ClientKeyData: restConfig.KeyData}
	config.Contexts["test"] = &clientcmdapi.Context{Cluster: "test", AuthInfo: "test"}
	config.CurrentContext = "test"
	return clientcmd.Write(*config)
}

// wantRight checks the Role and the RoleBinding of the name. The ServiceAccount
// MUST be able to get the Secrets and nothing else. With no Secret, neither
// object exists.
func wantRight(t *testing.T, namespace, name string, account engine.ObjectName, secrets ...string) {
	t.Helper()
	var (
		key     = client.ObjectKey{Namespace: namespace, Name: name}
		role    rbacv1.Role
		binding rbacv1.RoleBinding
	)
	roleErr, bindingErr := k8s.Get(t.Context(), key, &role), k8s.Get(t.Context(), key, &binding)
	if len(secrets) == 0 {
		if !apierrors.IsNotFound(roleErr) || !apierrors.IsNotFound(bindingErr) {
			t.Errorf("the Role and the RoleBinding %s: %v and %v, want none", key, roleErr, bindingErr)
		}
		return
	}
	if roleErr != nil || bindingErr != nil {
		t.Fatalf("read the Role and the RoleBinding %s: %v and %v", key, roleErr, bindingErr)
	}
	if len(role.Rules) != 1 || !slices.Equal(role.Rules[0].APIGroups, []string{""}) || !slices.Equal(role.Rules[0].Resources, []string{"secrets"}) ||
		!slices.Equal(role.Rules[0].Verbs, []string{"get"}) || !slices.Equal(role.Rules[0].ResourceNames, secrets) {
		t.Errorf("the rules of %s are %+v, want get of the Secrets %s", key, role.Rules, secrets)
	}
	if binding.RoleRef.Kind != "Role" || binding.RoleRef.Name != name {
		t.Errorf("the RoleBinding %s refers to %+v", key, binding.RoleRef)
	}
	subject := rbacv1.Subject{Kind: "ServiceAccount", Namespace: account.Namespace, Name: account.Name}
	if !slices.Equal(binding.Subjects, []rbacv1.Subject{subject}) {
		t.Errorf("the subjects of %s are %+v, want %+v", key, binding.Subjects, subject)
	}
}

func TestPlanCanReadRegistrySecrets(t *testing.T) {
	t.Parallel()
	namespace := newNamespace(t)
	account := engine.ObjectName{Namespace: namespace, Name: "windsor-plan"}
	k := openClient(t)
	r := kube.NewRunner(k, namespace, jobOptions())
	start := func(run string, kind engine.CommandKind, secrets ...string) {
		t.Helper()
		var sources []string
		for i, secret := range secrets {
			sources = append(sources, fmt.Sprintf(`{"name":"s%d","url":"oci://registry.test/s%d","digest":"sha256:%s","secretName":%q}`, i, i, strings.Repeat("0", 64), secret))
		}
		createRunOf(t, kube.NewStore(k, namespace), run, `{"sources":[`+strings.Join(sources, ",")+`]}`)
		if _, err := r.Start(t.Context(), engine.Command{Name: run + "-" + string(kind), Run: run, Kind: kind}); err != nil {
			t.Fatal(err)
		}
	}

	start("prod-1", engine.CommandPlan, "registry", "mirror", "registry")
	wantRight(t, namespace, "windsor-plan-registry", account, "mirror", "registry")

	start("prod-2", engine.CommandApply, "other")
	wantRight(t, namespace, "windsor-plan-registry", account, "mirror", "registry")

	// Another author can change the RoleBinding.
	binding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "windsor-plan-registry"}}
	if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(binding), binding); err != nil {
		t.Fatal(err)
	}
	binding.Subjects = append(binding.Subjects, rbacv1.Subject{Kind: "ServiceAccount", Namespace: namespace, Name: "other"})
	if err := k8s.Update(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	start("prod-3", engine.CommandPlan, "other")
	wantRight(t, namespace, "windsor-plan-registry", account, "other")

	if err := k8s.Delete(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	binding = &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: binding.Name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
	}
	if err := k8s.Create(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	start("prod-4", engine.CommandPlan, "other")
	wantRight(t, namespace, "windsor-plan-registry", account, "other")

	start("prod-5", engine.CommandPlan)
	wantRight(t, namespace, "windsor-plan-registry", account)

	for name, label := range map[string]string{"handoff": "true", "registry": "false"} {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: name, Labels: map[string]string{"windsorcli.dev/handoff": label},
		}}
		if err := k8s.Create(t.Context(), secret); err != nil {
			t.Fatal(err)
		}
	}
	start("prod-6", engine.CommandPlan, "windsor-controller-tls", "registry", "handoff")
	wantRight(t, namespace, "windsor-plan-registry", account, "registry")
	start("prod-7", engine.CommandPlan, "windsor-controller-tls", "handoff")
	wantRight(t, namespace, "windsor-plan-registry", account)
}

// TestPlanSecrets is not parallel, because each apply Job writes these rights in
// the complete cluster.
func TestPlanSecrets(t *testing.T) {
	const role = "windsor-plan-secrets"
	var (
		account    = engine.ObjectName{Namespace: "system-gitops", Name: "windsor-plan"}
		apps, data = newNamespace(t), newNamespace(t)
		ending     = newNamespace(t)
	)
	config, err := kubeconfig()
	if err != nil {
		t.Fatal(err)
	}
	// This API server has no controller that completes the delete.
	if err := k8s.Delete(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ending}}); err != nil {
		t.Fatal(err)
	}
	give := func(secrets ...engine.ObjectName) {
		t.Helper()
		if err := kube.PlanSecrets(t.Context(), config, account, secrets); err != nil {
			t.Fatal(err)
		}
	}

	give(
		engine.ObjectName{Namespace: apps, Name: "token"}, engine.ObjectName{Namespace: apps, Name: "key"},
		engine.ObjectName{Namespace: data, Name: "token"},
		engine.ObjectName{Namespace: ending, Name: "token"},
		engine.ObjectName{Namespace: "not-there", Name: "token"},
	)
	wantRight(t, apps, role, account, "key", "token")
	wantRight(t, data, role, account, "token")
	wantRight(t, ending, role, account)

	give(engine.ObjectName{Namespace: apps, Name: "token"})
	wantRight(t, apps, role, account, "token")
	wantRight(t, data, role, account)

	give()
	wantRight(t, apps, role, account)
}
