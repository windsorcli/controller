package probe

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/tests/e2e/internal/suite"
)

// minLine is the length from which windsor masks one line of a value.
const minLine = 8

// encodings returns each form of the value to search, by its name.
func encodings(value string) map[string]string {
	forms := map[string]string{}
	add := func(prefix, text string) {
		var escaped bytes.Buffer
		encoder := json.NewEncoder(&escaped)
		encoder.SetEscapeHTML(false)
		_ = encoder.Encode(text)
		html, _ := json.Marshal(text)
		sum := sha256.Sum256([]byte(text))
		for name, form := range map[string]string{
			"plain":                      text,
			"base64":                     base64.RawStdEncoding.EncodeToString([]byte(text)),
			"URL-safe base64":            base64.RawURLEncoding.EncodeToString([]byte(text)),
			"JSON-escaped":               strings.Trim(strings.TrimSpace(escaped.String()), `"`),
			"JSON-escaped for HTML":      strings.Trim(string(html), `"`),
			"URL-encoded for a query":    url.QueryEscape(text),
			"URL-encoded for a path":     url.PathEscape(text),
			"SHA-256 in hexadecimal":     hex.EncodeToString(sum[:]),
			"SHA-256 in base64":          base64.RawStdEncoding.EncodeToString(sum[:]),
			"SHA-256 in URL-safe base64": base64.RawURLEncoding.EncodeToString(sum[:]),
		} {
			forms[prefix+name] = form
		}
	}
	add("", value)
	lines := strings.Split(value, "\n")
	for i, line := range lines {
		if len(lines) > 1 && len(line) >= minLine {
			add(fmt.Sprintf("line %d, ", i+1), line)
		}
	}
	return forms
}

type place struct {
	name string
	// texts has the content of each item in the place, by the name of the item.
	texts map[string]string
}

// testOf has the test of the function that fills a place. The controller gets
// alerts and metrics in later changes than its first runs, so the place can be
// empty while that test is pending.
var testOf = map[string]string{"alerts": "alert-slack", "metrics": "metrics"}

// mayBeEmpty reports whether the place needs no item.
func mayBeEmpty(place string, pending []string) bool {
	test, ok := testOf[place]
	return ok && slices.Contains(pending, test)
}

// search returns a line for each item that has a form of the value, and for
// each place with no item that must have one.
func search(places []place, forms map[string]string, pending []string) []string {
	var problems []string
	for _, place := range places {
		if len(place.texts) == 0 && !mayBeEmpty(place.name, pending) {
			problems = append(problems, "nothing to search in: "+place.name)
		}
		for item, text := range place.texts {
			for form, encoded := range forms {
				if strings.Contains(text, encoded) {
					problems = append(problems, fmt.Sprintf("%s, %s has the value (%s)", place.name, item, form))
				}
			}
		}
	}
	return problems
}

func (p *prober) leaks(ctx context.Context, path, pendingPath string, timeout time.Duration) error {
	value, err := os.ReadFile(path) //nolint:gosec // The path is an argument of the command.
	if err != nil {
		return err
	}
	pending, err := suite.LoadPending(pendingPath)
	if err != nil {
		return err
	}
	// An alert can arrive some seconds after the run that causes it.
	var places []place
	err = wait.PollUntilContextTimeout(ctx, time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		if places, err = p.places(ctx, pending); err != nil {
			return false, err
		}
		return !slices.ContainsFunc(places, func(place place) bool {
			return len(place.texts) == 0 && !mayBeEmpty(place.name, pending)
		}), nil
	})
	if err != nil && !wait.Interrupted(err) {
		return err
	}
	for _, place := range places {
		_, _ = fmt.Fprintf(p.stdout, "Searched %s: %d\n", place.name, len(place.texts))
	}
	if problems := search(places, encodings(strings.TrimSuffix(string(value), "\n")), pending); len(problems) != 0 {
		return errors.New(strings.Join(problems, "\n"))
	}
	return nil
}

func (p *prober) places(ctx context.Context, pending []string) ([]place, error) {
	var places []place
	for _, resource := range []string{"contexts", "runs"} {
		list, err := p.dynamic.Resource(v1alpha1.GroupVersion.WithResource(resource)).Namespace(p.namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, err
		}
		texts := map[string]string{}
		for _, item := range list.Items {
			texts[item.GetName()] = objectText(item.Object)
		}
		places = append(places, place{resource, texts})
	}

	events, err := p.dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "events"}).Namespace(p.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	texts := map[string]string{}
	for _, item := range events.Items {
		if about, _ := item.Object["involvedObject"].(map[string]any); about["kind"] == "Run" || about["kind"] == "Context" {
			texts[item.GetName()] = objectText(item.Object)
		}
	}
	places = append(places, place{"events", texts})

	for name, selector := range map[string]string{"logs of the controller": ControllerLabel, "logs of the Jobs": "batch.kubernetes.io/job-name"} {
		texts, err := p.logs(ctx, selector)
		if err != nil {
			return nil, err
		}
		places = append(places, place{name, texts})
	}

	metrics, err := p.scrape(ctx)
	if err != nil && !mayBeEmpty("metrics", pending) {
		return nil, err
	}
	places = append(places, place{"metrics", metrics})

	maps, err := p.client.CoreV1().ConfigMaps(p.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	alerts, plans := map[string]string{}, map[string]string{}
	for _, item := range maps.Items {
		switch {
		case item.Name == "alerts":
			if text := item.Data["requests.json"]; text != "" {
				alerts[item.Name] = decodedJSON(text)
			}
		case item.Immutable != nil && *item.Immutable:
			if plans[item.Name], err = configMapText(item); err != nil {
				return nil, err
			}
		}
	}
	return append(places, place{"alerts", alerts}, place{"stored plans", plans}), nil
}

func (p *prober) logs(ctx context.Context, selector string) (map[string]string, error) {
	pods, err := p.pods(ctx, selector)
	if err != nil {
		return nil, err
	}
	texts := map[string]string{}
	for _, pod := range pods {
		for _, container := range append(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses...) {
			if container.State.Waiting != nil {
				continue
			}
			data, err := p.client.CoreV1().Pods(p.namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: container.Name}).DoRaw(ctx)
			if err != nil {
				return nil, err
			}
			texts[pod.Name+"/"+container.Name] = string(data)
		}
	}
	return texts, nil
}

// objectText joins the strings in an object, so a search finds a value with no
// knowledge of the JSON encoding of the API server.
func objectText(object any) string {
	var out strings.Builder
	var walk func(any)
	walk = func(node any) {
		switch node := node.(type) {
		case string:
			out.WriteString(node + "\n")
		case []any:
			for _, item := range node {
				walk(item)
			}
		case map[string]any:
			for name, item := range node {
				out.WriteString(name + "\n")
				walk(item)
			}
		}
	}
	walk(object)
	return out.String()
}

func decodedJSON(text string) string {
	var node any
	if json.Unmarshal([]byte(text), &node) != nil {
		return text
	}
	return text + "\n" + objectText(node)
}

func configMapText(item corev1.ConfigMap) (string, error) {
	var out strings.Builder
	for _, text := range item.Data {
		out.WriteString(decodedJSON(text) + "\n")
	}
	for name, data := range item.BinaryData {
		if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
			reader, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				return "", fmt.Errorf("ConfigMap %s, %s: %w", item.Name, name, err)
			}
			if data, err = io.ReadAll(reader); err != nil {
				return "", fmt.Errorf("ConfigMap %s, %s: %w", item.Name, name, err)
			}
		}
		out.WriteString(decodedJSON(string(data)) + "\n")
	}
	return out.String(), nil
}
