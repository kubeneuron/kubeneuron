// SPDX-License-Identifier: Apache-2.0

// Command kubeneuron-controller is the KubeNeuron control plane: it ingests
// alerts and agent events, drives the incident state machine, and executes
// remediation playbooks through the safety gates.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/kubeneuron/kubeneuron/internal/actuator"
	"github.com/kubeneuron/kubeneuron/internal/actuator/agentrpc"
	"github.com/kubeneuron/kubeneuron/internal/agentauth"
	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/leaderexport"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/notify/pagerduty"
	"github.com/kubeneuron/kubeneuron/internal/notify/slack"
	"github.com/kubeneuron/kubeneuron/internal/notify/webhook"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
	"github.com/kubeneuron/kubeneuron/internal/playbook"
	"github.com/kubeneuron/kubeneuron/internal/safety"
	"github.com/kubeneuron/kubeneuron/internal/serverlog"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/storegen"
	"github.com/kubeneuron/kubeneuron/internal/storeschema"
	"github.com/kubeneuron/kubeneuron/internal/telemetry"
	"github.com/kubeneuron/kubeneuron/pkg/types"
	"github.com/kubeneuron/kubeneuron/web"
)

const developmentVersion = "dev"

var version = developmentVersion

type agentServerConfig struct {
	TrainingListenAddr string
	ListenAddr         string
	TLSCertFile        string
	TLSKeyFile         string
	ClientCAFile       string
	TokenAudience      string
	Namespace          string
	ServiceAccount     string
	DaemonSet          string
	InstallationName   string
	InstallationUID    string
}

const (
	serverReadTimeout  = 15 * time.Second
	serverWriteTimeout = 30 * time.Second
	serverIdleTimeout  = 60 * time.Second
	serverMaxHeaders   = 1 << 20
	// backupStopTimeout is how long the controller waits at exit for a
	// backup to end. An interrupted snapshot ends at once; a download stuck
	// on its client leaves nothing behind.
	backupStopTimeout = 5 * time.Second
)

func main() {
	if version == "" {
		version = developmentVersion
	}
	var (
		listenAddr             = flag.String("listen", ":8080", "webhook, health, and public API listen address")
		publicTLSCert          = flag.String("public-tls-cert", "", "serving certificate for the public listener; empty serves plain HTTP")
		publicTLSKey           = flag.String("public-tls-key", "", "serving private key for the public listener")
		trainingListen         = flag.String("training-report-listen", "", "HTTPS training report listen address; empty disables the endpoint")
		agentListen            = flag.String("agent-listen", ":8443", "mTLS agent API listen address")
		apiListen              = flag.String("api-listen", os.Getenv("KUBENEURON_API_LISTEN"), "second listen address of the public API, the one the controller Service targets; in pair mode the standby carries it to the leader. Empty disables it (default: KUBENEURON_API_LISTEN)")
		pairListen             = flag.String("pair-listen", os.Getenv("KUBENEURON_PAIR_LISTEN"), "pair port listen address (PostgreSQL, with -leader-elect): the standby accepts the API, agent and training ports and carries them to the leader here. Empty disables pair mode (default: KUBENEURON_PAIR_LISTEN)")
		pairTokenFile          = flag.String("pair-token-file", os.Getenv("KUBENEURON_PAIR_TOKEN_FILE"), "projected ServiceAccount token (audience kubeneuron-controller-pair) the standby presents to the leader (default: KUBENEURON_PAIR_TOKEN_FILE)")
		pairServerCAFile       = flag.String("pair-server-ca-file", os.Getenv("KUBENEURON_PAIR_SERVER_CA_FILE"), "CA bundle verifying the leader's serving certificate on the pair port (default: KUBENEURON_PAIR_SERVER_CA_FILE)")
		agentTLSCert           = flag.String("agent-tls-cert", "", "controller serving certificate for the agent API")
		agentTLSKey            = flag.String("agent-tls-key", "", "controller serving private key for the agent API")
		agentClientCA          = flag.String("agent-client-ca", "", "CA bundle used to verify agent client certificates")
		agentAudience          = flag.String("agent-token-audience", "kubeneuron-controller", "required projected ServiceAccount token audience")
		agentNamespace         = flag.String("agent-token-namespace", "", "namespace containing the managed agent Pods")
		agentServiceAccount    = flag.String("agent-token-service-account", "", "ServiceAccount required for managed agent Pods")
		agentDaemonSet         = flag.String("agent-daemonset", "", "comma-separated DaemonSet names allowed to own authenticated agent Pods")
		installationName       = flag.String("installation-name", "", "KubeNeuron installation name used for workload identity")
		installationUID        = flag.String("installation-uid", "", "KubeNeuron installation UID used for certificate identity")
		slackWebhookFile       = flag.String("slack-webhook-file", "", "file with a Slack incoming-webhook URL; empty disables Slack notifications")
		notifyWebhookURLFile   = flag.String("notify-webhook-url-file", "", "file with a generic notification webhook URL; empty disables the generic webhook")
		notifyWebhookTokenFile = flag.String("notify-webhook-token-file", "", "file with the bearer token for the generic notification webhook; a missing file sends no token")
		pagerdutyKeyFile       = flag.String("pagerduty-routing-key-file", "", "file with a PagerDuty Events v2 routing key; empty disables PagerDuty")
		startPaused            = flag.Bool("start-paused", false, "start with automated remediation paused; resume via the operator API")
		apiTokenFile           = flag.String("api-token-file", "", "file with the operator API bearer token; empty disables the operator API")
		authUsersDir           = flag.String("auth-users-dir", "", "directory of bcrypt user files (filename=username, content=bcrypt hash) enabling password sign-in; empty disables it")
		oidcIssuer             = flag.String("oidc-issuer", "", "OIDC issuer URL enabling single sign-on; empty disables it")
		oidcClientID           = flag.String("oidc-client-id", "", "OIDC client ID")
		oidcClientSecretF      = flag.String("oidc-client-secret-file", "", "file with the OIDC client secret (never pass secrets via argv)")
		oidcRedirectURL        = flag.String("oidc-redirect-url", "", "externally reachable OIDC callback URL (https://<panel>/api/v1/auth/oidc/callback)")
		oidcAllowedDomains     = flag.String("oidc-allowed-email-domains", "", "comma-separated email domains allowed to sign in via OIDC; empty allows any authenticated principal")
		apiAuthnKubernetes     = flag.Bool("api-authn-kubernetes", false, "additionally accept per-caller Kubernetes credentials on the operator API (TokenReview identity + RBAC on the KubeNeuron object); the static token stays as break-glass")
		webhookTokenFile       = flag.String("webhook-token-file", "", "file with the Alertmanager webhook bearer token; required unless -allow-insecure-webhook is explicitly set")
		allowInsecureWebhook   = flag.Bool("allow-insecure-webhook", false, "allow an unauthenticated Alertmanager webhook (development only; never use in production)")
		configPath             = flag.String("config", "configs/policies.yaml", "policies/safety config file")
		windowsPath            = flag.String("windows", "", "maintenance windows YAML (missing file means no windows)")
		mappingsPath           = flag.String("signal-mappings", "", "signal-override YAML (missing file means built-in catalog only)")
		nodeConfigsPath        = flag.String("node-configs", "", "per-node configuration YAML (missing file means no per-node overrides)")
		playbooksDir           = flag.String("playbooks", "configs/playbooks", "playbooks directory")
		storeKind              = flag.String("store", "sqlite", "workflow store backend: sqlite | postgres")
		postgresDSNFile        = flag.String("postgres-dsn-file", "", "file containing the PostgreSQL DSN (never pass a DSN via argv)")
		dbPath                 = flag.String("db", "kubeneuron.db", "SQLite database path")
		storeRetention         = flag.Duration("store-retention", store.DefaultEventRetention, "retention for archived events, acknowledged outbox entries, and completed queue actions; 0 keeps them forever; a shorter value than the history floor (24h, or the longest nodeCooldown of an automatic policy) is raised to it")
		auditRetention         = flag.Duration("store-audit-retention", store.DefaultIncidentRetention, "opt-in retention for terminal incidents with their audit/approval history; 0 (default) keeps the audit trail forever; a shorter value than the history floor (24h, or the longest nodeCooldown of an automatic policy) is raised to it")
		leaderElect            = flag.Bool("leader-elect", false, "enable Lease-based leader election; standbys stay unready so Services route to the single leader")
		leaderElectionNS       = flag.String("leader-election-namespace", os.Getenv("POD_NAMESPACE"), "namespace for the leader-election Lease (default: POD_NAMESPACE)")
		leaderElectionName     = flag.String("leader-election-name", "", "Lease name (default: <installation-name>-controller)")
		platformName           = flag.String("platform", "kubernetes", "platform: kubernetes")
		cloudProvider          = flag.String("cloud-provider", "", "cloud provider for node recycle/replace: empty (disabled) | aws | azure | gcp. AWS needs an IRSA role with the actions listed in the AWS guide's permissions table.")
		cloudRegion            = flag.String("cloud-region", os.Getenv("AWS_REGION"), "cloud region (read for AWS only; default: AWS_REGION)")
		kubeconfig             = flag.String("kubeconfig", "", "kubeconfig path (out-of-cluster)")
		showVersion            = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println("kubeneuron-controller", version)
		return
	}

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	agentServer := agentServerConfig{
		ListenAddr:         *agentListen,
		TrainingListenAddr: *trainingListen,
		TLSCertFile:        *agentTLSCert,
		TLSKeyFile:         *agentTLSKey,
		ClientCAFile:       *agentClientCA,
		TokenAudience:      *agentAudience,
		Namespace:          *agentNamespace,
		ServiceAccount:     *agentServiceAccount,
		DaemonSet:          *agentDaemonSet,
		InstallationName:   *installationName,
		InstallationUID:    *installationUID,
	}
	if err := run(log, *listenAddr, agentServer, runtimeConfigPaths{
		policies:    *configPath,
		windows:     *windowsPath,
		mappings:    *mappingsPath,
		nodeConfigs: *nodeConfigsPath,
		playbooks:   *playbooksDir,
	}, *dbPath, *platformName, *kubeconfig, *apiTokenFile, *apiAuthnKubernetes, humanAuth{
		usersDir:           *authUsersDir,
		oidcIssuer:         *oidcIssuer,
		oidcClientID:       *oidcClientID,
		oidcClientSecretF:  *oidcClientSecretF,
		oidcRedirectURL:    *oidcRedirectURL,
		oidcAllowedDomains: *oidcAllowedDomains,
	}, *webhookTokenFile, *allowInsecureWebhook, notifyFiles{
		slackWebhook:        *slackWebhookFile,
		webhookURL:          *notifyWebhookURLFile,
		webhookToken:        *notifyWebhookTokenFile,
		pagerdutyRoutingKey: *pagerdutyKeyFile,
	}, *startPaused, *storeRetention, *auditRetention, *publicTLSCert, *publicTLSKey, *storeKind, *postgresDSNFile, electionConfig{
		enabled:   *leaderElect,
		namespace: *leaderElectionNS,
		name:      *leaderElectionName,
		pair: pairConfig{
			listenAddr:   *pairListen,
			tokenFile:    *pairTokenFile,
			serverCAFile: *pairServerCAFile,
		},
		apiListen: *apiListen,
	}, *cloudProvider, *cloudRegion); err != nil {
		// The store being usable again was logged when it was found.
		if !errors.Is(err, errStoreUsableAgain) {
			log.Error("fatal", "err", err)
		}
		os.Exit(1)
	}
}

// runtimeConfigPaths groups the file-based runtime configuration inputs.
type runtimeConfigPaths struct {
	policies    string
	windows     string
	mappings    string
	nodeConfigs string
	playbooks   string
}

// runtimeStore is the store surface the controller needs; both the SQLite
// and PostgreSQL backends satisfy it via the shared sqlcore engine.
type runtimeStore interface {
	NormalizeTimestamps(context.Context) (int64, error)
	store.Store
	store.EventOutbox
	store.AcceleratorReportStore
	SaveSafetyState(ctx context.Context, kind string, payload []byte) error
	LoadSafetyState(ctx context.Context, kind string) ([]byte, error)
	CreateSafetyState(ctx context.Context, kind string, payload []byte) ([]byte, error)
	ReplaceSafetyState(ctx context.Context, kind string, old, payload []byte) (bool, error)
	Prune(ctx context.Context, dataRetention, auditRetention time.Duration) (sqlcore.PruneStats, error)
	CountPendingActions(ctx context.Context) (int, error)
	CountIncidentsByState(ctx context.Context) (map[types.IncidentState]int, error)
	AppliedFullSchema() bool
}

// humanAuth groups the browser sign-in configuration (password users
// directory and the optional OIDC provider).
type humanAuth struct {
	usersDir           string
	oidcIssuer         string
	oidcClientID       string
	oidcClientSecretF  string
	oidcRedirectURL    string
	oidcAllowedDomains string
}

// notifyFiles groups the file-based notification credentials. Every value
// is a path to a mounted Secret, never the credential itself.
type notifyFiles struct {
	slackWebhook        string
	webhookURL          string
	webhookToken        string
	pagerdutyRoutingKey string
}

// electionConfig carries the optional leader-election settings.
type electionConfig struct {
	enabled   bool
	namespace string
	name      string
	pair      pairConfig
	// apiListen is the public API's second address; see -api-listen.
	apiListen string
}

func run(log *slog.Logger, listenAddr string, agentServer agentServerConfig, paths runtimeConfigPaths, dbPath, platformName, kubeconfig, apiTokenFile string, apiAuthnKubernetes bool, auth humanAuth, webhookTokenFile string, allowInsecureWebhook bool, notifyCfg notifyFiles, startPaused bool, storeRetention, auditRetention time.Duration, publicTLSCert, publicTLSKey, storeKind, postgresDSNFile string, election electionConfig, cloudProvider, cloudRegion string) error {
	if (publicTLSCert == "") != (publicTLSKey == "") {
		return fmt.Errorf("public TLS requires both -public-tls-cert and -public-tls-key")
	}
	if platformName != "kubernetes" {
		if platformName == "baremetal" {
			return fmt.Errorf("-platform baremetal is not supported by this controller build: the authenticated agent API requires Kubernetes workload identity")
		}
		return fmt.Errorf("unsupported platform %q: this controller build supports kubernetes only", platformName)
	}
	cfg, err := config.Load(paths.policies)
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	books, err := playbook.LoadRuntimeDir(paths.playbooks, cfg.Safety.NodeLevelActions)
	if err != nil {
		return fmt.Errorf("loading playbooks: %w", err)
	}
	policies := make([]playbook.Policy, 0, len(cfg.Policies))
	for _, p := range cfg.Policies {
		policies = append(policies, playbook.Policy{Class: p.Match.Class, Vendor: p.Match.Vendor, Playbook: p.Playbook, Params: p.Params, Name: p.Name, Mode: p.Mode, Automatic: p.Automatic, ReplacementStrategy: p.Replacement.Strategy, SuccessorZone: p.Replacement.SuccessorZone, SuccessorTimeout: p.Replacement.SuccessorTimeout, RecycleEnabled: p.Recycle.Enabled, InterruptionLead: p.Interruption.Lead})
	}
	engine, err := playbook.NewEngine(books, policies)
	if err != nil {
		return fmt.Errorf("building playbook engine: %w", err)
	}

	// The public listener answers before the store opens; see startingHandler.
	starting := newStartingHandler(storeMigrationInProgress)
	publicServer, publicDone, err := listenPublic(listenAddr, publicTLSCert, publicTLSKey, starting, log)
	if err != nil {
		return err
	}

	opening := time.Now()
	log.Info("opening the workflow store", "store", storeKind)
	var st runtimeStore
	var sqliteBackup *sqlite.Store
	switch storeKind {
	case "sqlite":
		s, err := sqlite.Open(dbPath)
		if err != nil {
			// The kubelet restarts the controller, and kubectl describe pod
			// and the Ready condition of the KubeNeuron object say why it
			// ended: a migration refused for want of space, or one that
			// failed, as when the volume filled up during it.
			why, failure := storeOpenFailure(err)
			recordTermination(terminationLog, why)
			return failure
		}
		st, sqliteBackup = s, s
	case "postgres":
		if postgresDSNFile == "" {
			return fmt.Errorf("-postgres-dsn-file is required for the postgres store")
		}
		dsn, err := readTokenFile(postgresDSNFile)
		if err != nil {
			return fmt.Errorf("postgres DSN: %w", err)
		}
		s, err := postgres.Open(context.Background(), dsn)
		if err != nil {
			return fmt.Errorf("opening postgres store: %w", err)
		}
		st = s
	default:
		return fmt.Errorf("unsupported store %q: use sqlite or postgres", storeKind)
	}
	defer func() { _ = st.Close() }()
	log.Info("workflow store open", "store", storeKind, "took", time.Since(opening).Round(time.Millisecond).String())
	logFullSchema(log, st)
	starting.starting(controllerStarting)

	var plat platform.Platform
	var kubePlatform *kubernetes.Platform
	switch platformName {
	case "kubernetes":
		kubePlatform, err = kubernetes.New(kubeconfig)
		if err != nil {
			return fmt.Errorf("kubernetes platform: %w", err)
		}
		plat = kubePlatform
		if cloudProvider != "" {
			recycler, err := newInstanceRecycler(context.Background(), cloudProvider, cloudRegion, kubePlatform.Client())
			if err != nil {
				return fmt.Errorf("cloud provider %q: %w", cloudProvider, err)
			}
			kubePlatform.SetInstanceRecycler(recycler)
			log.Info("cloud node recycling enabled", "provider", cloudProvider)
		}
	default:
		return fmt.Errorf("unsupported platform %q: this controller build supports kubernetes only", platformName)
	}

	gate := safety.NewGate(safety.Limits{
		MaxConcurrentRemediations: cfg.Safety.MaxConcurrentRemediations,
		MaxConcurrentReboots:      cfg.Safety.MaxConcurrentReboots,
		DryRun:                    cfg.Safety.DryRun,
	})
	flap := safety.NewFlapDetector(cfg.Safety.Flap.Count, cfg.Safety.Flap.Window.Std())
	// Under leader election this restores nothing: a standby writes none of
	// the shared state, and the replica that takes the Lease restores it.
	lease := newLeaseHold(election.enabled)
	// The gate, the flap detector and the store generation write through
	// writes, which the leader stops once it finds the store unusable.
	writes := &safetyWrites{runtimeStore: st}
	if err := restoreSafetyState(context.Background(), lease, gate, flap, writes, startPaused, log); err != nil {
		return err
	}

	// Wrapped unconditionally, deciding per call. Wrapping only when the gate
	// happened to say dry-run at startup froze the answer for the life of the
	// process, and configuration reloads in place — so enabling a running
	// installation left every agent step permanently simulated while the
	// controller-side platform steps went live. The wrapper is also the
	// janitor's only dry-run guard (restoreAcceleratorHost calls the actuator
	// outside executeStep), so it must stay in the chain either way.
	var act actuator.Actuator = &actuator.Chain{Actuators: []actuator.Actuator{agentrpc.New(st, 0)}}
	act = &actuator.DryRun{Inner: act, When: gate.DryRun}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if kubePlatform != nil {
		// Node inventory sits on the destructive-admission path; serve it from
		// a watch-maintained cache instead of a per-check apiserver List.
		kubePlatform.StartNodeCache(ctx)
	}

	// leading is true when this replica serves as the leader: readiness, the
	// routes fenced to the leader and the walk. Always without leader
	// election; with it, once the state restored on taking the Lease is in
	// place, until the Lease is lost.
	var leading atomic.Bool
	if !election.enabled {
		normalizeTimestamps(ctx, st, log)
	}
	leading.Store(!election.enabled)

	notifier := notify.Multi{&notify.Log{Logger: log}}
	// Each external channel gets its own async worker with retry/backoff and
	// dead-lettering: one channel's outage never stalls another, and neither
	// can ever stall ingestion or the reconcile walk. What the channels lose
	// is counted for kubeneuronctl status and the panel.
	drops := notify.NewDrops()
	addAsync := func(channel string, n notify.Notifier) {
		async := notify.NewAsync(n, log)
		async.Channel = channel
		async.Drops = drops
		async.Start(ctx)
		notifier = append(notifier, async)
	}
	if notifyCfg.slackWebhook != "" {
		webhookURL, err := readTokenFile(notifyCfg.slackWebhook)
		if err != nil {
			return fmt.Errorf("slack webhook: %w", err)
		}
		n := slack.New(webhookURL)
		n.WebhookURLSource = newCachedNotifyFile(notifyCfg.slackWebhook, webhookURL, "slack", "webhook-url", false, log).get
		addAsync("slack", n)
	}
	if notifyCfg.webhookURL != "" {
		n, err := newWebhookNotifier(notifyCfg.webhookURL, notifyCfg.webhookToken, log)
		if err != nil {
			return err
		}
		addAsync("webhook", n)
	}
	if notifyCfg.pagerdutyRoutingKey != "" {
		key, err := readTokenFile(notifyCfg.pagerdutyRoutingKey)
		if err != nil {
			return fmt.Errorf("pagerduty routing key: %w", err)
		}
		n := pagerduty.New(key)
		n.RoutingKeySource = newCachedNotifyFile(notifyCfg.pagerdutyRoutingKey, key, "pagerduty", "routing-key", false, log).get
		addAsync("pagerduty", n)
	}
	ctrl := controller.New(st, st, engine, gate, flap, plat, act, notifier, log)
	ctrl.ConfigureLease(lease.holds)
	ctrl.ConfigureStoreRetention(storeRetention, auditRetention)

	// Hourly retention pass: the store must not grow without bound. Audit
	// history is only pruned when the operator opted in via
	// -store-audit-retention. A window shorter than the controller's history
	// floor is raised to it.
	if storeRetention > 0 || auditRetention > 0 {
		pass := &retentionPass{retention: ctrl.StoreRetention, prune: st.Prune, record: ctrl.RecordRetentionPass, log: log}
		go func() {
			tick := time.NewTicker(time.Hour)
			defer tick.Stop()
			runRetention(ctx, ctrl.FirstJanitorPass(), ctrl.JanitorGaps, tick.C, leading.Load, pass.run, log)
		}()
	}

	if kubePlatform != nil && agentServer.InstallationUID != "" {
		ctrl.ConfigureInventoryDiagnostics(kubePlatform.Client(), agentServer.Namespace, agentServer.InstallationName, agentServer.InstallationUID)
		ctrl.ConfigureAgentStartRefusals(kubePlatform.Client(), agentServer.Namespace, agentServer.InstallationUID, splitNonEmpty(agentServer.DaemonSet, ","))
		ctrl.ConfigureNodeAgentPods(kubePlatform.Client(), agentServer.Namespace, agentServer.InstallationUID, splitNonEmpty(agentServer.DaemonSet, ","))
		ctrl.ConfigureAgentDataMarks(kubePlatform.Client(), agentServer.Namespace, agentServer.InstallationUID, splitNonEmpty(agentServer.DaemonSet, ","))
		ctrl.ConfigureFirstAlertRecord(kubePlatform.Client().CoreV1().ConfigMaps(agentServer.Namespace), agentServer.InstallationName, agentServer.InstallationUID)
		kubePlatform.ConfigureInstallation(agentServer.InstallationUID)
		ctrl.ConfigurePublishedConfig(kubePlatform.Client().CoreV1().ConfigMaps(agentServer.Namespace), agentServer.InstallationName)
	}
	api := httpapi.New(ctrl)
	api.SetControllerVersion(version)
	api.SetNotificationDrops(drops.Summary)
	// Install the leader fence before either listener starts.  A standby may be
	// addressed directly even though it is unready, so readiness alone cannot
	// protect the short startup interval before leader election begins.
	api.SetReadyCheck(leading.Load)
	// Install the full runtime configuration in place, and keep it current by
	// watching the mounted files rather than by rolling the Deployment — see
	// applyRuntimeConfig for why a rollout cannot work under leader election.
	if err := applyRuntimeConfigWithNodePauses(ctx, ctrl, api, paths, log, !election.enabled); err != nil {
		return err
	}
	go watchRuntimeConfig(ctx, ctrl, api, paths, log, !election.enabled, leading.Load)
	metrics.RegisterLeading(leading.Load)
	api.SetMetricsHandler(metrics.Handler())
	var export *leaderexport.Export
	var exportGate *telemetry.Gate
	collectBase := ctx
	term := newTermFailure(stop)
	if election.enabled {
		export = leaderexport.New(ctx, leading.Load)
		exportGate = export.Gate
		// The last export of a leader runs after ctx has ended, and reads the
		// store for the values that come from it.
		collectBase = context.WithoutCancel(ctx)
	}
	stopTelemetry := telemetry.Start(ctx, telemetry.Options{
		ServiceName: "kubeneuron-controller",
		Version:     version,
		Gatherer:    prometheus.DefaultGatherer,
		Registerer:  prometheus.DefaultRegisterer,
		Gate:        exportGate,
		Log:         log,
	})
	defer func() { _ = stopTelemetry(context.Background()) }()
	// When the public listener serves plain HTTP it is expected to sit behind a
	// TLS-terminating load balancer, so honor X-Forwarded-Proto to mark panel
	// cookies Secure. When it terminates TLS itself, r.TLS already answers that.
	api.TrustProxyHeaders(publicTLSCert == "")
	if sqliteBackup != nil && dbPath != ":memory:" {
		// The snapshot endpoint is SQLite-only; PostgreSQL backups use
		// pg_dump/PITR (see operations). A backup in progress ends with ctx,
		// and the store stays open until it has removed its temporary copy.
		api.SetBackupStore(ctx, sqliteBackup, filepath.Dir(dbPath))
		defer func() {
			stop()
			if !api.WaitBackup(backupStopTimeout) {
				log.Warn("a backup download was still in progress at exit")
			}
		}()
	}
	// The store generation and its copy on the controller's Lease tell a
	// store older than the one this controller last used.
	var generation *storegen.Tracker
	// The leader marks a workflow store that lost its schema on the same
	// Lease, for the operator's status.
	var schemaLease *schemaMark
	if kubePlatform != nil && agentServer.InstallationName != "" {
		leaseNamespace, leaseName := election.namespace, election.name
		if leaseNamespace == "" {
			leaseNamespace = agentServer.Namespace
		}
		if leaseName == "" {
			leaseName = agentServer.InstallationName + "-controller"
		}
		if leaseNamespace != "" {
			var owner *metav1.OwnerReference
			if agentServer.InstallationUID != "" {
				// The Lease goes with the installation, so a new installation
				// with a clean store under the same name finds no copy.
				owner = &metav1.OwnerReference{
					APIVersion: "kubeneuron.io/v1alpha1", Kind: "KubeNeuron",
					Name: agentServer.InstallationName, UID: k8stypes.UID(agentServer.InstallationUID),
				}
			}
			generation = storegen.New(writes, kubePlatform.Client().CoordinationV1().Leases(leaseNamespace), leaseName, owner)
			schemaLease = &schemaMark{leases: kubePlatform.Client().CoordinationV1().Leases(leaseNamespace), name: leaseName, pod: electionIdentity()}
			// A snapshot keeps the generation it was taken at; the live store
			// moves past it, so restoring the snapshot is recognised.
			api.SetBackupTaken(func(ctx context.Context) {
				if err := generation.Advance(ctx); err != nil {
					log.Warn("Raising the workflow store generation after a backup failed", "err", err)
				}
			})
		}
	}
	if dist, err := web.Dist(); err == nil {
		api.SetUI(http.FS(dist))
	} else {
		log.Warn("embedded web panel unavailable", "err", err)
	}
	// Store-derived gauges are collected by the LEADER only, under a deadline.
	//
	// Leader-only because the value describes the fleet, not this process: two
	// replicas reading the same rows publish the same number twice, so
	// `sum(kubeneuron_degraded_gpus)` reports double the degraded capacity on a
	// PostgreSQL HA pair. A standby publishing no series is the shape every
	// natural query already assumes. A standby also has nothing useful to say —
	// it is not walking incidents.
	//
	// Under a deadline because this runs on the SCRAPE path: DegradedGPUs
	// issues two ListIncidents plus a node lookup per node-scoped incident, and
	// with context.Background() a slow store held the scrape open with no
	// bound. Prometheus gives up on its own timeout and records the target as
	// down, which reads as "the controller is gone" rather than "the store is
	// slow" — and it does so for every metric on the endpoint, not just this
	// one.
	const scrapeCollectBudget = 5 * time.Second
	metrics.RegisterDegradedGPUs(func() map[metrics.DegradedKey]int {
		if !leading.Load() {
			return nil
		}
		collectCtx, cancel := context.WithTimeout(collectBase, scrapeCollectBudget)
		defer cancel()
		degraded, err := ctrl.DegradedGPUs(collectCtx)
		if err != nil {
			log.Warn("degraded-GPU metric collection failed", "err", err)
			return nil
		}
		return degraded
	})
	// Same shape, same two reasons: fleet-wide counts read from the shared
	// store, so a standby would double them, and both queries ran unbounded on
	// the scrape path.
	metrics.RegisterIncidentStates(func() map[types.IncidentState]int {
		if !leading.Load() {
			// Zero, not the last value this process happened to see: a plain
			// gauge keeps whatever was last written, so a replica that loses
			// leadership would otherwise publish a frozen queue depth. The
			// state gauge needs no equivalent — a nil map makes its collector
			// emit nothing at all.
			metrics.ActionsPending.Set(0)
			return nil
		}
		collectCtx, cancel := context.WithTimeout(collectBase, scrapeCollectBudget)
		defer cancel()
		counts, err := st.CountIncidentsByState(collectCtx)
		if err != nil {
			log.Warn("incident state metric collection failed", "err", err)
			return nil
		}
		if pending, err := st.CountPendingActions(collectCtx); err == nil {
			metrics.ActionsPending.Set(float64(pending))
		}
		return counts
	})
	if apiTokenFile != "" {
		token, err := readTokenFile(apiTokenFile)
		if err != nil {
			return fmt.Errorf("operator API token: %w", err)
		}
		// The recovery report reaches the API through an optional interface,
		// so a signature drift would degrade to a permanent 503 instead of a
		// build failure. Assert the wiring here, where both packages are in
		// scope. The store retention, the provider holds and the pause reason do too.
		var _ httpapi.RecoveryReportBackend = ctrl
		var _ httpapi.StoreRetentionReporter = ctrl
		var _ httpapi.ProviderHoldBackend = ctrl
		var _ httpapi.PauseReasonRecorder = ctrl
		api.EnableOperatorAPI(ctrl, token)
		api.SetOperatorTokenProvider(newCachedTokenFile(apiTokenFile, token, log).get)
		if auth.usersDir != "" {
			api.SetBasicUsersDir(auth.usersDir)
			log.Info("password sign-in enabled", "users_dir", auth.usersDir)
		}
		if auth.oidcIssuer != "" {
			if auth.oidcClientID == "" || auth.oidcClientSecretF == "" || auth.oidcRedirectURL == "" {
				return fmt.Errorf("-oidc-issuer requires -oidc-client-id, -oidc-client-secret-file, and -oidc-redirect-url")
			}
			clientSecret, err := readTokenFile(auth.oidcClientSecretF)
			if err != nil {
				return fmt.Errorf("oidc client secret: %w", err)
			}
			var domains []string
			for _, d := range strings.Split(auth.oidcAllowedDomains, ",") {
				if d = strings.TrimSpace(d); d != "" {
					domains = append(domains, d)
				}
			}
			if err := api.EnableOIDC(ctx, httpapi.OIDCConfig{
				IssuerURL: auth.oidcIssuer, ClientID: auth.oidcClientID,
				ClientSecret: clientSecret, RedirectURL: auth.oidcRedirectURL,
				AllowedEmailDomains: domains,
			}); err != nil {
				return err
			}
			log.Info("OIDC single sign-on enabled", "issuer", auth.oidcIssuer)
		}
		if apiAuthnKubernetes {
			if kubePlatform == nil {
				return fmt.Errorf("-api-authn-kubernetes requires the kubernetes platform")
			}
			if agentServer.InstallationName == "" {
				return fmt.Errorf("-api-authn-kubernetes requires -installation-name")
			}
			operatorAuth, err := agentauth.NewOperator(kubePlatform.Client(), agentServer.InstallationName)
			if err != nil {
				return fmt.Errorf("configure operator identity: %w", err)
			}
			api.SetOperatorAuthenticator(operatorAuth)
			log.Info("operator API accepts Kubernetes credentials",
				"authorization", "get/update kubeneurons/"+agentServer.InstallationName)
		}
	} else {
		log.Warn("operator API disabled: no -api-token-file configured")
		if auth.usersDir != "" || auth.oidcIssuer != "" {
			log.Warn("sign-in not active: spec.auth configures sign-in, and sign-in needs the operator API, which spec.notifications.operatorAPIToken enables")
		}
	}
	if err := configureAlertmanagerWebhook(api, webhookTokenFile, allowInsecureWebhook, log); err != nil {
		return err
	}

	if kubePlatform == nil {
		return fmt.Errorf("authenticated agent API currently requires the kubernetes platform")
	}
	authenticator, err := agentauth.New(kubePlatform.AgentAuthClient(), agentauth.Config{
		Audience:         agentServer.TokenAudience,
		Namespace:        agentServer.Namespace,
		ServiceAccount:   agentServer.ServiceAccount,
		AgentDaemonSets:  splitNonEmpty(agentServer.DaemonSet, ","),
		InstallationName: agentServer.InstallationName,
		InstallationUID:  agentServer.InstallationUID,
	})
	if err != nil {
		return fmt.Errorf("configure agent identity: %w", err)
	}
	authenticator.StartObjectCaches(ctx, kubePlatform.NodeLister, log)
	agentTLSConfig, err := loadAgentTLSConfig(agentServer.ClientCAFile)
	if err != nil {
		return err
	}
	if agentServer.TLSCertFile == "" || agentServer.TLSKeyFile == "" {
		return fmt.Errorf("agent TLS certificate and key files are required")
	}
	if serverCertPEM, err := os.ReadFile(agentServer.TLSCertFile); err == nil {
		metrics.RecordCertBundleExpiry("controller-server-leaf", serverCertPEM)
	}
	if listenAddr == agentServer.ListenAddr {
		return fmt.Errorf("public and agent listen addresses must differ")
	}

	if publicTLSCert != "" {
		if certPEM, err := os.ReadFile(publicTLSCert); err == nil {
			metrics.RecordCertBundleExpiry("public-server-leaf", certPEM)
		}
	}
	secureAgentServer := &http.Server{
		ErrorLog:          serverlog.New(log),
		Addr:              agentServer.ListenAddr,
		Handler:           api.AgentRoutes(authenticator),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       serverReadTimeout,
		WriteTimeout:      serverWriteTimeout,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    serverMaxHeaders,
		TLSConfig:         agentTLSConfig,
	}
	var trainingServer *http.Server
	if addr := agentServer.TrainingListenAddr; addr != "" {
		if addr == listenAddr || addr == agentServer.ListenAddr || agentServer.InstallationUID == "" {
			return fmt.Errorf("training reports require a separate listen address and an installation UID")
		}
		receiver := &checkpoint.TrainingReceiver{
			Authenticate: func(r *http.Request) (*corev1.Pod, error) {
				return agentauth.TrainingReportPod(r, kubePlatform.Client(), agentServer.InstallationUID)
			},
			Monitored: ctrl.TrainingNodeMonitored,
			Owner:     kubePlatform.TrainingReportOwner,
			Record:    ctrl.RecordTrainingReport,
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/training/reports", func(w http.ResponseWriter, r *http.Request) {
			if !leading.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			receiver.ServeHTTP(w, r)
		})
		trainingServer = &http.Server{ErrorLog: serverlog.New(log), Addr: addr, Handler: mux, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13}, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: serverReadTimeout, WriteTimeout: serverWriteTimeout, IdleTimeout: serverIdleTimeout, MaxHeaderBytes: serverMaxHeaders}
	}
	var pairing *pairPorts
	var leader *leaderAddress
	if election.pair.enabled() {
		pairing, leader, err = setupPairMode(log, election, agentServer, kubePlatform, authenticator, leading.Load)
		if err != nil {
			return err
		}
		// A ready standby must reach both PostgreSQL and the leader: the
		// Service sends it connections it can only carry to the leader.
		health := pairing.health(log)
		go health.run(ctx)
		if pinger, ok := st.(interface{ Ping(context.Context) error }); ok {
			var storeFailing atomic.Bool
			var schema *standbySchemaCheck
			if checker, ok := st.(store.SchemaChecker); ok {
				schema = &standbySchemaCheck{checker: checker, log: log}
			}
			api.SetStandbyReadyCheck(func(ctx context.Context) error {
				if err := pinger.Ping(ctx); err != nil {
					if !storeFailing.Swap(true) {
						log.Warn(fmt.Sprintf("this standby is not ready: it cannot reach PostgreSQL (%v). Check the PostgreSQL server and the DSN Secret named in spec.workflowStore.secretRef", err))
					}
					return err
				}
				if storeFailing.Swap(false) {
					log.Info("this standby reaches PostgreSQL again")
				}
				if schema != nil {
					if err := schema.check(ctx); err != nil {
						return err
					}
				}
				return health.err()
			})
		}
	}
	go func() {
		<-ctx.Done()
		if pairing != nil {
			pairing.close()
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if trainingServer != nil {
			_ = trainingServer.Shutdown(shutdownCtx)
		}
		_ = publicServer.Shutdown(shutdownCtx)
		_ = secureAgentServer.Shutdown(shutdownCtx)
	}()

	log.Info("kubeneuron-controller starting",
		"version", version, "listen", listenAddr, "agent_listen", agentServer.ListenAddr,
		"platform", plat.Name(), "dry_run", gate.DryRun(),
		"playbooks", len(books), "policies", len(policies))

	// The public port serves since before the store opened. Each other port
	// listens before any of their servers starts, so a port that cannot be
	// bound fails the start instead of leaving a replica that serves only
	// some of them.
	listen := net.Listen
	if pairing != nil {
		listen = func(_, addr string) (net.Listener, error) { return pairing.listen(addr) }
	}
	var apiListener net.Listener
	if election.apiListen != "" {
		if apiListener, err = listen("tcp", election.apiListen); err != nil {
			return fmt.Errorf("public API listener: %w", err)
		}
	}
	agentListener, err := listen("tcp", agentServer.ListenAddr)
	if err != nil {
		return fmt.Errorf("agent listener: %w", err)
	}
	var trainingListener net.Listener
	if trainingServer != nil {
		if trainingListener, err = listen("tcp", agentServer.TrainingListenAddr); err != nil {
			return fmt.Errorf("training listener: %w", err)
		}
	}
	if pairing != nil {
		if err := pairing.serve(election.pair.listenAddr); err != nil {
			return fmt.Errorf("pair listener: %w", err)
		}
	}

	serverErr := make(chan error, 4)
	served := func(err error) {
		serverErr <- err
		term.serverEnded(ctx, err)
	}
	servePublic := func(name string, l net.Listener) {
		if publicTLSCert != "" {
			served(serve(name+" HTTPS", publicServer.ServeTLS(l, publicTLSCert, publicTLSKey)))
		} else {
			served(serve(name+" HTTP", publicServer.Serve(l)))
		}
	}
	if trainingServer != nil {
		go func() {
			served(serve("training HTTPS", trainingServer.ServeTLS(trainingListener, agentServer.TLSCertFile, agentServer.TLSKeyFile)))
		}()
	}
	starting.serve(api.Routes())
	go func() { served(<-publicDone) }()
	if apiListener != nil {
		go servePublic("public API", apiListener)
	}
	go func() {
		served(serve("agent mTLS", secureAgentServer.ServeTLS(agentListener, agentServer.TLSCertFile, agentServer.TLSKeyFile)))
	}()

	publishInventory := func(ctx context.Context) {
		if kubePlatform != nil && agentServer.InstallationUID != "" {
			ctrl.PublishInventory(ctx, kubePlatform.Client().CoreV1().ConfigMaps(agentServer.Namespace), agentServer.InstallationName, agentServer.InstallationUID)
		}
	}

	if election.enabled {
		if kubePlatform == nil {
			return fmt.Errorf("leader election requires the kubernetes platform")
		}
		if election.namespace == "" {
			return fmt.Errorf("leader election requires -leader-election-namespace or POD_NAMESPACE")
		}
		leaseName := election.name
		if leaseName == "" {
			if agentServer.InstallationName == "" {
				return fmt.Errorf("leader election requires -leader-election-name or -installation-name")
			}
			leaseName = agentServer.InstallationName + "-controller"
		}
		identity := electionIdentity()
		lock := &watchedLock{halt: func() { term.exitAtOnce(log, os.Exit) }}
		lock.Lock = export.Watch(&resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Name: leaseName, Namespace: election.namespace},
			Client:     kubePlatform.Client().CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: identity},
		})
		log.Info("waiting for leadership", "lease", leaseName, "identity", identity)
		failed := term.fail
		leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
			Lock:            lock,
			LeaseDuration:   leaderexport.LeaseDuration,
			RenewDeadline:   10 * time.Second,
			RetryPeriod:     2 * time.Second,
			ReleaseOnCancel: true,
			Callbacks: leaderelection.LeaderCallbacks{
				OnStartedLeading: func(leadCtx context.Context) {
					leadCtx = lock.lead(leadCtx, func() {
						lease.drop()
						leading.Store(false)
					}, func() {
						log.Error("the leader Lease was not renewed in time or names another replica; no longer acting as the leader")
						stop()
					})
					if err := takeLead(leadCtx, lease, writes, gate, flap, startPaused, ctrl, api, paths, log); err != nil {
						// A leadership that ended meanwhile is not a failure
						// to report; fail only stops the replica then.
						if leadCtx.Err() == nil {
							log.Error("taking the lead failed; releasing leadership", "err", err)
						}
						failed(leadCtx, err)
						return
					}
					if generation != nil {
						if err := checkStoreGeneration(leadCtx, generation, ctrl, log); err != nil {
							log.Error("check the workflow store generation on leadership", "err", err)
							failed(leadCtx, fmt.Errorf("check the workflow store generation on leadership: %w", err))
							return
						}
						go advanceStoreGeneration(leadCtx, generation, log, storeGenerationInterval)
					}
					watchStoreSchema(leadCtx, st, api, schemaLease, writes, func(err error) { failed(leadCtx, err) }, log)
					leading.Store(true)
					if leadCtx.Err() != nil {
						// The leadership ended meanwhile, maybe before the
						// line above.
						leading.Store(false)
						return
					}
					go publishInventory(leadCtx)
					go watchNodeConfigPauses(leadCtx, ctrl, paths.nodeConfigs, log)
					log.Info("leadership acquired; starting the remediation walk")
					if err := ctrl.Run(leadCtx); err != nil {
						// Release leadership, like a failure to take the lead
						// above. client-go runs this callback in a goroutine
						// and keeps renewing the Lease regardless, so simply
						// logging would leave this replica holding the lock,
						// reporting Ready, and doing no work — with no standby
						// able to take over. Run returns nil on ctx.Done()
						// today, so this is unreachable; the invariant is one
						// edit away from being false and the cost is a line.
						log.Error("controller run; releasing leadership", "err", err)
						failed(leadCtx, fmt.Errorf("controller run: %w", err))
					}
				},
				OnNewLeader: func(holder string) {
					if leader != nil {
						leader.observe(ctx, holder)
					}
				},
				OnStoppedLeading: func() {
					// Fail fast: a fresh process re-enters the election with
					// clean in-memory state instead of risking a stale writer.
					log.Error("leadership lost; exiting for a clean restart")
					// client-go gives the Lease up before it calls this, but
					// not when it could not read the Lease then.
					export.End()
					lease.drop()
					leading.Store(false)
					stop()
				},
			},
		})
		if err := term.err(); err != nil {
			return err
		}
	} else {
		if generation != nil {
			if err := checkStoreGeneration(ctx, generation, ctrl, log); err != nil {
				return err
			}
			go advanceStoreGeneration(ctx, generation, log, storeGenerationInterval)
		}
		watchStoreSchema(ctx, st, api, schemaLease, writes, func(err error) { term.fail(ctx, err) }, log)
		go publishInventory(ctx)
		if err := ctrl.Run(ctx); err != nil {
			return err
		}
		if err := term.err(); err != nil {
			return err
		}
	}
	select {
	case err := <-serverErr:
		return err
	default:
		return nil
	}
}

// logFullSchema says when the store opened with no recorded schema version
// and applied the full schema: on a first installation, and on a database
// whose workflow tables are gone, where the store is now new and empty.
func logFullSchema(log *slog.Logger, st interface{ AppliedFullSchema() bool }) {
	if st.AppliedFullSchema() {
		log.Info(storeschema.FullSchemaLog)
	}
}

func normalizeTimestamps(ctx context.Context, st runtimeStore, log *slog.Logger) {
	started := time.Now()
	count, err := st.NormalizeTimestamps(ctx)
	if err != nil {
		log.Warn("Store timestamp normalization did not finish; within the same second, older records may be ordered inexactly until it completes on the next controller start", "timestamp_updates", count, "elapsed", time.Since(started), "err", err)
		return
	}
	log.Info("Store timestamps normalized", "timestamp_updates", count, "elapsed", time.Since(started))
}

// configureAlertmanagerWebhook keeps the unauthenticated development escape
// hatch visibly separate from the secure default. A firing alert can drive
// cordon/drain, so an absent token must never silently imply permission.
func configureAlertmanagerWebhook(api *httpapi.Server, tokenFile string, allowInsecure bool, log *slog.Logger) error {
	if tokenFile != "" {
		if allowInsecure {
			return fmt.Errorf("-allow-insecure-webhook cannot be combined with -webhook-token-file")
		}
		token, err := readTokenFile(tokenFile)
		if err != nil {
			return fmt.Errorf("webhook token: %w", err)
		}
		api.SetWebhookToken(token)
		api.SetWebhookTokenProvider(newCachedTokenFile(tokenFile, token, log).get)
		return nil
	}
	if allowInsecure {
		api.AllowInsecureWebhook()
		log.Warn("Alertmanager webhook is explicitly unauthenticated (development only)")
		return nil
	}
	log.Warn("Alertmanager webhook is disabled: configure -webhook-token-file or explicitly opt into development mode")
	return nil
}

// cachedTokenFile re-reads a mounted token Secret with a short TTL so
// rotation takes effect without a restart; the last good value survives a
// transient read error (kubelet atomically swaps projected volumes).
type cachedTokenFile struct {
	path string
	ttl  time.Duration
	// optional makes a missing file an empty value, for a Secret key that
	// may be removed; an empty file still keeps the previous value.
	optional bool
	changed  string // the log message when the value changes
	failed   string // the log message when a read fails
	attrs    []any  // log attributes that name the value, never the value

	mu     sync.Mutex
	value  string
	readAt time.Time
	log    *slog.Logger
}

// tokenFileTTL is how long a value read from a token file is used before the
// file is read again.
var tokenFileTTL = 10 * time.Second

func newCachedTokenFile(path, initial string, log *slog.Logger) *cachedTokenFile {
	return &cachedTokenFile{path: path, ttl: tokenFileTTL, value: initial, readAt: time.Now(), log: log,
		changed: "token rotated", failed: "re-reading token file failed; keeping the previous token"}
}

// newCachedNotifyFile re-reads a key of a notification Secret, so a URL,
// token or routing key changed in place is used without a restart.
// channel and key name the Secret, spec.notifications.<channel>, and its key
// in the log.
func newCachedNotifyFile(path, initial, channel, key string, optional bool, log *slog.Logger) *cachedTokenFile {
	c := newCachedTokenFile(path, initial, log)
	c.optional = optional
	c.changed = "notification Secret key changed"
	c.failed = "notification Secret key cannot be read; keeping the value read before"
	c.attrs = []any{"secret", "spec.notifications." + channel, "key", key}
	return c
}

func (c *cachedTokenFile) get() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.readAt) < c.ttl {
		return c.value
	}
	c.readAt = time.Now()
	read := readTokenFile
	if c.optional {
		read = readOptionalTokenFile
	}
	token, err := read(c.path)
	if err != nil {
		c.log.Warn(c.failed, append(c.attrs, "path", c.path, "err", err)...)
		return c.value
	}
	if token != c.value {
		c.log.Info(c.changed, append(c.attrs, "path", c.path)...)
		c.value = token
	}
	return c.value
}

func readTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("%s: token file is empty", path)
	}
	return token, nil
}

// newWebhookNotifier builds the generic webhook notifier from its URL file
// and its optional token file, and re-reads both for later deliveries.
func newWebhookNotifier(urlFile, tokenFile string, log *slog.Logger) (*webhook.Notifier, error) {
	url, err := readTokenFile(urlFile)
	if err != nil {
		return nil, fmt.Errorf("notification webhook URL: %w", err)
	}
	token := ""
	if tokenFile != "" {
		if token, err = readOptionalTokenFile(tokenFile); err != nil {
			return nil, fmt.Errorf("notification webhook token: %w", err)
		}
	}
	n := webhook.New(url, token)
	n.URLSource = newCachedNotifyFile(urlFile, url, "webhook", "url", false, log).get
	if tokenFile != "" {
		n.TokenSource = newCachedNotifyFile(tokenFile, token, "webhook", "token", true, log).get
	}
	return n, nil
}

// readOptionalTokenFile is readTokenFile for a Secret key that may be absent:
// a missing file gives an empty token, and an empty file is still an error.
func readOptionalTokenFile(path string) (string, error) {
	token, err := readTokenFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return token, err
}

func loadAgentTLSConfig(clientCAFile string) (*tls.Config, error) {
	if clientCAFile == "" {
		return nil, fmt.Errorf("agent client CA file is required")
	}
	caPEM, err := os.ReadFile(clientCAFile)
	if err != nil {
		return nil, fmt.Errorf("read agent client CA: %w", err)
	}
	clientCAs := x509.NewCertPool()
	if !clientCAs.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("agent client CA file contains no certificates")
	}
	metrics.RecordCertBundleExpiry("agent-client-ca", caPEM)
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  clientCAs,
	}, nil
}

func serve(name string, err error) error {
	if err == nil || err == http.ErrServerClosed {
		return nil
	}
	return fmt.Errorf("%s server: %w", name, err)
}

// splitNonEmpty splits s on sep, trims whitespace, and drops empty entries.
func splitNonEmpty(s, sep string) []string {
	var out []string
	for _, part := range strings.Split(s, sep) {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// retentionPass prunes the store with the retention the controller reports:
// the configured windows, each raised to the history floor when it is
// shorter. A change in what applies is logged once. A pass runs until it has
// deleted all the windows no longer keep or ctx ends, when this replica stops
// or no longer leads; record learns how it stands.
type retentionPass struct {
	retention func(context.Context) store.Retention
	prune     func(ctx context.Context, events, incidents time.Duration) (sqlcore.PruneStats, error)
	record    func(store.RetentionPass)
	log       *slog.Logger
	applied   store.Retention
}

func (p *retentionPass) run(ctx context.Context) {
	r := p.retention(ctx)
	if r != p.applied {
		if r.Raised() {
			p.log.Warn("store retention raised to the history floor",
				"events", r.Events.String(), "incidents", r.Incidents.String(),
				"configured_events", r.ConfiguredEvents.String(), "configured_incidents", r.ConfiguredIncidents.String(),
				"reason", r.FloorReason)
		} else if p.applied.Raised() {
			p.log.Info("store retention back to the configured windows",
				"events", r.Events.String(), "incidents", r.Incidents.String())
		}
		p.applied = r
	}
	pass := store.RetentionPass{State: store.RetentionPassRunning, At: time.Now(), Events: r.Events, Incidents: r.Incidents}
	p.record(pass)
	stats, err := p.prune(ctx, r.Events, r.Incidents)
	deleted := []any{
		"events", stats.Events, "outbox", stats.Outbox, "actions", stats.Actions,
		"incidents", stats.Incidents, "audit", stats.Audit, "approvals", stats.Approvals,
		"impact_previews", stats.ImpactPreviews, "pending_notices", stats.PendingNotices, "operational_resources", stats.OperationalResources,
		"idempotency_keys", stats.OperationalIdempotency, "operational_audit", stats.OperationalAudit,
		"took", time.Since(pass.At).Round(time.Millisecond).String(),
	}
	pass.State, pass.At = store.RetentionPassFinished, time.Now()
	// What a pass deleted stays deleted; the next pass deletes the rest. One
	// that ctx stopped continues on the leader. One that failed tries again,
	// and fails again until someone looks at why.
	switch {
	case err != nil && ctx.Err() != nil:
		pass.State = store.RetentionPassInterrupted
		p.log.Warn("store retention pass interrupted", append(deleted, "err", err)...)
	case err != nil:
		pass.State = store.RetentionPassFailed
		p.log.Error("store retention pass failed", append(deleted, "err", err)...)
	case stats != (sqlcore.PruneStats{}):
		p.log.Info("store retention pass finished", deleted...)
	}
	p.record(pass)
}

// runRetention runs prune on every tick while this replica leads.
//
// The first pass waits for the janitors' first pass. A cordon whose incident is
// pruned before the janitor saw it resolved looks exactly like one the store
// never knew, and the janitor keeps those for a human instead of releasing
// them. As long as no janitor pass completes, nothing is pruned, and every
// tick says so and names what the last pass could not read.
func runRetention(ctx context.Context, firstJanitorPass <-chan struct{}, janitorGaps func() string, tick <-chan time.Time, leading func() bool, prune func(context.Context), log *slog.Logger) {
	for waiting := true; waiting; {
		select {
		case <-ctx.Done():
			return
		case <-firstJanitorPass:
			waiting = false
		case <-tick:
			// Read before the check: the pass may complete in between.
			cause := janitorGaps()
			select {
			case <-firstJanitorPass:
				waiting = false
				continue
			default:
			}
			if leading() {
				log.Warn("store retention waits and deletes nothing: since it started leading, the controller could not yet read every node hold, checkpoint request and checkpoint notice with its incident", "cause", cause)
			}
		}
	}
	for {
		if leading() {
			prune(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
	}
}

// termFailure ends a leader's term for an error, which the process then exits
// with (status 1). Losing the Lease alone exits 0: the operator does not count
// that restart against the pair's readiness. An error that arrives once the
// term's context has ended only reports that loss and is not kept.
type termFailure struct {
	first atomic.Pointer[error]
	stop  func()
}

func newTermFailure(stop func()) *termFailure {
	return &termFailure{stop: stop}
}

// fail keeps the term's first error, unless the term had already ended, and
// stops the replica.
func (t *termFailure) fail(leadCtx context.Context, err error) {
	if leadCtx.Err() == nil {
		t.first.CompareAndSwap(nil, &err)
	}
	t.stop()
}

// err is the error the term ended with, or nil when it ended by losing the
// Lease.
func (t *termFailure) err() error {
	if err := t.first.Load(); err != nil {
		return *err
	}
	return nil
}

// serverEnded stops the replica after one of its servers ended with err, which
// is nil for a server that was asked to stop.
func (t *termFailure) serverEnded(ctx context.Context, err error) {
	if err != nil {
		t.fail(ctx, err)
		return
	}
	t.stop()
}

// exitAtOnce ends the process without a return to main, for a replica that
// must not outlast its time as the leader. The status is the one main would
// exit with, so losing the Lease alone exits 0 here too.
func (t *termFailure) exitAtOnce(log *slog.Logger, exit func(int)) {
	log.Error("another replica leads or can soon take the leader Lease; exiting at once")
	if t.err() != nil {
		exit(1)
		return
	}
	exit(0)
}
