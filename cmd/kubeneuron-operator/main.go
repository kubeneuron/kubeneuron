// SPDX-License-Identifier: Apache-2.0

// Command kubeneuron-operator runs the Kubernetes control plane for
// KubeNeuron. It reconciles CRD configuration into runtime resources and
// delegates storage-heavy dependencies to their dedicated operators.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	stdlog "log"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
	// Blank import registers every cloud provider so the operator can gate a
	// playbook against a provider's declared capabilities at compile time.
	_ "github.com/kubeneuron/kubeneuron/internal/cloud/providers"
	"github.com/kubeneuron/kubeneuron/internal/leaderexport"
	"github.com/kubeneuron/kubeneuron/internal/operator"
	"github.com/kubeneuron/kubeneuron/internal/serverlog"
	"github.com/kubeneuron/kubeneuron/internal/telemetry"
)

var version = "dev"

func main() {
	var (
		metricsAddr           = flag.String("metrics-bind-address", ":8080", "address for Prometheus metrics")
		probeAddr             = flag.String("health-probe-bind-address", ":8081", "address for health probes")
		leaderElect           = flag.Bool("leader-elect", true, "enable Kubernetes Lease leader election")
		leaderNamespace       = flag.String("leader-election-namespace", "", "namespace for the leader-election Lease (default: pod namespace)")
		checkUninstall        = flag.Bool("check-uninstall", false, "check for remaining installations before removing the operator")
		showVersion           = flag.Bool("version", false, "print version and exit")
		allowNodeLevelActions = flag.Bool("allow-node-level-actions", false, "permit installations to opt into alpha node-level actions")
		defaultAdapters       = flag.String("default-agent-adapters", "",
			"JSON list of spec.agent.adapters entries added to every installation, e.g. "+
				`'[{"vendor":"amd","options":{"tool":"amd-smi"}}]'; an installation entry replaces a default for the same vendor`)
		collectorImage = flag.String("otel-collector-image", operator.DefaultCollectorImage,
			"image of a Managed spec.observability.collector; pin by digest, e.g. a mirror of the default")
		metricsStoreImage = flag.String("metrics-store-image", operator.DefaultMetricsStoreImage,
			"image of a Managed spec.observability.store; pin by digest, e.g. a mirror of the default")
		metricsRulesImage = flag.String("metrics-rules-image", operator.DefaultMetricsRulesImage,
			"image of the recording rules evaluator (vmalert) that comes with a Managed store; pin by digest")
		grafanaImage = flag.String("grafana-image", operator.DefaultGrafanaImage,
			"image of a Managed spec.observability.grafana: the official open-source Grafana, unmodified; pin by digest, e.g. a mirror of the default")
		installationNamespaces = flag.String("installation-namespaces", operator.DefaultInstallationNamespaces,
			"comma-separated namespaces the operator manages installations in; its cache and its permissions cover these only, "+
				"and a KubeNeuron whose spec.namespace is not one of them is marked NamespaceNotPermitted and left as it is")
		dcgmExporterNamespaces = flag.String("dcgm-exporter-namespaces", operator.DefaultDCGMExporterNamespaces,
			"comma-separated namespaces a Managed collector's dcgm-exporter is looked for in; empty looks in none")
		// Production logging by default (JSON, info, sampled); development
		// output remains reachable with --zap-devel.
		logOptions = zap.Options{}
	)
	logOptions.BindFlags(flag.CommandLine)
	flag.Parse()
	if *showVersion {
		fmt.Println("kubeneuron-operator", version)
		return
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&logOptions)))
	// The metrics and probe servers are controller-runtime's own and write
	// their errors to Go's standard logger, with the peer's address.
	stdlog.SetFlags(0)
	stdlog.SetOutput(serverlog.Writer{Log: slog.New(logr.ToSlogHandler(ctrl.Log.WithName("http")))})
	scheme := runtime.NewScheme()
	utilruntime.Must(appsv1.AddToScheme(scheme))
	utilruntime.Must(authorizationv1.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(policyv1.AddToScheme(scheme))
	utilruntime.Must(rbacv1.AddToScheme(scheme))
	utilruntime.Must(networkingv1.AddToScheme(scheme))
	utilruntime.Must(kubeneuronv1alpha1.AddToScheme(scheme))

	if *checkUninstall {
		reader, err := client.New(ctrl.GetConfigOrDie(), client.Options{Scheme: scheme})
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			var remaining string
			remaining, err = remainingInstallation(ctx, reader)
			if remaining != "" {
				fmt.Fprintf(os.Stderr, "KubeNeuron installation '%s' still exists. Run install.sh --uninstall first, then repeat helm uninstall. To remove only the operator anyway, repeat with --no-hooks\n", remaining)
				os.Exit(1)
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Could not check remaining KubeNeuron installations:", err)
			os.Exit(1)
		}
		return
	}

	namespaces, err := operator.ParseNamespaces(*installationNamespaces)
	if err == nil && len(namespaces) == 0 {
		err = fmt.Errorf("name at least one namespace")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "parsing -installation-namespaces:", err)
		os.Exit(1)
	}
	dcgmNamespaces, err := operator.ParseNamespaces(*dcgmExporterNamespaces)
	if err != nil {
		fmt.Fprintln(os.Stderr, "parsing -dcgm-exporter-namespaces:", err)
		os.Exit(1)
	}

	// An installation namespace that does not exist, or where the operator
	// may not list a kind it caches, would keep the whole cache from syncing:
	// the cache covers only the others, and an installation in one of them is
	// marked NamespaceNotPermitted. The check is repeated every minute, and
	// the operator stops when its result changes, to be started again.
	ctx := ctrl.SetupSignalHandler()
	config := ctrl.GetConfigOrDie()
	direct, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintln(os.Stderr, "creating client:", err)
		os.Exit(1)
	}
	checkCtx, cancelCheck := context.WithTimeout(ctx, time.Minute)
	access, err := operator.CheckNamespaces(checkCtx, direct, namespaces)
	cancelCheck()
	if err != nil {
		fmt.Fprintln(os.Stderr, "checking the installation namespaces:", err)
		os.Exit(1)
	}
	for _, namespace := range namespaces {
		if reason, unusable := access.Unusable[namespace]; unusable {
			ctrl.Log.WithName("installation-namespaces").Info("the operator does not work in this installation namespace",
				"namespace", namespace, "reason", reason)
		}
	}
	for _, namespace := range slices.Sorted(maps.Keys(access.GrantUnusable)) {
		ctrl.Log.WithName("installation-namespaces").Info("the operator makes no grant for a controller in this namespace",
			"namespace", namespace, "reason", access.GrantUnusable[namespace])
	}

	options := leaderElection(*leaderElect, *leaderNamespace)
	lock := &lateLock{}
	options.LeaderElectionResourceLockInterface = lock
	options.Scheme = scheme
	options.Metrics = metricsserver.Options{BindAddress: *metricsAddr}
	options.HealthProbeBindAddress = *probeAddr
	// The cache holds the operator's own objects in the installation
	// namespaces it may work in, and no Secret.
	options.Cache = operator.CacheOptions(access.CacheNamespaces(namespaces), access.GrantUsable)
	options.Client = client.Options{Cache: &client.CacheOptions{DisableFor: operator.UncachedObjects()}}
	mgr, err := ctrl.NewManager(config, options)
	if err != nil {
		fmt.Fprintln(os.Stderr, "creating manager:", err)
		os.Exit(1)
	}
	var export *leaderexport.Export
	if options.LeaderElection {
		lease, err := newLeaseLock(mgr, options)
		if err == nil {
			export, err = exportWhileLeading(mgr, lock, lease)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "setting up leader election:", err)
			os.Exit(1)
		}
	}

	agentAdapters, err := operator.ParseDefaultAgentAdapters(*defaultAdapters)
	if err != nil {
		fmt.Fprintln(os.Stderr, "parsing -default-agent-adapters:", err)
		os.Exit(1)
	}
	if err := (&operator.KubeNeuronReconciler{
		Client:                mgr.GetClient(),
		APIReader:             mgr.GetAPIReader(),
		Scheme:                mgr.GetScheme(),
		Recorder:              mgr.GetEventRecorderFor("kubeneuron-operator"), //nolint:staticcheck // The event Roles grant core events only; events.k8s.io comes with its own RBAC change.
		AllowNodeLevelActions: *allowNodeLevelActions,
		DefaultAgentAdapters:  agentAdapters,
		CollectorImage:        *collectorImage,
		MetricsStoreImage:     *metricsStoreImage,
		MetricsRulesImage:     *metricsRulesImage,
		GrafanaImage:          *grafanaImage,
		// The chart sets POD_NAMESPACE; the collector admits the operator's
		// own telemetry from that namespace only.
		OperatorNamespace:       os.Getenv("POD_NAMESPACE"),
		OperatorServiceAccount:  os.Getenv("POD_SERVICE_ACCOUNT"),
		InstallationNamespaces:  namespaces,
		UnusableNamespaces:      access.Unusable,
		UnusableGrantNamespaces: access.GrantUnusable,
		DCGMExporterNamespaces:  dcgmNamespaces,
	}).SetupWithManager(mgr); err != nil {
		fmt.Fprintln(os.Stderr, "registering reconciler:", err)
		os.Exit(1)
	}
	if err := (&operator.GPUAutonomyPlanReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		fmt.Fprintln(os.Stderr, "registering GPUAutonomyPlan reconciler:", err)
		os.Exit(1)
	}
	if err := mgr.Add(&operator.NamespaceWatch{
		Client: direct, Namespaces: namespaces, Usable: access.Usable, GrantUsable: access.GrantUsable, Interval: time.Minute,
	}); err != nil {
		fmt.Fprintln(os.Stderr, "adding the installation namespace check:", err)
		os.Exit(1)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		fmt.Fprintln(os.Stderr, "adding health check:", err)
		os.Exit(1)
	}
	// Readiness reflects the informer caches: an operator that has not yet
	// synced must not be routed traffic or counted available in a rollout.
	if err := mgr.AddReadyzCheck("cache-sync", func(req *http.Request) error {
		// Bounded wait: a synced cache answers immediately; an unsynced one
		// must fail the probe quickly, not hang until the kubelet timeout.
		ctx, cancel := context.WithTimeout(req.Context(), 500*time.Millisecond)
		defer cancel()
		if !mgr.GetCache().WaitForCacheSync(ctx) {
			return fmt.Errorf("informer caches are not synced")
		}
		return nil
	}); err != nil {
		fmt.Fprintln(os.Stderr, "adding readiness check:", err)
		os.Exit(1)
	}

	err = start(ctx, mgr, export, telemetry.Options{
		ServiceName: "kubeneuron-operator",
		Version:     version,
		Gatherer:    ctrlmetrics.Registry,
		Registerer:  ctrlmetrics.Registry,
		Log:         slog.New(logr.ToSlogHandler(ctrl.Log.WithName("telemetry"))),
	})
	if errors.Is(err, operator.ErrNamespacesChanged) {
		// Not a failure: the Deployment starts the operator again, with a
		// cache for the namespaces it may work in now.
		fmt.Fprintln(os.Stderr, "stopping:", err)
		os.Exit(0)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "running manager:", err)
		os.Exit(1)
	}
}

// leaderElection is the operator's leader election. A leader that stops
// gives up its Lease, so the next replica takes over at once instead of
// waiting for the Lease to expire. That is safe because the manager stops
// every runnable it started before it gives the Lease up, nothing else
// writes to the API server, and main exits as soon as Start returns.
func leaderElection(enabled bool, namespace string) ctrl.Options {
	leaseDuration, renewDeadline := leaderexport.LeaseDuration, 10*time.Second
	return ctrl.Options{
		LeaseDuration:                 &leaseDuration,
		RenewDeadline:                 &renewDeadline,
		LeaderElection:                enabled,
		LeaderElectionID:              "kubeneuron-operator.kubeneuron.io",
		LeaderElectionNamespace:       namespace,
		LeaderElectionReleaseOnCancel: true,
	}
}

func remainingInstallation(ctx context.Context, reader client.Reader) (string, error) {
	var roots kubeneuronv1alpha1.KubeNeuronList
	err := reader.List(ctx, &roots, client.Limit(1))
	if meta.IsNoMatchError(err) {
		return "", nil
	}
	if err != nil || len(roots.Items) == 0 {
		return "", err
	}
	return roots.Items[0].Name, nil
}
