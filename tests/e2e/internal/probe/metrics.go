package probe

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	seriesLine  = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})?\s+(\S+)`)
	seriesLabel = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"`)
	expectation = regexp.MustCompile(`^(\S.*?)\s*([=<>])\s*([^\s="{}]+)$`)
)

type series struct {
	name   string
	labels map[string]string
	value  float64
}

type expected struct {
	text     string
	series   series
	operator string
}

func (e expected) holds(got []series) bool {
	for _, s := range got {
		if s.name != e.series.name || !hasLabels(s.labels, e.series.labels) {
			continue
		}
		switch e.operator {
		case "=":
			return s.value == e.series.value
		case "<":
			return s.value < e.series.value
		case ">":
			return s.value > e.series.value
		}
	}
	return false
}

func hasLabels(got, want map[string]string) bool {
	for name, value := range want {
		if got[name] != value {
			return false
		}
	}
	return true
}

func parseLabels(text string) map[string]string {
	labels := map[string]string{}
	for _, match := range seriesLabel.FindAllStringSubmatch(text, -1) {
		labels[match[1]] = match[2]
	}
	return labels
}

func parseSeries(text string) []series {
	var all []series
	for line := range strings.Lines(text) {
		match := seriesLine.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		if value, err := strconv.ParseFloat(match[3], 64); err == nil {
			all = append(all, series{match[1], parseLabels(match[2]), value})
		}
	}
	return all
}

// parseExpectations reads arguments such as `name{label="value"} > 3`. A time
// in RFC 3339 is the number of seconds since 1970.
func parseExpectations(args []string) ([]expected, error) {
	var all []expected
	for _, arg := range args {
		match := expectation.FindStringSubmatch(arg)
		if match == nil {
			return nil, fmt.Errorf("%q is not an expectation", arg)
		}
		number := match[3]
		if t, err := time.Parse(time.RFC3339, number); err == nil {
			number = strconv.FormatInt(t.Unix(), 10)
		}
		parsed := parseSeries(match[1] + " " + number)
		if len(parsed) != 1 {
			return nil, fmt.Errorf("%q is not an expectation", arg)
		}
		all = append(all, expected{arg, parsed[0], match[2]})
	}
	return all, nil
}

// metrics waits until one pod of the controller has every expected series.
func (p *prober) metrics(ctx context.Context, want []expected, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		err := p.checkMetrics(ctx, want)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

func (p *prober) checkMetrics(ctx context.Context, want []expected) error {
	texts, err := p.scrape(ctx)
	if err != nil {
		return err
	}
	var problems []error
	for pod, text := range texts {
		got := parseSeries(text)
		var missing []string
		for _, e := range want {
			if !e.holds(got) {
				missing = append(missing, e.text)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		problems = append(problems, fmt.Errorf("pod %s does not have: %s\nIt has:\n%s", pod, strings.Join(missing, "; "), windsorSeries(text)))
	}
	return errors.Join(problems...)
}

func windsorSeries(text string) string {
	var lines []string
	for line := range strings.Lines(text) {
		if strings.HasPrefix(line, "windsor_") {
			lines = append(lines, "  "+line)
		}
	}
	return strings.Join(lines, "")
}

func (p *prober) scrape(ctx context.Context) (map[string]string, error) {
	pods, err := p.pods(ctx, ControllerLabel)
	if err != nil {
		return nil, err
	}
	if len(pods) == 0 {
		return nil, errors.New("the controller has no pod")
	}
	texts := map[string]string{}
	for _, pod := range pods {
		data, err := p.client.CoreV1().RESTClient().Get().Namespace(p.namespace).
			Resource("pods").Name(pod.Name + ":8080").SubResource("proxy").Suffix("metrics").DoRaw(ctx)
		if err != nil {
			return nil, fmt.Errorf("metrics of pod %s: %w", pod.Name, err)
		}
		texts[pod.Name] = string(data)
	}
	return texts, nil
}
