package kube

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/windsorcli/controller/internal/engine"
	"github.com/windsorcli/controller/internal/exchange"
)

const (
	leaseName     = "windsor-controller"
	tlsSecretName = "windsor-controller-tls" //nolint:gosec // The name of a Secret is not a secret.
	caConfigMap   = "windsor-controller-ca"
	// shutdownTimeout is longer than the 75 seconds that the endpoint waits for
	// its open requests. The grace period of the pod MUST be longer still.
	shutdownTimeout = 80 * time.Second
)

// Options are the settings of the controller.
type Options struct {
	// Namespace has the contexts, their runs, and the Jobs.
	Namespace string
	// Service is the name of the Service in front of the endpoint.
	Service string
	// EndpointAddress is where the endpoint for the runners listens.
	EndpointAddress string
	// MetricsAddress is where the metrics are, without TLS. "0" turns them off.
	MetricsAddress string
	// HealthAddress is where the probes of the kubelet are.
	HealthAddress string
	// Job has the settings of the Jobs. Run sets its Endpoint and CAConfigMap.
	Job JobOptions
	// UnusedSecretAge is the age at which a handoff Secret that nothing uses is
	// deleted.
	UnusedSecretAge time.Duration
	// AlertSecret names the Secret with the settings of the alerts. Empty turns
	// alerts off, and so does a Secret that does not exist.
	AlertSecret string
	Log         *slog.Logger
}

func (o Options) validate() error {
	switch {
	case o.Namespace == "":
		return errors.New("the namespace is missing")
	case o.Service == "":
		return errors.New("the name of the Service is missing")
	case o.Job.Image == "":
		return errors.New("the image of the runner is missing")
	case o.Job.PlanServiceAccount == "" || o.Job.ApplyServiceAccount == "":
		return errors.New("a ServiceAccount of the Jobs is missing")
	case o.Job.PlanTimeout < time.Second || o.Job.ApplyTimeout < time.Second || o.Job.StopTimeout < time.Second:
		return errors.New("a time limit of the Jobs is shorter than one second")
	case o.Job.Memory.Sign() <= 0:
		return errors.New("the memory limit of the Jobs is not positive")
	case o.UnusedSecretAge < time.Second:
		return errors.New("the age of an unused handoff Secret is shorter than one second")
	}
	return nil
}

// Run runs the controller until ctx ends. Every pod of the controller serves the
// endpoint for the runners, and the one that has the Lease moves the contexts
// on.
func Run(ctx context.Context, config *rest.Config, o Options) error {
	if err := o.validate(); err != nil {
		return err
	}
	logger := logr.FromSlogHandler(o.Log.Handler())
	log.SetLogger(logger)
	klog.SetSlogLogger(o.Log)

	scheme, err := NewScheme()
	if err != nil {
		return err
	}
	// The client of the manager reads objects from a cache, which can be behind
	// the last write. Everything that decides uses this one.
	direct, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("connect to the API server: %w", err)
	}
	timeout := shutdownTimeout
	m, err := manager.New(config, manager.Options{
		Scheme: scheme,
		Logger: logger,
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{o.Namespace: {}},
			ByObject:          map[client.Object]cache.ByObject{&corev1.Secret{}: {Label: labels.SelectorFromSet(labels.Set(handoffSecrets))}},
		},
		Metrics:                       metricsserver.Options{BindAddress: o.MetricsAddress},
		HealthProbeBindAddress:        o.HealthAddress,
		LeaderElection:                true,
		LeaderElectionID:              leaseName,
		LeaderElectionNamespace:       o.Namespace,
		LeaderElectionReleaseOnCancel: true,
		GracefulShutdownTimeout:       &timeout,
	})
	if err != nil {
		return fmt.Errorf("start the manager: %w", err)
	}

	// The name has no cluster domain, because a cluster can have another one than
	// cluster.local. The DNS search list of a pod adds it.
	host := fmt.Sprintf("%s.%s.svc", o.Service, o.Namespace)
	o.Job.Endpoint, o.Job.CAConfigMap = "https://"+host, caConfigMap
	store := NewStore(direct, o.Namespace)
	// The controller has the right to write events of the core group only.
	store.RecordEvents(m.GetEventRecorderFor("windsor-controller")) //nolint:staticcheck // the new recorder writes to events.k8s.io
	e := engine.New(engine.Options{
		Store:           store,
		Runner:          NewRunner(direct, o.Namespace, o.Job),
		Logger:          o.Log,
		GitopsNamespace: o.Namespace,
	})
	certificate := NewCertificate(direct, CertificateOptions{
		Namespace: o.Namespace, Host: host, Secret: tlsSecretName, ConfigMap: caConfigMap, Log: o.Log,
	})
	server := exchange.NewServer(exchange.ServerOptions{
		Exchange:      e,
		Authenticator: NewAuthenticator(direct, o.Namespace),
		Certificate:   certificate.Get,
		Address:       o.EndpointAddress,
		Log:           o.Log,
	})
	if err := errors.Join(
		m.Add(certificate),
		m.Add(everyPod{server}),
		m.AddHealthzCheck("ping", healthz.Ping),
		m.AddReadyzCheck("certificate", certificate.Ready),
		NewReconciler(direct, o.Namespace, e).SetupWithManager(m),
		NewCleaner(direct, o.Namespace, o.UnusedSecretAge, o.Log).SetupWithManager(m),
		NewNotifier(direct, o.Namespace, o.AlertSecret, o.Log).SetupWithManager(m),
	); err != nil {
		return fmt.Errorf("set up the manager: %w", err)
	}
	return m.Start(ctx)
}

// everyPod is a part of the program that does not wait for the Lease.
type everyPod struct{ manager.Runnable }

func (everyPod) NeedLeaderElection() bool { return false }
