package stub

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/tests/e2e/internal/contract"
)

// plannedChange is a change and the write that makes it. The write is nil for a
// change that the script only lists.
type plannedChange struct {
	contract.Change
	write func(context.Context) error
}

// result is the part of the document that depends on the cluster.
type result struct {
	changes        []plannedChange
	kustomizations []contract.Kustomization
	orphans        []contract.ObjectName
	// objects has a write for each real object of the script, also for one
	// that already has the contents of its manifest.
	objects []plannedChange
}

func (r *result) list() []contract.Change {
	changes := make([]contract.Change, 0, len(r.changes))
	for _, p := range r.changes {
		changes = append(changes, p.Change)
	}
	return changes
}

// add adds a change. A change that has a write replaces an equal one that the
// script lists.
func (r *result) add(change contract.Change, write func(context.Context) error) error {
	change.Cascades = contract.Cascades(change)
	i := slices.IndexFunc(r.changes, func(p plannedChange) bool { return sameObject(p.Change, change) })
	if i < 0 {
		r.changes = append(r.changes, plannedChange{change, write})
		return nil
	}
	if (r.changes[i].write == nil) == (write == nil) || r.changes[i].Action != change.Action {
		return fail(contract.Internal, "stub script: %s %s/%s has two changes by %s", change.Kind, change.Namespace, change.Name, change.By)
	}
	if write != nil {
		r.changes[i].write = write
	}
	return nil
}

func sameObject(a, b contract.Change) bool {
	return a.By == b.By && a.Group == b.Group && a.Kind == b.Kind && a.Namespace == b.Namespace && a.Name == b.Name &&
		a.Kustomization == b.Kustomization
}

// sources lists the sources of the input.
func sources(in contract.Input) ([]contract.Source, error) {
	list := []contract.Source{}
	for _, s := range in.Blueprint.Sources {
		out := contract.Source{Name: s.Name, URL: s.URL, Type: contract.SourceGit}
		if isOCI(s) {
			if s.Digest == "" {
				return nil, fail(contract.InputInvalid, "The OCI source %s has no digest.", s.Name)
			}
			out.Type, out.Digest = contract.SourceOCI, string(s.Digest)
		} else if s.Ref != nil {
			for _, ref := range []string{s.Ref.Commit, s.Ref.Name, s.Ref.SemVer, s.Ref.Tag, s.Ref.Branch} {
				if ref != "" {
					out.Ref = ref
					break
				}
			}
		}
		list = append(list, out)
	}
	return list, nil
}

func isOCI(s v1alpha1.Source) bool { return strings.HasPrefix(s.URL, "oci://") }

// inspect finds the changes between the input and the cluster of the script.
func (r *run) inspect(ctx context.Context, cluster Cluster) (*result, error) {
	res := &result{kustomizations: []contract.Kustomization{}, orphans: []contract.ObjectName{}}
	for _, c := range cluster.Changes {
		err := res.add(contract.Change{
			Action: c.Action, By: c.By, Group: c.Group, Kind: c.Kind, Namespace: c.Namespace, Name: c.Name,
			Kustomization: c.Kustomization, Recreate: c.Recreate,
		}, nil)
		if err != nil {
			return nil, err
		}
	}
	namespace := r.input.Context.Namespace()
	for i := range cluster.MoreCreates {
		res.changes = append(res.changes, plannedChange{Change: contract.Change{
			Action: contract.ActionCreate, By: contract.ByWindsor, Kind: "ConfigMap", Namespace: namespace, Name: longName(i),
		}})
	}
	if err := r.inspectKustomizations(cluster, res); err != nil {
		return nil, err
	}
	if err := r.inspectObjects(ctx, cluster, res); err != nil {
		return nil, err
	}
	slices.SortFunc(res.changes, func(a, b plannedChange) int { return contract.CompareChanges(a.Change, b.Change) })
	r.markForce(res)
	return res, nil
}

// longName returns the longest name that Kubernetes accepts. It has no pattern
// that gzip can use, and is the same for each run.
func longName(i int) string {
	var b strings.Builder
	for part := 0; b.Len() < 253; part++ {
		sum := sha256.Sum256(fmt.Appendf(nil, "%d/%d", i, part))
		b.WriteString(hex.EncodeToString(sum[:]))
	}
	return b.String()[:253]
}

func (r *run) inspectKustomizations(cluster Cluster, res *result) error {
	namespace := r.input.Context.Namespace()
	scripted := map[contract.ObjectName]Kustomization{}
	for _, k := range cluster.Kustomizations {
		key := contract.ObjectName{Namespace: orDefault(k.Namespace, namespace), Name: k.Name}
		if _, ok := scripted[key]; ok {
			return fail(contract.Internal, "stub script: Kustomization %s/%s is listed two times", key.Namespace, key.Name)
		}
		scripted[key] = k
	}

	for _, k := range r.input.Blueprint.Kustomize {
		key := contract.ObjectName{Namespace: orDefault(k.Namespace, namespace), Name: k.Name}
		script := scripted[key]
		delete(scripted, key)
		i := slices.IndexFunc(r.input.Blueprint.Sources, func(s v1alpha1.Source) bool { return s.Name == k.Source })
		if i < 0 {
			return fail(contract.InputInvalid, "The Kustomization %s has the source %q, which the blueprint does not have.", k.Name, k.Source)
		}
		out, err := script.entry(key)
		if err != nil {
			return err
		}
		if !isOCI(r.input.Blueprint.Sources[i]) {
			if script.Deletes != nil && script.Deletes.Status != contract.DeletesNotChecked {
				return fail(contract.Internal, "stub script: %s has a Git source, so its deletes are not checked", k.Name)
			}
			out.Deletes = contract.Deletes{Status: contract.DeletesNotChecked, Reason: contract.ReasonGitSource}
			out.InventoryDigest = ""
		}
		if r.doc.Command == contract.CommandApply {
			out.Health = &contract.Health{Ready: "True", Reason: "ReconciliationSucceeded"}
			if script.Health != nil {
				out.Health = script.Health
			}
		}
		res.kustomizations = append(res.kustomizations, out)
	}

	var rest []contract.ObjectName
	for key := range scripted {
		rest = append(rest, key)
	}
	slices.SortFunc(rest, func(a, b contract.ObjectName) int {
		return strings.Compare(a.Name+"\x00"+a.Namespace, b.Name+"\x00"+b.Namespace)
	})
	for _, key := range rest {
		if !r.input.Prune {
			res.orphans = append(res.orphans, key)
			continue
		}
		if err := removeKustomization(key, scripted[key], res); err != nil {
			return err
		}
	}
	return nil
}

// entry is what the document says about a Kustomization with no more facts
// than the script has.
func (k Kustomization) entry(key contract.ObjectName) (contract.Kustomization, error) {
	out := contract.Kustomization{Name: key.Name, Namespace: key.Namespace, Deletes: contract.Deletes{Status: contract.DeletesKnown}}
	if k.Deletes != nil {
		out.Deletes = *k.Deletes
	}
	out.InventoryDigest = k.InventoryDigest
	if k.Inventory != nil {
		digest, err := contract.InventoryDigest(*k.Inventory)
		if err != nil {
			return out, err
		}
		out.InventoryDigest = digest
	}
	return out, nil
}

// removeKustomization lists the delete of a Kustomization that left the input,
// and the objects in its inventory that Flux then deletes.
func removeKustomization(key contract.ObjectName, k Kustomization, res *result) error {
	out, err := k.entry(key)
	if err != nil {
		return err
	}
	if k.Deletes == nil && k.Inventory == nil {
		out.Deletes = contract.Deletes{Status: contract.DeletesUnknown, Reason: contract.ReasonInventoryMissing}
		out.InventoryDigest = ""
	}
	res.kustomizations = append(res.kustomizations, out)
	err = res.add(contract.Change{
		Action: contract.ActionDelete, By: contract.ByWindsor, Group: contract.KustomizeGroup, Kind: "Kustomization",
		Namespace: key.Namespace, Name: key.Name,
	}, nil)
	if err != nil || k.Inventory == nil || out.Deletes.Status != contract.DeletesKnown || (k.Prune != nil && !*k.Prune) {
		return err
	}
	for _, id := range *k.Inventory {
		object, err := parseInventoryID(id)
		if err != nil {
			return err
		}
		err = res.add(contract.Change{
			Action: contract.ActionDelete, By: contract.ByFlux, Group: object.Group, Kind: object.Kind,
			Namespace: object.Namespace, Name: object.Name, Kustomization: key.Name,
		}, nil)
		if err != nil {
			return err
		}
	}
	return nil
}

// parseInventoryID reads an identifier of the Flux inventory. A colon in the
// name of an RBAC object is "__" in the identifier.
func parseInventoryID(id string) (contract.Object, error) {
	namespace, rest, ok := strings.Cut(id, "_")
	kindAt := strings.LastIndex(rest, "_")
	if !ok || kindAt < 0 {
		return contract.Object{}, fail(contract.Internal, "stub script: %q is not <namespace>_<name>_<group>_<kind>", id)
	}
	groupAt := strings.LastIndex(rest[:kindAt], "_")
	if groupAt <= 0 || kindAt == len(rest)-1 {
		return contract.Object{}, fail(contract.Internal, "stub script: %q is not <namespace>_<name>_<group>_<kind>", id)
	}
	return contract.Object{
		Namespace: namespace,
		Name:      strings.ReplaceAll(rest[:groupAt], "__", ":"),
		Group:     rest[groupAt+1 : kindAt],
		Kind:      rest[kindAt+1:],
	}, nil
}

// inspectObjects compares the real objects of the script with the cluster.
func (r *run) inspectObjects(ctx context.Context, cluster Cluster, res *result) error {
	var wanted, removed []*unstructured.Unstructured
	for _, object := range cluster.Objects {
		wanted = append(wanted, &unstructured.Unstructured{Object: object})
	}
	for _, ref := range cluster.Removed {
		removed = append(removed, emptyObject(ref.APIVersion, ref.Kind, ref.Namespace, ref.Name))
	}
	if cluster.WriteSecrets {
		for _, secret := range r.secrets.Secrets {
			for _, namespace := range secret.Namespaces {
				u := emptyObject("v1", "Secret", namespace, secret.Name)
				data := map[string]any{}
				for key, value := range secret.Data {
					data[key] = base64.StdEncoding.EncodeToString([]byte(value))
				}
				u.Object["data"] = data
				wanted = append(wanted, u)
			}
		}
		for _, name := range r.input.PreviousSecrets {
			stays := slices.ContainsFunc(wanted, func(u *unstructured.Unstructured) bool {
				return u.GetKind() == "Secret" && u.GetNamespace() == name.Namespace && u.GetName() == name.Name
			})
			if !stays {
				removed = append(removed, emptyObject("v1", "Secret", name.Namespace, name.Name))
			}
		}
	}

	for _, u := range wanted {
		action, err := compare(ctx, r.client, u)
		if err != nil {
			return err
		}
		apply := func(ctx context.Context) error { return write(ctx, r.client, u) }
		res.objects = append(res.objects, plannedChange{changeOf(u, action), apply})
		if action == "" {
			continue
		}
		if err := res.add(changeOf(u, action), apply); err != nil {
			return err
		}
	}
	if !r.input.Prune {
		return nil
	}
	for _, u := range removed {
		found, err := exists(ctx, r.client, u)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		err = res.add(changeOf(u, contract.ActionDelete), func(ctx context.Context) error { return remove(ctx, r.client, u) })
		if err != nil {
			return err
		}
	}
	return nil
}

func changeOf(u *unstructured.Unstructured, action string) contract.Change {
	object := objectOf(u)
	return contract.Change{
		Action: action, By: contract.ByWindsor, Group: object.Group, Kind: object.Kind, Namespace: object.Namespace, Name: object.Name,
	}
}

// markForce marks each Kustomization of the input that has force, when the
// changes have the Kustomization or its source.
func (r *run) markForce(res *result) {
	namespace := r.input.Context.Namespace()
	for _, k := range r.input.Blueprint.Kustomize {
		if k.Force == nil || !*k.Force {
			continue
		}
		changed := slices.ContainsFunc(res.changes, func(p plannedChange) bool {
			if p.By != contract.ByWindsor {
				return false
			}
			return p.Group == contract.KustomizeGroup && p.Kind == "Kustomization" && p.Name == k.Name ||
				p.Group == contract.SourceGroup && p.Name == k.Source
		})
		for i := range res.kustomizations {
			out := &res.kustomizations[i]
			if out.Name == k.Name && out.Namespace == orDefault(k.Namespace, namespace) {
				out.Force = changed
			}
		}
	}
}

// pullSources pulls each OCI source with the credentials in its Secret.
func (r *run) pullSources(ctx context.Context) error {
	for _, s := range r.input.Blueprint.Sources {
		if !isOCI(s) {
			continue
		}
		var auths map[string]dockerAuth
		if s.SecretName != "" {
			var err error
			if auths, err = r.registryAuths(ctx, s.SecretName); err != nil {
				return err
			}
		}
		if err := pull(ctx, s.URL, string(s.Digest), auths); err != nil {
			return err
		}
		r.log("Pulled source %s", s.Name)
	}
	return nil
}

func (r *run) registryAuths(ctx context.Context, name string) (map[string]dockerAuth, error) {
	u := emptyObject("v1", "Secret", r.input.Context.Namespace(), name)
	object := objectOf(u)
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(u), u); err != nil {
		if client.IgnoreNotFound(err) == nil {
			f := fail(contract.RegistryDenied, "The Secret %s with the registry credentials does not exist.", name)
			f.info.Object = &object
			return nil, f
		}
		return nil, apiFailure(err, &object, false)
	}
	encoded, _, _ := unstructured.NestedString(u.Object, "data", ".dockerconfigjson")
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err == nil {
		var auths map[string]dockerAuth
		if auths, err = parseAuths(data); err == nil {
			return auths, nil
		}
	}
	f := fail(contract.RegistryDenied, "The Secret %s has no valid .dockerconfigjson.", name)
	f.info.Object = &object
	return nil, f
}

func orDefault(value, def string) string {
	if value == "" {
		return def
	}
	return value
}
