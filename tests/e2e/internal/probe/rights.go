package probe

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"
)

// expectedRights has the complete rights of a ServiceAccount.
type expectedRights struct {
	// Cluster has the rights that apply in every namespace.
	Cluster []expectedRule `json:"cluster"`
	// Namespaces has the further rights in one namespace. The check covers each
	// namespace in the map, with the empty ones.
	Namespaces map[string][]expectedRule `json:"namespaces"`
}

type expectedRule struct {
	Group     string   `json:"group"`
	Resources []string `json:"resources"`
	Names     []string `json:"names"`
	Verbs     []string `json:"verbs"`
	// Optional is true for a rule that permits its rights and does not require
	// them.
	Optional bool `json:"optional"`
}

// rightSet has one entry for each verb on one resource, such as
// "get secrets registry".
type rightSet map[string]bool

func (s rightSet) add(groups, resources, names, verbs []string) {
	if len(names) == 0 {
		names = []string{""}
	}
	for _, group := range groups {
		for _, resource := range resources {
			if group != "" {
				resource += "." + group
			}
			for _, name := range names {
				for _, verb := range verbs {
					s[strings.TrimSpace(verb+" "+resource+" "+name)] = true
				}
			}
		}
	}
}

// tableRights returns the rights that the rules require and the ones that they
// permit.
func tableRights(rules []expectedRule) (required, permitted rightSet) {
	required, permitted = rightSet{}, rightSet{}
	for _, rule := range rules {
		permitted.add([]string{rule.Group}, rule.Resources, rule.Names, rule.Verbs)
		if !rule.Optional {
			required.add([]string{rule.Group}, rule.Resources, rule.Names, rule.Verbs)
		}
	}
	return required, permitted
}

// compareRights returns a line for each right that is missing or that is too
// much. A right on one name is not too much when the same right without a name
// is permitted.
func compareRights(namespace string, got, required, permitted rightSet) []string {
	var problems []string
	for _, right := range slices.Sorted(maps.Keys(required)) {
		if !got[right] {
			problems = append(problems, fmt.Sprintf("namespace %s: missing right: %s", namespace, right))
		}
	}
	for _, right := range slices.Sorted(maps.Keys(got)) {
		words := strings.Fields(right)
		if !permitted[right] && (len(words) != 3 || !permitted[words[0]+" "+words[1]]) {
			problems = append(problems, fmt.Sprintf("namespace %s: right that is not in the table: %s", namespace, right))
		}
	}
	return problems
}

// defaultRights returns the rights that the API server gives to every
// ServiceAccount. The list is fixed, because a right that something else grants
// to all ServiceAccounts is a right that is not in the table.
func defaultRights() rightSet {
	rights := rightSet{}
	rights.add([]string{"authorization.k8s.io"}, []string{"selfsubjectaccessreviews", "selfsubjectrulesreviews"}, nil, []string{"create"})
	rights.add([]string{"authentication.k8s.io"}, []string{"selfsubjectreviews"}, nil, []string{"create"})
	rights.add([]string{"certificates.k8s.io"}, []string{"clustertrustbundles"}, nil, []string{"get", "list", "watch"})
	rights.add([]string{""}, []string{
		"/.well-known/openid-configuration", "/.well-known/openid-configuration/", "/openid/v1/jwks", "/openid/v1/jwks/",
		"/api", "/api/*", "/apis", "/apis/*", "/openapi", "/openapi/*",
		"/healthz", "/livez", "/readyz", "/version", "/version/",
	}, nil, []string{"get"})
	return rights
}

func (p *prober) rights(ctx context.Context, user, path string) error {
	data, err := os.ReadFile(path) //nolint:gosec // The path is an argument of the command.
	if err != nil {
		return err
	}
	var want expectedRights
	if err := yaml.UnmarshalStrict(data, &want); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if len(want.Namespaces) == 0 {
		return fmt.Errorf("%s has no namespaces", path)
	}

	defaults := defaultRights()
	var problems []string
	for _, namespace := range slices.Sorted(maps.Keys(want.Namespaces)) {
		got, err := p.rightsOf(ctx, user, namespace)
		if err != nil {
			return err
		}
		maps.DeleteFunc(got, func(right string, _ bool) bool { return defaults[right] })
		required, permitted := tableRights(slices.Concat(want.Cluster, want.Namespaces[namespace]))
		problems = append(problems, compareRights(namespace, got, required, permitted)...)
	}
	if len(problems) != 0 {
		return errors.New(user + ":\n" + strings.Join(problems, "\n"))
	}
	return nil
}

func (p *prober) rightsOf(ctx context.Context, user, namespace string) (rightSet, error) {
	config := rest.CopyConfig(p.config)
	config.Impersonate.UserName = user
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	review, err := client.AuthorizationV1().SelfSubjectRulesReviews().Create(ctx, &authorizationv1.SelfSubjectRulesReview{
		Spec: authorizationv1.SelfSubjectRulesReviewSpec{Namespace: namespace},
	}, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	rights := rightSet{}
	for _, rule := range review.Status.ResourceRules {
		rights.add(rule.APIGroups, rule.Resources, rule.ResourceNames, rule.Verbs)
	}
	for _, rule := range review.Status.NonResourceRules {
		rights.add([]string{""}, rule.NonResourceURLs, nil, rule.Verbs)
	}
	return rights, nil
}
