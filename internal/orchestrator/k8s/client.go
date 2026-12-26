// Package k8s implements orchestrator.Orchestrator against a Kubernetes
// cluster (K3s in the common case).
//
// Everything here is single-cluster on purpose. Multi-cluster placement is a
// different implementation of the same interface and belongs to whatever wraps
// the engine, not to the engine.
package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	metricsv "k8s.io/metrics/pkg/client/clientset/versioned"

	"github.com/kingzion24/ozymandis/internal/orchestrator"
)

// Config selects how to reach the cluster.
type Config struct {
	// InCluster uses the service account mounted into the pod. Takes
	// precedence over Kubeconfig.
	InCluster bool

	// Kubeconfig is a path to a kubeconfig file. Empty falls back to the
	// standard client-go loading rules (KUBECONFIG, then ~/.kube/config).
	Kubeconfig string

	// IngressNamespace is where the ingress controller runs. Empty turns off
	// namespace network isolation entirely — see ensureNetworkPolicy for why a
	// policy applied without knowing the edge would take every public app
	// offline.
	IngressNamespace string

	// EgressAllow is the private addresses apps and builds may reach, on top of
	// the internet.
	EgressAllow []netip.Prefix
}

// Orchestrator applies workloads to a single Kubernetes cluster.
type Orchestrator struct {
	client kubernetes.Interface

	// dynamic reaches custom resources — the k3s Helm controller's
	// HelmChartConfig, so far. Nil in tests using the fake clientset, which is
	// why every use checks: a fake cluster has no CRDs to configure.
	dynamic dynamic.Interface

	// metrics is optional. metrics-server is not installed in every K3s
	// cluster, and utilisation percentages are a nice-to-have rather than a
	// prerequisite for managing workloads.
	metrics metricsv.Interface

	// restCfg is kept for the one operation the typed clientset cannot express:
	// exec, which needs a SPDY connection built from the same credentials
	// rather than a request/response round trip.
	//
	// Nil for an orchestrator built with NewWithClient — which is every test
	// using the fake clientset — and Exec reports that rather than dereferencing
	// it. A fake cluster has no API server to dial.
	restCfg *rest.Config

	// ingressNamespace is the one namespace outside an owner's own that may
	// reach their pods. Empty means network isolation is off.
	ingressNamespace string

	// egressAllow is added to every egress policy. See Config.EgressAllow.
	egressAllow []netip.Prefix

	log *slog.Logger
}

// Compile-time check that this satisfies the seam.
var _ orchestrator.Orchestrator = (*Orchestrator)(nil)

// New connects to a cluster and verifies it is reachable.
//
// Connecting eagerly is deliberate: a misconfigured cluster should fail at
// startup with a clear message, not at a customer's first deploy.
func New(ctx context.Context, cfg Config, log *slog.Logger) (*Orchestrator, error) {
	o, err := Connect(cfg, log)
	if err != nil {
		return nil, err
	}
	if err := o.Ping(ctx); err != nil {
		return nil, err
	}
	return o, nil
}

// Connect builds the clients for a cluster without asking whether it answers.
//
// Separate from New for the caller that must keep going when it does not. The
// clients dial on use, so an orchestrator built while the API server was down
// starts working the moment it comes back — and until then every call fails
// with the real reason, which is what a control plane that has lost its
// cluster should be reporting.
func Connect(cfg Config, log *slog.Logger) (*Orchestrator, error) {
	restCfg, err := restConfig(cfg)
	if err != nil {
		return nil, err
	}

	client, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("k8s: build clientset: %w", err)
	}

	o := NewWithClient(client, log)
	o.restCfg = restCfg
	o.ingressNamespace = cfg.IngressNamespace
	o.egressAllow = cfg.EgressAllow

	// Best effort, like the metrics client: a cluster this cannot build a
	// dynamic client for is still perfectly usable, it just cannot be asked to
	// reconfigure things installed by an operator.
	if dc, err := dynamic.NewForConfig(restCfg); err == nil {
		o.dynamic = dc
	} else {
		log.Warn("dynamic client unavailable; custom resources cannot be configured",
			slog.String("error", err.Error()))
	}

	// Best effort: a cluster without metrics-server is still perfectly
	// usable, so failing to build this client must not fail startup.
	if mc, err := metricsv.NewForConfig(restCfg); err == nil {
		o.metrics = mc
	} else {
		log.Warn("metrics client unavailable; utilisation will not be shown",
			slog.String("error", err.Error()))
	}

	return o, nil
}

// NewWithClient wraps an existing clientset. This is the constructor tests use
// with client-go's fake clientset.
func NewWithClient(client kubernetes.Interface, log *slog.Logger) *Orchestrator {
	if log == nil {
		log = slog.Default()
	}
	return &Orchestrator{client: client, log: log}
}

// WithMetrics attaches a metrics client, enabling utilisation reporting.
func (o *Orchestrator) WithMetrics(m metricsv.Interface) *Orchestrator {
	o.metrics = m
	return o
}

func restConfig(cfg Config) (*rest.Config, error) {
	if cfg.InCluster {
		c, err := rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("k8s: in-cluster config: %w", err)
		}
		return c, nil
	}

	if cfg.Kubeconfig != "" {
		c, err := clientcmd.BuildConfigFromFlags("", cfg.Kubeconfig)
		if err != nil {
			return nil, fmt.Errorf("k8s: load kubeconfig %q: %w", cfg.Kubeconfig, err)
		}
		return c, nil
	}

	c, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{},
	).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("k8s: load default kubeconfig: %w", err)
	}
	return c, nil
}

// Ping verifies the cluster answers.
//
// The discovery call takes no context, so it is raced against the caller's: a
// health check with a deadline must be able to give up on an API server that
// accepts the connection and then says nothing.
func (o *Orchestrator) Ping(ctx context.Context) error {
	done := make(chan error, 1)
	go func() {
		v, err := o.client.Discovery().ServerVersion()
		if err == nil {
			o.log.Debug("cluster reachable", slog.String("version", v.String()))
		}
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("k8s: unreachable: %w", err)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("k8s: unreachable: %w", ctx.Err())
	}
}

// WithIngressNamespace names where the ingress controller runs, turning on
// namespace network isolation. Empty leaves it off.
//
// A setter as well as a Config field because NewWithClient — every test, and
// any embedder holding its own clientset — never sees a Config.
func (o *Orchestrator) WithIngressNamespace(ns string) *Orchestrator {
	o.ingressNamespace = ns
	return o
}

// WithEgressAllow sets the private addresses apps and builds may reach. A setter
// for the same reason WithIngressNamespace is one.
func (o *Orchestrator) WithEgressAllow(allow []netip.Prefix) *Orchestrator {
	o.egressAllow = allow
	return o
}
