// Package handoff writes the immutable Secret and the Context that windsor
// hands over to the controller.
package handoff

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

const (
	// Label is on each Secret of a handoff.
	Label = "windsorcli.dev/handoff"
	// SecretsKey is the key of secrets.json in the Secret of a handoff.
	SecretsKey = "secrets.json"

	saltSize = 32
	// maxAttempts limits the retries when another handoff takes a Secret name.
	maxAttempts = 10
)

// Result names the objects of a handoff.
type Result struct {
	Namespace string `json:"namespace"`
	Context   string `json:"context"`
	// Generation of the Context after the handoff.
	Generation int64 `json:"generation"`
	// Secret is empty when the handoff has no secrets.
	Secret string `json:"secret,omitempty"`
}

// Apply hands over the spec of want and the secrets. It writes the Secret
// first, because the controller reads the Secret when it sees the new spec.
// The Secret gets a new salt and the next free name <context>-secrets-<n>.
// The Secrets of earlier handoffs stay in the cluster.
func Apply(ctx context.Context, c client.Client, want *v1alpha1.Context, secrets []contract.Secret) (Result, error) {
	if want.Spec.SecretRef != nil {
		return Result{}, errors.New("the Context has a spec.secretRef. Remove it, because the handoff sets it")
	}
	want = want.DeepCopy()
	if want.Namespace == "" {
		want.Namespace = contract.DefaultNamespace
	}
	if want.Spec.Origin == nil {
		want.Spec.Origin = &v1alpha1.Origin{Windsor: contract.WindsorVersion}
	}
	result := Result{Namespace: want.Namespace, Context: want.Name}

	if len(secrets) > 0 {
		name, err := createSecret(ctx, c, want, secrets)
		if err != nil {
			return Result{}, err
		}
		result.Secret = name
		want.Spec.SecretRef = &v1alpha1.SecretReference{Name: name}
	}

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := &v1alpha1.Context{ObjectMeta: metav1.ObjectMeta{Name: want.Name, Namespace: want.Namespace}}
		err := c.Get(ctx, client.ObjectKeyFromObject(live), live)
		if apierrors.IsNotFound(err) {
			live = want.DeepCopy()
			err = c.Create(ctx, live)
		} else if err == nil {
			live.Spec = *want.Spec.DeepCopy()
			err = c.Update(ctx, live)
		}
		result.Generation = live.Generation
		return err
	})
	if err != nil {
		return Result{}, fmt.Errorf("write Context %s/%s: %w", want.Namespace, want.Name, err)
	}
	return result, nil
}

func createSecret(ctx context.Context, c client.Client, owner *v1alpha1.Context, secrets []contract.Secret) (string, error) {
	salt := make([]byte, saltSize)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	data, err := json.Marshal(contract.Secrets{SchemaVersion: contract.SchemaVersion, Salt: salt, Secrets: secrets})
	if err != nil {
		return "", err
	}
	number, err := lastSecret(ctx, c, owner)
	if err != nil {
		return "", err
	}
	for range maxAttempts {
		number++
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretPrefix(owner.Name) + strconv.Itoa(number),
				Namespace: owner.Namespace,
				Labels:    map[string]string{Label: "true"},
			},
			Immutable: new(true),
			Type:      corev1.SecretTypeOpaque,
			Data:      map[string][]byte{SecretsKey: data},
		}
		err = c.Create(ctx, secret)
		if !apierrors.IsAlreadyExists(err) {
			break
		}
	}
	if err != nil {
		return "", fmt.Errorf("write the Secret of the handoff: %w", err)
	}
	return secretPrefix(owner.Name) + strconv.Itoa(number), nil
}

func secretPrefix(name string) string { return name + "-secrets-" }

// lastSecret returns the highest number that a Secret of the Context has. It
// also reads the Context, because its Secret can be deleted.
func lastSecret(ctx context.Context, c client.Client, owner *v1alpha1.Context) (int, error) {
	var list corev1.SecretList
	if err := c.List(ctx, &list, client.InNamespace(owner.Namespace), client.HasLabels{Label}); err != nil {
		return 0, fmt.Errorf("list the Secrets of earlier handoffs: %w", err)
	}
	names := make([]string, 0, len(list.Items)+1)
	for i := range list.Items {
		names = append(names, list.Items[i].Name)
	}
	var live v1alpha1.Context
	if err := c.Get(ctx, client.ObjectKeyFromObject(owner), &live); err == nil && live.Spec.SecretRef != nil {
		names = append(names, live.Spec.SecretRef.Name)
	} else if client.IgnoreNotFound(err) != nil {
		return 0, fmt.Errorf("read Context %s/%s: %w", owner.Namespace, owner.Name, err)
	}
	last := 0
	for _, name := range names {
		if text, ok := strings.CutPrefix(name, secretPrefix(owner.Name)); ok {
			if n, err := strconv.Atoi(text); err == nil {
				last = max(last, n)
			}
		}
	}
	return last, nil
}

// Input returns input.json for a Context in the cluster.
func Input(ctx context.Context, c client.Client, namespace, name string) (contract.Input, error) {
	var live v1alpha1.Context
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &live); err != nil {
		return contract.Input{}, fmt.Errorf("read Context %s/%s: %w", namespace, name, err)
	}
	return contract.Input{
		SchemaVersion: contract.SchemaVersion,
		Context:       contract.InputContext{Name: live.Name, ID: live.Spec.ID, GitopsNamespace: live.Namespace},
		Prune:         live.Spec.Prune,
		Blueprint:     live.Spec.Blueprint,
	}, nil
}
