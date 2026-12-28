package kube

import (
	"context"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/windsorcli/controller/api/v1alpha1"
	"github.com/windsorcli/controller/internal/engine"
)

var (
	phaseDesc = prometheus.NewDesc("windsor_context_phase",
		"1 for the phase of the current run of a context, and 0 for each other phase.", []string{"context", "phase"}, nil)
	lastAppliedDesc = prometheus.NewDesc("windsor_context_last_applied_timestamp_seconds",
		"When the last applied run of a context finished.", []string{"context"}, nil)
	heldRunsDesc = prometheus.NewDesc("windsor_context_held_runs",
		"The runs of a context that wait for an approval.", []string{"context"}, nil)
	driftDesc = prometheus.NewDesc("windsor_context_drift_objects",
		"The objects of a context that differ from the applied input.", []string{"context"}, nil)

	phases = []engine.Phase{
		engine.PhasePlanning, engine.PhaseHeld, engine.PhaseApplying, engine.PhaseApplied,
		engine.PhaseChecked, engine.PhaseFailed, engine.PhaseSuperseded,
	}

	unhealthyDesc = prometheus.NewDesc("windsor_context_unhealthy",
		"1 when an object of the last applied run of a context is not ready.", []string{"context"}, nil)

	contextGauges = &gauges{}
)

func init() { metrics.Registry.MustRegister(contextGauges) }

// gauges is the metrics of the contexts as the last pass read them. Each pass
// replaces them all, so a context that is gone has no series.
type gauges struct {
	mu      sync.Mutex
	current []prometheus.Metric
}

// Describe implements [prometheus.Collector].
func (g *gauges) Describe(descs chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{phaseDesc, lastAppliedDesc, heldRunsDesc, driftDesc, unhealthyDesc} {
		descs <- d
	}
}

// Collect implements [prometheus.Collector].
func (g *gauges) Collect(out chan<- prometheus.Metric) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, m := range g.current {
		out <- m
	}
}

func (g *gauges) set(contexts []v1alpha1.Context, runs []v1alpha1.Run) {
	phaseOf := map[string]engine.Phase{}
	held := map[string]int{}
	for i := range runs {
		phase := engine.Phase(runs[i].Status.Phase)
		phaseOf[runs[i].Name] = phase
		if phase == engine.PhaseHeld {
			held[runs[i].Spec.ContextRef.Name]++
		}
	}
	var current []prometheus.Metric
	gauge := func(d *prometheus.Desc, value float64, labels ...string) {
		current = append(current, prometheus.MustNewConstMetric(d, prometheus.GaugeValue, value, labels...))
	}
	for i := range contexts {
		c := &contexts[i]
		for _, phase := range phases {
			value := 0.0
			if phaseOf[c.Status.CurrentRun] == phase {
				value = 1
			}
			gauge(phaseDesc, value, c.Name, string(phase))
		}
		if last := c.Status.LastApplied; last != nil && last.Time != nil {
			gauge(lastAppliedDesc, float64(last.Time.Unix()), c.Name)
		}
		gauge(heldRunsDesc, float64(held[c.Name]), c.Name)
		drift := 0.0
		if c.Status.Drift != nil {
			drift = float64(c.Status.Drift.Count)
		}
		gauge(driftDesc, drift, c.Name)
		unhealthy := 0.0
		if ready := meta.FindStatusCondition(c.Status.Conditions, v1alpha1.ConditionReady); ready != nil && ready.Reason == reasonUnhealthy {
			unhealthy = 1
		}
		gauge(unhealthyDesc, unhealthy, c.Name)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.current = current
}

// measure reads the contexts and the runs again, and sets the metrics after
// them.
func (r *Reconciler) measure(ctx context.Context) error {
	var contexts v1alpha1.ContextList
	if err := r.client.List(ctx, &contexts, client.InNamespace(r.namespace)); err != nil {
		return storeError(err, "list the contexts")
	}
	var runs v1alpha1.RunList
	if err := r.client.List(ctx, &runs, client.InNamespace(r.namespace)); err != nil {
		return storeError(err, "list the runs")
	}
	contextGauges.set(contexts.Items, runs.Items)
	return nil
}
