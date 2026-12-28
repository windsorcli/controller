package kube

import (
	"context"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
)

const (
	// registryRole is the Role, and its RoleBinding, that lets the plan Job read
	// the Secrets of the sources in the blueprint.
	registryRole = "windsor-plan-registry"
	// secretsRole is the Role, and its RoleBinding, in each namespace that has a
	// Secret of windsor. It lets the plan Job read these Secrets.
	secretsRole = "windsor-plan-secrets"
)

// registrySecrets returns the Secrets that the sources of a blueprint name.
func registrySecrets(b *v1alpha1.Blueprint) []string {
	var names []string
	for _, source := range b.Sources {
		if source.SecretName != "" {
			names = append(names, source.SecretName)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// PlanSecrets lets a ServiceAccount read the Secrets, and takes away its right to
// read any other Secret that an earlier call gave. It connects to the cluster
// with the kubeconfig. A namespace that is gone needs no right.
func PlanSecrets(ctx context.Context, kubeconfig []byte, account engine.ObjectName, secrets []engine.ObjectName) error {
	config, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return fmt.Errorf("read the kubeconfig: %w", err)
	}
	scheme, err := NewScheme()
	if err != nil {
		return err
	}
	c, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("connect to the API server: %w", err)
	}

	wanted := map[string][]string{}
	for _, s := range secrets {
		wanted[s.Namespace] = append(wanted[s.Namespace], s.Name)
	}
	var errs []error
	for namespace, names := range wanted {
		slices.Sort(names)
		key := client.ObjectKey{Namespace: namespace, Name: secretsRole}
		errs = append(errs, permit(ctx, c, key, slices.Compact(names), account))
	}

	var (
		roles    rbacv1.RoleList
		bindings rbacv1.RoleBindingList
		named    = client.MatchingFields{metav1.ObjectNameField: secretsRole}
	)
	errs = append(errs,
		storeError(c.List(ctx, &bindings, named), "list the RoleBindings %s", secretsRole),
		storeError(c.List(ctx, &roles, named), "list the Roles %s", secretsRole),
	)
	old := map[string]bool{}
	for _, b := range bindings.Items {
		old[b.Namespace] = true
	}
	for _, r := range roles.Items {
		old[r.Namespace] = true
	}
	for namespace := range old {
		if _, ok := wanted[namespace]; !ok {
			errs = append(errs, forbid(ctx, c, client.ObjectKey{Namespace: namespace, Name: secretsRole}))
		}
	}
	return errors.Join(errs...)
}

// permit lets the ServiceAccount read the named Secrets in the namespace of the
// key, and no other Secret there, with a Role and a RoleBinding that have the
// name of the key. names MUST be sorted. The caller MUST have the right that it
// gives.
func permit(ctx context.Context, c client.Client, key client.ObjectKey, names []string, account engine.ObjectName) error {
	// A rule with no resourceNames permits every Secret.
	if len(names) == 0 {
		return forbid(ctx, c, key)
	}
	meta := metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}
	role := &rbacv1.Role{ObjectMeta: meta, Rules: []rbacv1.PolicyRule{{
		APIGroups: []string{corev1.GroupName}, Resources: []string{"secrets"}, ResourceNames: names, Verbs: []string{"get"},
	}}}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: meta,
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: key.Name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Namespace: account.Namespace, Name: account.Name}},
	}

	err := c.Create(ctx, role.DeepCopy())
	if namespaceGone(err) {
		return nil
	}
	if apierrors.IsAlreadyExists(err) {
		var current rbacv1.Role
		if err = c.Get(ctx, key, &current); err == nil && !equality.Semantic.DeepEqual(current.Rules, role.Rules) {
			before := current.DeepCopy()
			current.Rules = role.Rules
			err = c.Patch(ctx, &current, client.MergeFrom(before))
		}
	}
	if err != nil {
		return storeError(err, "write the Role %s", key)
	}

	err = c.Create(ctx, binding.DeepCopy())
	if apierrors.IsAlreadyExists(err) {
		var current rbacv1.RoleBinding
		err = c.Get(ctx, key, &current)
		switch {
		case err != nil:
		case current.RoleRef != binding.RoleRef:
			// The API server refuses to change a roleRef.
			if err = c.Delete(ctx, &current); err == nil {
				err = c.Create(ctx, binding)
			}
		case !equality.Semantic.DeepEqual(current.Subjects, binding.Subjects):
			before := current.DeepCopy()
			current.Subjects = binding.Subjects
			err = c.Patch(ctx, &current, client.MergeFrom(before))
		}
	}
	return storeError(err, "write the RoleBinding %s", key)
}

// forbid deletes what permit made.
func forbid(ctx context.Context, c client.Client, key client.ObjectKey) error {
	meta := metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}
	return errors.Join(
		storeError(client.IgnoreNotFound(c.Delete(ctx, &rbacv1.RoleBinding{ObjectMeta: meta})), "delete the RoleBinding %s", key),
		storeError(client.IgnoreNotFound(c.Delete(ctx, &rbacv1.Role{ObjectMeta: meta})), "delete the Role %s", key),
	)
}

// namespaceGone reports whether the API server created no object because its
// namespace does not exist or is being deleted.
func namespaceGone(err error) bool {
	return apierrors.IsNotFound(err) || apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause)
}
