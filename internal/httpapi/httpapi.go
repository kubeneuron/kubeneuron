// SPDX-License-Identifier: Apache-2.0

// Package httpapi exposes the controller's REST API: webhook receivers
// (Alertmanager, Slack interactions), the agent event/registration
// endpoints, and the operator/UI API (incidents, approvals, nodes, pause,
// config versions). The embedded Web UI (web/) is served from the same
// mux in Phase 2.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/notify"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/storeschema"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	maxAgentRegistrationBytes      = 1 << 20
	maxAgentEventBytes             = 1 << 20
	maxAgentAcceleratorReportBytes = 1 << 20
	maxAlertmanagerBytes           = 1 << 20
	agentAuthenticationTimeout     = 10 * time.Second
)

// AgentPrincipal is the server-derived identity of an authenticated agent
// request. Handlers must use NodeName from this value rather than trusting the
// node name supplied in JSON by the caller.
type AgentPrincipal struct {
	Namespace      string
	ServiceAccount string
	PodName        string
	PodUID         string
	NodeName       string
	NodeUID        string
}

// AgentAuthenticator authenticates one request and binds it to a live
// Kubernetes Pod and Node. The TLS listener performs certificate validation;
// this second proof maps the projected Pod token to a node identity.
type AgentAuthenticator interface {
	AuthenticateAgent(*http.Request) (AgentPrincipal, error)
}

// ErrAgentPodPending is the error, or is wrapped by the error, of an
// AgentAuthenticator that refuses a request only because the token's Pod has
// not started running yet, as for a moment after an agent starts. It is not a
// failed authentication: the refusal carries types.AgentPodPendingHeader, so
// that the agent registers again soon, and it is counted in
// kubeneuron_agent_auth_refusals_total, not in kubeneuron_auth_failures_total.
var ErrAgentPodPending = errors.New("agent Pod has not started running")

// HTTPStatusError allows an authenticator to select a safe HTTP status without
// exposing its internal error detail to an untrusted caller.
type HTTPStatusError interface {
	error
	HTTPStatus() int
}

type agentPrincipalContextKey struct{}

// AgentPrincipalFromContext returns the authenticated identity installed by
// AgentRoutes.
func AgentPrincipalFromContext(ctx context.Context) (AgentPrincipal, bool) {
	principal, ok := ctx.Value(agentPrincipalContextKey{}).(AgentPrincipal)
	return principal, ok
}

// Backend is what the HTTP layer needs from the controller. Defined here
// (consumer side) to keep the dependency arrow pointing inward.
type Backend interface {
	// HandleSignal ingests a normalized signal (opens/updates incidents).
	HandleSignal(r *http.Request, sig types.Signal)
	// HandleAgentEvent durably ingests a raw agent event before it is
	// classified. A non-nil error means the receiver must not acknowledge the
	// event: agents rely on a non-2xx response to retain and replay their
	// fsynced spool entry.
	HandleAgentEvent(r *http.Request, ev types.AgentEvent) error
	// RegisterNode ingests an agent self-registration and answers the node's
	// controller-served arming (unknown when it cannot be computed); the v2
	// route returns the answer to the agent via AgentArmingHeader.
	RegisterNode(r *http.Request, registration types.AgentRegistration) (types.AgentArming, error)
	// NextAction atomically claims the oldest available action for the node,
	// or returns nil when the queue is empty. The QueuedAction lease token is
	// delivered only to that authenticated node.
	NextAction(r *http.Request, node string) (*types.QueuedAction, error)
	// CompleteAction records the node's result for a queued action. It must
	// reject results for actions queued to a different node or submitted with
	// a stale/incorrect action lease token.
	CompleteAction(r *http.Request, node, actionID, leaseToken string, res types.ActionResult) error
}

// DurableSignalBackend accepts a webhook signal only after its incident/audit
// mutation is committed.  Alertmanager interprets 2xx as an acknowledgement,
// so routing it through the controller's bounded in-memory queue would make a
// queue overflow an invisible lost alert.  The optional shape preserves the
// small Backend used by API-only tests and older integrations.
type DurableSignalBackend interface {
	IngestSignal(ctx context.Context, sig types.Signal) error
}

// AlertAcceptanceRecorder notes that the controller accepted a metric
// alert, so the operator can report that alerts reach it.
type AlertAcceptanceRecorder interface {
	RecordAlertAccepted(ctx context.Context) error
}

// RemovedMachineSignals reports whether an incident removed the machine of a
// node whose Node Kubernetes deleted, so that an alert still reported for the
// node is recorded on that incident instead of being dropped. An error says
// it could not be read.
type RemovedMachineSignals interface {
	RemovedMachineOf(ctx context.Context, node string) (bool, error)
}

// AcceleratorReportBackend is the narrow optional extension for the
// versioned accelerator-preflight report. It intentionally remains separate
// while the controller/store integration lands: a controller that has not
// implemented durable report storage responds 503 instead of accepting an
// observation it would lose. The report protocol carries no execution path.
type AcceleratorReportBackend interface {
	HandleAcceleratorReport(r *http.Request, report types.AgentAcceleratorReport) error
}

// AcceleratorObservationProfileBackend supplies the narrow, server-selected
// profile binding an agent needs before it emits a managed accelerator
// observation. It intentionally returns only a vendor and immutable digest;
// action policy and execution decisions never travel to the node agent.
type AcceleratorObservationProfileBackend interface {
	AcceleratorObservationProfile(ctx context.Context, node, nodeUID string, vendor types.AcceleratorVendor) (*types.AgentAcceleratorObservationProfile, error)
}

// Server carries the route handlers.
type Server struct {
	controllerVersion string
	backend           Backend
	operator          OperatorBackend
	operatorToken     string
	operatorAuth      OperatorAuthenticator
	// operatorTokenFn / webhookTokenFn, when set, resolve the current token
	// on every request so a rotated Secret takes effect without a restart.
	operatorTokenFn func() string
	webhookToken    string
	webhookTokenFn  func() string
	// webhookInsecureAllowed opts the Alertmanager webhook into running without
	// a token. Off by default: with no token the webhook fails closed, because
	// an unauthenticated caller could POST a firing critical alert for any node
	// and drive cordon/drain. Only an explicit development opt-in flips it.
	webhookInsecureAllowed bool
	// trustProxyHeaders lets the panel honor X-Forwarded-Proto when deciding
	// whether a request arrived over TLS, so cookies are marked Secure behind a
	// TLS-terminating load balancer that speaks plain HTTP to the controller.
	trustProxyHeaders bool
	authLimiter       *failureLimiter
	operationLimiter  *operationRateLimiter
	// loginSlots bounds how many password verifications run at once. bcrypt is
	// deliberately expensive, /api/v1/login is unauthenticated, and this
	// process is the sole elected leader — see the comment at its use.
	loginSlots chan struct{}
	// operatorAuthSlots bounds concurrent TokenReview round-trips. The
	// amplification target there is the kube-apiserver, not this process.
	operatorAuthSlots chan struct{}
	negativeAuth      *negativeAuthCache
	sessions          *sessionStore
	basicUsersDir     string
	oidc              *oidcAuthenticator
	catalog           atomic.Pointer[detect.Catalog]
	metrics           http.Handler
	ui                http.Handler
	panelPolicy       string
	backupStore       BackupStore
	backupDir         string
	backupTaken       func(context.Context)
	// backupStop ends a backup in progress; backupSlot admits one at a time.
	backupStop context.Context
	backupSlot chan struct{}
	// backupIdle is how long one chunk of a download may take to send.
	backupIdle time.Duration
	// leaderCheck is installed by the controller when leader election is on.
	// It protects direct Pod access and port-forwarding from creating a
	// second writer on a standby.
	leaderCheck func() bool
	// standbyCheck, when set, makes a standby that carries the public ports
	// to the leader report ready while it could take over: see
	// SetStandbyReadyCheck.
	standbyCheck      func(context.Context) error
	runtimeConfigInfo atomic.Pointer[RuntimeConfigInfo]
	// storeUnusable is set while the leader's workflow database answers
	// without the schema the store opened with: see SetStoreUnusable.
	storeUnusable atomic.Bool
	// notificationDrops reports the notifications the controller's channels
	// lost: see SetNotificationDrops.
	notificationDrops func() notify.DropSummary
}

// BackupStore produces a transactionally consistent database snapshot at the
// given path (which must not exist yet), and records each download in the
// operational audit.
type BackupStore interface {
	BackupTo(ctx context.Context, destPath string) error
	AppendOperationalAudit(ctx context.Context, event *types.OperationalAuditEvent) error
}

// SetBackupStore enables GET /api/v1/backup: a consistent workflow-store
// snapshot streamed to authenticated operators. dir must be writable and on
// a volume with room for one extra copy of the database. A backup in
// progress ends when stop does: the controller is stopping or lost its
// leadership. WaitBackup lets it remove its temporary copy.
func (s *Server) SetBackupStore(stop context.Context, store BackupStore, dir string) {
	s.backupStore = store
	s.backupDir = dir
	s.backupStop = stop
	s.backupSlot = make(chan struct{}, 1)
	s.backupIdle = backupWriteIdle
}

// WaitBackup waits up to timeout for a backup in progress to end and keeps
// any other from starting. Call it after the context given to SetBackupStore
// has ended, before the process exits, so an interrupted snapshot removes
// its temporary copy. It reports whether no backup was left running.
func (s *Server) WaitBackup(timeout time.Duration) bool {
	if s.backupSlot == nil {
		return true
	}
	wait := time.NewTimer(timeout)
	defer wait.Stop()
	select {
	case s.backupSlot <- struct{}{}:
		return true
	case <-wait.C:
		return false
	}
}

// SetBackupTaken registers a call made after each snapshot is written.
func (s *Server) SetBackupTaken(fn func(context.Context)) { s.backupTaken = fn }

// SetControllerVersion sets the build version reported to operator clients.
func (s *Server) SetControllerVersion(version string) { s.controllerVersion = version }

// SetReadyCheck installs the elected-leader predicate. It gates GET /readyz
// and every state-changing route; readiness alone is not an authorization
// fence because a caller can address a standby Pod directly.
func (s *Server) SetReadyCheck(ready func() bool) { s.leaderCheck = ready }

func (s *Server) isLeader() bool { return s.leaderCheck == nil || s.leaderCheck() }

// standbyReadyTimeout bounds the standby's readiness check. The probe that
// calls it must allow longer.
const standbyReadyTimeout = 2 * time.Second

// SetStandbyReadyCheck makes GET /readyz answer 200 on a standby when check
// passes within two seconds. Without it a standby is never ready, which keeps
// a Service on the leader. With it, the standby carries its public ports to
// the leader, so it may take traffic; check says whether it could take over,
// such as whether its store answers, and does not depend on the leader.
func (s *Server) SetStandbyReadyCheck(check func(context.Context) error) { s.standbyCheck = check }

// SetStoreUnusable says whether the workflow database answers without the
// schema the store opened with. While it does, every leader route that needs
// the store answers 503 with UnavailableWorkflowStore, instead of the error
// of each query; the controller's version, its pause state and its runtime
// configuration, which are held in memory, still answer.
func (s *Server) SetStoreUnusable(unusable bool) { s.storeUnusable.Store(unusable) }

// UnavailableHeader names why a 503 was returned when a client can act on the
// reason: UnavailableStandby (this Pod is not the elected leader),
// UnavailableOperatorAPIDisabled (no operator API token is configured),
// UnavailableDecisionNotRecorded (an approve or reject was not written and
// must be made again) or UnavailableWorkflowStore (the workflow database
// has no KubeNeuron tables or another schema version).
const (
	UnavailableHeader              = "KubeNeuron-Unavailable"
	UnavailableStandby             = "standby"
	UnavailableOperatorAPIDisabled = "operator-api-disabled"
	UnavailableDecisionNotRecorded = "decision-not-recorded"
	UnavailableWorkflowStore       = "workflow-store-unusable"
)

// writeAPIError marks plain text the panel can show to an operator.
// Use it only for controller-authored guidance. Pass service errors
// through writeOwnError before marking the response.
func writeAPIError(w http.ResponseWriter, message string, status int) {
	w.Header().Set("KubeNeuron-Error", "v1")
	http.Error(w, message, status)
}

// TooManyFailedAuthentications is the 429 body after repeated failed sign-ins
// from one address; kubeneuronctl recognises it to explain the wait.
const TooManyFailedAuthentications = "too many failed authentication attempts"

func writeStandby(w http.ResponseWriter) {
	w.Header().Set(UnavailableHeader, UnavailableStandby)
	writeAPIError(w, "standby: not the elected leader", http.StatusServiceUnavailable)
}

func writeOperatorAPIDisabled(w http.ResponseWriter) {
	w.Header().Set(UnavailableHeader, UnavailableOperatorAPIDisabled)
	writeAPIError(w, "operator API disabled: no API token configured", http.StatusServiceUnavailable)
}

func writeStoreUnusable(w http.ResponseWriter) {
	w.Header().Set(UnavailableHeader, UnavailableWorkflowStore)
	writeAPIError(w, storeschema.APIBody, http.StatusServiceUnavailable)
}

// requireLeader admits a request on the leader while its store is usable.
func (s *Server) requireLeader(next http.Handler) http.Handler {
	return s.requireLeaderWithoutStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.storeUnusable.Load() {
			writeStoreUnusable(w)
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// requireLeaderWithoutStore admits a request on the leader, for a route
// that answers from memory.
func (s *Server) requireLeaderWithoutStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.isLeader() {
			writeStandby(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// SetUI serves the embedded control panel at GET /{$} and /ui/. The static
// assets are public; every API call the panel makes still requires the
// operator bearer token. The panel's Content-Security-Policy is computed
// here from its index.html (securityHeaders).
func (s *Server) SetUI(files http.FileSystem) {
	s.ui = http.FileServer(files)
	s.panelPolicy = panelPolicyOf(files)
}

// SetMetricsHandler serves Prometheus metrics at GET /metrics on the public
// listener. Metrics are operational aggregates; no secrets appear in them.
func (s *Server) SetMetricsHandler(h http.Handler) { s.metrics = h }

// RuntimeConfigInfo identifies the runtime configuration currently live in
// this process. SourceDigest is the operator-compiled snapshot digest (empty
// for file-based deployments); the counts are a coarse shape summary so an
// operator can sanity-check what loaded without reading the ConfigMaps.
type RuntimeConfigInfo struct {
	SourceDigest string    `json:"source_digest,omitempty"`
	LoadedAt     time.Time `json:"loaded_at"`
	Playbooks    int       `json:"playbooks"`
	Policies     int       `json:"policies"`
	SignalRules  int       `json:"signal_rules"`
	// ExecutionMode is what the controller is ACTUALLY doing right now:
	// "dry-run", "enabled", or "paused".
	//
	// It is here because nothing else could answer the question. Configuration
	// reloads in place rather than rolling the Deployment, so an operator who
	// switches spec.safety.executionMode has the CR, the config digest and
	// /readyz all agreeing with them — and, until this build, no way at all to
	// see whether the running process had picked the change up. A digest is
	// the identity of a configuration, not evidence that its most consequential
	// field took effect.
	ExecutionMode string `json:"execution_mode"`
	// Confinement is the destructive blast radius in force, empty when none is
	// configured. Also unanswerable before now, and it decides which machines
	// a playbook may touch.
	Confinement map[string]string `json:"confinement,omitempty"`
	// ReloadFailedAt is when the changed configuration files first failed
	// to load, while they still do; steps are held meanwhile. The error
	// itself is in the controller log only.
	ReloadFailedAt *time.Time `json:"reload_failed_at,omitempty"`
	// ReloadFailure is ReloadFailurePauseSetNotWritten when, at the last
	// try, the files were read but the node pause set could not be written
	// to the store; empty when the files failed to load or nothing fails.
	ReloadFailure string `json:"reload_failure,omitempty"`
	// PauseSetNotWrittenSince is, with leader election, the first failed
	// try to write the node pause set to the store since the last good write,
	// once the leader failed twice in a row while the files load; absent
	// while ReloadFailedAt is present. Steps are not held for it.
	PauseSetNotWrittenSince *time.Time `json:"pause_set_not_written_since,omitempty"`
	// Published is the configuration the operator published, read when the
	// endpoint is asked; absent without an operator. Automatic and approved
	// steps wait while its digest differs from SourceDigest.
	Published *PublishedConfigInfo `json:"published,omitempty"`
}

// ReloadFailurePauseSetNotWritten is RuntimeConfigInfo.ReloadFailure when
// the files were read but the node pause set could not be written.
const ReloadFailurePauseSetNotWritten = "pause_set_not_written"

// PublishedConfigInfo describes the operator's runtime ConfigMap.
type PublishedConfigInfo struct {
	Digest string `json:"config_digest,omitempty"`
	// At is the ConfigMap's last write.
	At    time.Time `json:"published_at,omitempty"`
	Error string    `json:"error,omitempty"`
}

// SetRuntimeConfigInfo publishes the identity of the configuration a
// successful (re)load installed. The digest is world-readable already (it is
// KubeNeuron.status.configDigest), so /readyz may expose it unauthenticated;
// the richer endpoint sits behind the operator token.
func (s *Server) SetRuntimeConfigInfo(info RuntimeConfigInfo) {
	s.runtimeConfigInfo.Store(&info)
}

// SetSignalCatalog installs declarative signal overrides for alert mapping;
// nil keeps the built-in catalog.
func (s *Server) SetSignalCatalog(catalog *detect.Catalog) { s.catalog.Store(catalog) }

// New builds the API server.
// maxConcurrentLogins bounds simultaneous bcrypt verifications on the
// unauthenticated sign-in route.
const maxConcurrentLogins = 4

// maxConcurrentOperatorAuth bounds simultaneous TokenReview verifications.
// Higher than the login bound because a TokenReview is a network round-trip
// rather than CPU, and legitimate operators and the panel share this path.
const maxConcurrentOperatorAuth = 16

func New(backend Backend) *Server {
	return &Server{
		backend:          backend,
		authLimiter:      newFailureLimiter(),
		operationLimiter: newOperationRateLimiter(),
		// Four concurrent password verifications: enough that a handful of
		// operators signing in together never queue, small enough that the
		// worst an attacker can spend is four cores' worth of bcrypt.
		loginSlots:        make(chan struct{}, maxConcurrentLogins),
		operatorAuthSlots: make(chan struct{}, maxConcurrentOperatorAuth),
		negativeAuth:      newNegativeAuthCache(),
		sessions:          newSessionStore(),
	}
}

// AllowInsecureWebhook opts the Alertmanager webhook into running without a
// token (development only). Without it, and without a configured webhook token,
// the webhook fails closed. Production installs mandate
// spec.notifications.webhookToken, so this is never enabled there.
func (s *Server) AllowInsecureWebhook() { s.webhookInsecureAllowed = true }

// TrustProxyHeaders enables honoring X-Forwarded-Proto when deciding whether a
// request is secure. Enable it only when the controller sits behind a trusted
// TLS-terminating proxy/load balancer, so panel cookies are marked Secure even
// though the proxy speaks plain HTTP to the controller.
func (s *Server) TrustProxyHeaders(trust bool) { s.trustProxyHeaders = trust }

// requestIsSecure reports whether the request reached the controller over TLS,
// directly (r.TLS) or via a trusted TLS-terminating proxy (X-Forwarded-Proto).
// It gates the Secure attribute on session/state cookies.
func (s *Server) requestIsSecure(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !s.trustProxyHeaders {
		return false
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if i := strings.IndexByte(proto, ','); i >= 0 {
		proto = proto[:i] // the client-facing scheme is the first hop
	}
	return strings.EqualFold(strings.TrimSpace(proto), "https")
}

// Routes returns the controller's non-agent HTTP mux. Agent endpoints are
// deliberately absent so health probes and webhook senders never force the
// mTLS listener to weaken client-certificate verification.
//
// Route map — every route listed here is registered. Slack interactive
// approvals, SSE streaming, a metrics proxy, versioned config, and token
// login are design targets (docs/design.md §API) that do NOT exist yet and
// are deliberately not listed:
//
//	POST   /api/v1/webhooks/alertmanager   Alertmanager webhook (slow path)
//	POST   /api/v1/webhooks/vmalert/api/v2/alerts  vmalert notifier (Alertmanager API v2 body)
//	GET    /api/v1/nodes                   fleet state
//	GET    /api/v1/nodes/{node}            node detail
//	GET    /api/v1/incidents               list (filter: ?state=)
//	GET    /api/v1/incidents/{id}          detail incl. audit trail
//	POST   /api/v1/incidents               manual remediation trigger
//	POST   /api/v1/incidents/{id}/approve  approve pending step
//	POST   /api/v1/incidents/{id}/reject   reject pending step
//	POST   /api/v1/incidents/{id}/resolve  manual resolve
//	POST   /api/v1/pause                   big red button
//	DELETE /api/v1/pause                   resume
//	GET    /api/v1/targets                 vmagent http_sd
//	GET    /healthz                        liveness
//	GET    /metrics                        controller self-metrics
//	GET    /, /ui/                         embedded control panel
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	s.registerPublicRoutes(mux)
	return s.securityHeaders(mux)
}

// routeRegistrar is the part of *http.ServeMux the public routes need. Tests
// register onto a recorder through it to enumerate every public route.
type routeRegistrar interface {
	routeMux
	Handle(pattern string, handler http.Handler)
}

// registerPublicRoutes wires every route Routes serves.
func (s *Server) registerPublicRoutes(mux routeRegistrar) {
	mux.Handle("POST /api/v1/webhooks/alertmanager", s.requireLeader(http.HandlerFunc(s.handleAlertmanager)))
	mux.Handle("POST /api/v1/webhooks/vmalert/api/v2/alerts", s.requireLeader(http.HandlerFunc(s.handleVMAlert)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if !s.isLeader() {
			if s.standbyCheck == nil {
				writeStandby(w)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), standbyReadyTimeout)
			defer cancel()
			if err := s.standbyCheck(ctx); err != nil {
				writeStandby(w)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("standby"))
			return
		}
		w.WriteHeader(http.StatusOK)
		// The loaded-config digest rides on readyz so a harness (or a human
		// with curl) can see WHICH configuration is live without auth — the
		// digest is already world-readable in KubeNeuron.status.configDigest.
		if info := s.runtimeConfigInfo.Load(); info != nil && info.SourceDigest != "" {
			_, _ = fmt.Fprintf(w, "ready config=%s", info.SourceDigest)
			return
		}
		_, _ = w.Write([]byte("ready"))
	})
	if s.metrics != nil {
		mux.Handle("GET /metrics", s.metrics)
	}
	if s.ui != nil {
		mux.Handle("GET /{$}", s.ui)
		mux.Handle("GET /ui/", http.StripPrefix("/ui", s.ui))
	}
	s.registerOperatorRoutes(mux)

	// TODO(phase-2): role-based auth (viewer/operator/admin) instead of the
	// single operator token; SSE stream, VM proxy, config versioning, Web UI
	// static serving via go:embed from web/dist.
}

// AgentRoutes returns only the routes used by node agents. Every route,
// including the registration capability probe, requires both the mTLS
// listener and a successfully authenticated Pod-bound token.
func (s *Server) AgentRoutes(authenticator AgentAuthenticator) http.Handler {
	mux := http.NewServeMux()
	s.registerAgentRoutes(mux)
	return s.requireLeader(authenticateAgent(authenticator, mux))
}

// registerAgentRoutes wires the routes AgentRoutes serves behind agent
// authentication.
func (s *Server) registerAgentRoutes(mux routeMux) {
	mux.HandleFunc("POST /api/v1/events", s.handleAgentEvent)
	mux.HandleFunc("GET "+types.AgentRegistrationPath, s.handleRegistrationCapability)
	mux.HandleFunc("POST "+types.AgentRegistrationPath, s.handleRegister)
	mux.HandleFunc("GET "+types.AgentRegistrationV2Path, s.handleRegistrationCapabilityV2)
	mux.HandleFunc("POST "+types.AgentRegistrationV2Path, s.handleRegisterV2)
	mux.HandleFunc("GET "+types.AgentAcceleratorProfilePath, s.handleAcceleratorObservationProfile)
	mux.HandleFunc("POST "+types.AgentSignalSourcesPath, s.handleAgentSignalSources)
	mux.HandleFunc("POST "+types.AgentAcceleratorReportPath, s.handleAcceleratorReport)
	// The first lease-bearing action protocol is intentionally versioned. The
	// old unleased route is not registered: mixed controller/agent versions
	// hold actions rather than risking an unconditionally accepted result.
	mux.HandleFunc("GET "+types.AgentActionLeasePath, s.handleNextAction)
	mux.HandleFunc("POST "+types.AgentActionLeasePath+"/{id}/result", s.handleActionResult)
}

func authenticateAgent(authenticator AgentAuthenticator, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authenticator == nil {
			http.Error(w, "agent authentication unavailable", http.StatusServiceUnavailable)
			return
		}
		authContext, cancel := context.WithTimeout(r.Context(), agentAuthenticationTimeout)
		principal, err := authenticator.AuthenticateAgent(r.WithContext(authContext))
		cancel()
		if errors.Is(err, ErrAgentPodPending) {
			metrics.AgentAuthRefusals.WithLabelValues("pod_pending").Inc()
			w.Header().Set(types.AgentPodPendingHeader, "true")
			http.Error(w, "agent Pod has not started running", http.StatusForbidden)
			return
		}
		if err != nil {
			status := http.StatusUnauthorized
			var statusErr HTTPStatusError
			if errors.As(err, &statusErr) {
				status = statusErr.HTTPStatus()
			}
			message := "agent authentication failed"
			if status == http.StatusForbidden {
				message = "agent is not authorized for the requested node"
			} else if status >= http.StatusInternalServerError {
				message = "agent authentication unavailable"
			}
			if status == http.StatusUnauthorized || status == http.StatusForbidden {
				metrics.AuthFailures.WithLabelValues("agent").Inc()
			}
			if status == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", `Bearer realm="kubeneuron-agent", error="invalid_token"`)
			}
			http.Error(w, message, status)
			return
		}
		if strings.TrimSpace(principal.NodeName) == "" {
			http.Error(w, "agent authentication unavailable", http.StatusServiceUnavailable)
			return
		}
		ctx := context.WithValue(r.Context(), agentPrincipalContextKey{}, principal)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// handleRegistrationCapability lets a new agent prove that the controller
// understands the narrow registration wire format before sending it. Legacy
// controllers accepted a full Node on the POST route, so the exact token is a
// deliberate mixed-version corruption guard rather than a general health
// response.
func (s *Server) handleRegistrationCapability(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, types.AgentRegistrationProtocol+"\n")
}

// handleRegistrationCapabilityV2 advertises the v2 registration protocol
// (arming always declared). Same exact-token discipline as v1.
func (s *Server) handleRegistrationCapabilityV2(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, types.AgentRegistrationV2Protocol+"\n")
}

// handleAlertmanager ingests the slow-path webhook. It fails closed: a webhook
// token must be configured (Alertmanager presents it via
// http_config.authorization) unless an operator has explicitly opted into an
// insecure development mode. A firing alert can drive cordon/drain, so an
// unauthenticated webhook is a remediation-driven denial-of-service vector.
func (s *Server) handleAlertmanager(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeWebhook(w, r) {
		return
	}
	var payload detect.AlertmanagerWebhook
	r.Body = http.MaxBytesReader(w, r.Body, maxAlertmanagerBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&payload); err != nil {
		writeJSONDecodeError(w, "bad payload", err)
		return
	}
	if err := ensureJSONEOF(dec); err != nil {
		writeJSONDecodeError(w, "bad payload", err)
		return
	}
	if !s.ingestAlerts(w, r, payload.Alerts) {
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// handleVMAlert takes what vmalert sends a notifier: the Alertmanager API
// v2 body, a bare list of alerts with no status field. vmalert appends
// /api/v2/alerts to its -notifier.url, so the route carries that suffix
// under the webhook prefix. An alert is firing until its endsAt has
// passed; a resolved one is ignored, as on the webhook path.
func (s *Server) handleVMAlert(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeWebhook(w, r) {
		return
	}
	var posted []detect.Alert
	r.Body = http.MaxBytesReader(w, r.Body, maxAlertmanagerBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&posted); err != nil {
		writeJSONDecodeError(w, "bad payload", err)
		return
	}
	if err := ensureJSONEOF(dec); err != nil {
		writeJSONDecodeError(w, "bad payload", err)
		return
	}
	now := time.Now()
	for i := range posted {
		posted[i].Status = "resolved"
		if posted[i].EndsAt.IsZero() || posted[i].EndsAt.After(now) {
			posted[i].Status = "firing"
		}
	}
	if !s.ingestAlerts(w, r, posted) {
		return
	}
	w.WriteHeader(http.StatusOK)
}

// authorizeWebhook checks the webhook bearer token, failing closed when none
// is configured. It writes the response and returns false on refusal.
func (s *Server) authorizeWebhook(w http.ResponseWriter, r *http.Request) bool {
	switch token := s.currentWebhookToken(); {
	case token != "":
		if !bearerMatches(r, token) {
			source := remoteSource(r)
			if s.authLimiter.blocked(source) {
				http.Error(w, TooManyFailedAuthentications, http.StatusTooManyRequests)
				return false
			}
			s.authLimiter.record(source)
			metrics.AuthFailures.WithLabelValues("webhook").Inc()
			slog.Warn("webhook authentication failed", "remote", source)
			w.Header().Set("WWW-Authenticate", `Bearer realm="kubeneuron-webhook"`)
			http.Error(w, "webhook authentication failed", http.StatusUnauthorized)
			return false
		}
	case s.webhookInsecureAllowed:
		// Explicit development opt-in: run unauthenticated. Never reached in a
		// production install, which mandates spec.notifications.webhookToken.
	default:
		// Fail CLOSED. Without a token anyone with network reach could POST a
		// firing critical alert for an arbitrary node and drive remediation.
		metrics.AuthFailures.WithLabelValues("webhook").Inc()
		slog.Warn("rejecting Alertmanager webhook: no webhook token configured", "remote", remoteSource(r))
		w.Header().Set("WWW-Authenticate", `Bearer realm="kubeneuron-webhook"`)
		http.Error(w, "webhook authentication is not configured", http.StatusUnauthorized)
		return false
	}
	return true
}

// ingestAlerts maps and persists firing alerts. It writes the response and
// returns false when persistence is unavailable.
func (s *Server) ingestAlerts(w http.ResponseWriter, r *http.Request, alerts []detect.Alert) bool {
	accepted := false
	for _, alert := range alerts {
		sig, ok := s.catalog.Load().SignalFromAlert(alert)
		if !ok {
			continue
		}
		// Cross-check the node the alert claims against known inventory. The node
		// identity comes from spoofable alert labels, so an alert for a node the
		// controller has never seen must not be allowed to drive remediation on an
		// arbitrary target. Drop it (loudly) rather than opening an incident.
		known, err := s.alertTargetKnown(r.Context(), sig.Target.Node, s.removedMachineOf)
		if err != nil {
			// Not an unknown node: a 2xx would tell the sender the alert was
			// taken, and it would not send it again soon.
			slog.Error("refusing an alert batch: the node of an alert could not be looked up")
			http.Error(w, "signal persistence unavailable", http.StatusServiceUnavailable)
			return false
		}
		if !known {
			metrics.AuthFailures.WithLabelValues("webhook").Inc()
			slog.Warn("dropping Alertmanager alert for unknown node",
				"node", sig.Target.Node, "remote", remoteSource(r))
			continue
		}
		if durable, ok := s.backend.(DurableSignalBackend); ok {
			if err := durable.IngestSignal(r.Context(), sig); err != nil {
				http.Error(w, "signal persistence unavailable", http.StatusServiceUnavailable)
				return false
			}
			accepted = true
			continue
		}
		// Compatibility fallback for a Backend that predates durable webhook
		// intake. The production controller implements DurableSignalBackend.
		s.backend.HandleSignal(r, sig)
	}
	if recorder, ok := s.backend.(AlertAcceptanceRecorder); ok && accepted {
		// The alert is already committed: a failed record only delays the
		// operator's condition until the next accepted alert.
		if err := recorder.RecordAlertAccepted(r.Context()); err != nil {
			slog.Warn("could not record the first accepted alert", "err", err)
		}
	}
	return true
}

// alertTargetKnown reports whether the node an alert targets exists in the
// controller's inventory. When no inventory source is wired (the operator API
// is disabled, which the installation allows outside Paused mode) it cannot
// verify and returns true rather than dropping every alert; with the operator
// backend wired, an unknown or spoofed node label is dropped, and so is a node
// whose record carries the controller's "gone" mark unless removedMachineOf
// says an incident removed its machine: alert rules that look back over a
// window go on reporting the machine, and the incident records what they
// report. Either way the
// label, as the signal carries it, must be a name the Kubernetes API can give
// a node: it becomes part of the incident's ID, which notifications and the
// commands they print carry. An error says the node could not be looked up,
// in the inventory or among the incidents, which is no answer about it.
func (s *Server) alertTargetKnown(ctx context.Context, node string, removedMachineOf func(context.Context, string) (bool, error)) (bool, error) {
	if len(validation.IsDNS1123Subdomain(node)) != 0 {
		return false, nil
	}
	if s.operator == nil {
		return true, nil
	}
	n, err := s.operator.Node(ctx, node)
	switch {
	case errors.Is(err, store.ErrNotFound) || err == nil && n == nil:
		return false, nil
	case err != nil:
		return false, err
	case n.DeletedAt == nil:
		return true, nil
	}
	return removedMachineOf(ctx, node)
}

// removedMachineOf asks the backend whether an incident removed the machine
// of node, a node Kubernetes deleted. A backend that cannot say never has.
func (s *Server) removedMachineOf(ctx context.Context, node string) (bool, error) {
	removed, ok := s.backend.(RemovedMachineSignals)
	if !ok {
		return false, nil
	}
	return removed.RemovedMachineOf(ctx, node)
}

// handleAgentEvent ingests the fast-path XID events.
func (s *Server) handleAgentEvent(w http.ResponseWriter, r *http.Request) {
	var ev types.AgentEvent
	r.Body = http.MaxBytesReader(w, r.Body, maxAgentEventBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ev); err != nil {
		writeJSONDecodeError(w, "bad event", err)
		return
	}
	if err := ensureJSONEOF(dec); err != nil {
		writeJSONDecodeError(w, "bad event", err)
		return
	}
	principal, ok := AgentPrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "agent authentication unavailable", http.StatusServiceUnavailable)
		return
	}
	if ev.Node != principal.NodeName {
		http.Error(w, "agent is not authorized for the requested node", http.StatusForbidden)
		return
	}
	// Stamp the authenticated value even after the equality check so future
	// wire changes cannot accidentally reintroduce caller-owned identity.
	ev.Node = principal.NodeName
	// Exactly one fault identity is authoritative per event: a genuine XID, or
	// a neutral fault envelope. An event carrying both is ambiguous — the
	// classifier is Fault-first, so a nonzero XID beside a Fault would be
	// silently ignored — and no shipped source produces it, so it is rejected
	// here rather than being interpreted either way.
	if ev.XID != 0 && ev.Fault != nil {
		// The marker header tells the agent this is a semantic verdict on the
		// payload — poison, never retryable — as opposed to a schema-skew or
		// middlebox 400, which must stay retryable.
		w.Header().Set(types.AgentEventRejectedHeader, "conflicting-identity")
		http.Error(w, "event claims both an XID and a neutral fault; exactly one identity may be set", http.StatusBadRequest)
		return
	}
	// A fault envelope names its vendor, and that name reaches incident
	// state, metric labels, and the audit trail. Only a well-formed id is
	// taken; a malformed one is poison, not a retryable failure.
	if ev.Fault != nil && !types.AcceleratorVendor(ev.Fault.Vendor).Valid() {
		w.Header().Set(types.AgentEventRejectedHeader, "invalid-vendor")
		http.Error(w, "event fault vendor is not a valid vendor id", http.StatusBadRequest)
		return
	}
	// gpu_index -1 is how a source says it names no GPU by index; anything
	// below it is no index at all and is refused as poison as well.
	if ev.GPUIndex < -1 {
		w.Header().Set(types.AgentEventRejectedHeader, "invalid-gpu-index")
		http.Error(w, fmt.Sprintf("event gpu_index %d is below -1: send the GPU's index, or -1 when the event names no GPU by index", ev.GPUIndex), http.StatusBadRequest)
		return
	}
	// Everything after this point keeps the event: the archive, the incident
	// it opens and the notifications about it. They get its text bounded.
	ev = detect.BoundAgentEvent(ev)
	if err := s.backend.HandleAgentEvent(r, ev); err != nil {
		http.Error(w, "event persistence unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// handleRegister ingests v1 agent self-registrations. The v1 wire must NOT
// carry destructive_armed: the field is known to the Go struct (shared with
// v2), so strict decoding alone would silently accept it here, quietly
// eroding v1's mixed-version corruption guard. Reject it explicitly.
func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	s.handleRegisterVersion(w, r, false)
}

// handleRegisterV2 ingests v2 registrations, whose contract is "arming is
// always declared": destructive_armed is required.
func (s *Server) handleRegisterV2(w http.ResponseWriter, r *http.Request) {
	s.handleRegisterVersion(w, r, true)
}

func (s *Server) handleRegisterVersion(w http.ResponseWriter, r *http.Request, v2 bool) {
	var registration types.AgentRegistration
	r.Body = http.MaxBytesReader(w, r.Body, maxAgentRegistrationBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&registration); err != nil {
		writeJSONDecodeError(w, "bad registration", err)
		return
	}
	if err := ensureJSONEOF(dec); err != nil {
		writeJSONDecodeError(w, "bad registration", err)
		return
	}
	if v2 && registration.DestructiveArmed == nil {
		http.Error(w, "bad registration: the v2 protocol requires destructive_armed", http.StatusBadRequest)
		return
	}
	if !v2 && registration.DestructiveArmed != nil {
		http.Error(w, "bad registration: destructive_armed is a v2 field; register via "+types.AgentRegistrationV2Path, http.StatusBadRequest)
		return
	}
	trimmedName := strings.TrimSpace(registration.Name)
	if trimmedName == "" {
		http.Error(w, "bad registration: name is required", http.StatusBadRequest)
		return
	}
	if trimmedName != registration.Name {
		http.Error(w, "bad registration: name must not have leading or trailing whitespace", http.StatusBadRequest)
		return
	}
	principal, ok := AgentPrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "agent authentication unavailable", http.StatusServiceUnavailable)
		return
	}
	if registration.Name != principal.NodeName {
		http.Error(w, "agent is not authorized for the requested node", http.StatusForbidden)
		return
	}
	registration.Name = principal.NodeName
	registration.NodeUID = principal.NodeUID
	arming, err := s.backend.RegisterNode(r, registration)
	if err != nil {
		http.Error(w, "registration persistence unavailable", http.StatusServiceUnavailable)
		return
	}
	// The v2 response carries the controller-served arming answer; the agent
	// adopts it each tick. v1 responses stay bare (old agents ignore headers
	// anyway, but the v1 contract is frozen).
	if v2 && arming != types.AgentArmingUnknown {
		w.Header().Set(types.AgentArmingHeader, string(arming))
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAcceleratorObservationProfile resolves the runtime profile for the
// authenticated node only. No matching profile is a normal observation-only
// state (204), while an unavailable or ambiguous resolution fails closed so
// the agent does not send a report carrying a manually supplied digest.
func (s *Server) handleAcceleratorObservationProfile(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if len(query) != 1 || len(query["vendor"]) != 1 {
		http.Error(w, "accelerator profile vendor is required", http.StatusBadRequest)
		return
	}
	vendor := types.AcceleratorVendor(query.Get("vendor"))
	if !vendor.Valid() {
		http.Error(w, "unsupported accelerator profile vendor", http.StatusBadRequest)
		return
	}
	principal, ok := AgentPrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "agent authentication unavailable", http.StatusServiceUnavailable)
		return
	}
	profiles, ok := s.backend.(AcceleratorObservationProfileBackend)
	if !ok {
		http.Error(w, "accelerator profile service unavailable", http.StatusServiceUnavailable)
		return
	}
	profile, err := profiles.AcceleratorObservationProfile(r.Context(), principal.NodeName, principal.NodeUID, vendor)
	if err != nil {
		http.Error(w, "accelerator profile service unavailable", http.StatusServiceUnavailable)
		return
	}
	if profile == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if profile.Vendor != vendor || profile.Validate() != nil {
		http.Error(w, "accelerator profile service unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(profile); err != nil {
		// The response has no side effect and a client retry is safe. There is
		// no useful recovery action after a socket write failure.
		return
	}
}

// handleAcceleratorReport durably receives the local accelerator inventory
// and preflight observation. This endpoint is deliberately observation-only:
// neither a capability declaration nor readiness=ready enables remediation.
func (s *Server) handleAcceleratorReport(w http.ResponseWriter, r *http.Request) {
	var report types.AgentAcceleratorReport
	r.Body = http.MaxBytesReader(w, r.Body, maxAgentAcceleratorReportBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&report); err != nil {
		writeJSONDecodeError(w, "bad accelerator report", err)
		return
	}
	if err := ensureJSONEOF(dec); err != nil {
		writeJSONDecodeError(w, "bad accelerator report", err)
		return
	}
	if report.NodeUID != "" {
		http.Error(w, "bad accelerator report: node_uid is server-owned", http.StatusBadRequest)
		return
	}
	if err := report.Validate(); err != nil {
		http.Error(w, "bad accelerator report: "+err.Error(), http.StatusBadRequest)
		return
	}
	principal, ok := AgentPrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "agent authentication unavailable", http.StatusServiceUnavailable)
		return
	}
	if report.Node != principal.NodeName {
		http.Error(w, "agent is not authorized for the requested node", http.StatusForbidden)
		return
	}
	if strings.TrimSpace(principal.NodeUID) == "" {
		http.Error(w, "agent authentication unavailable", http.StatusServiceUnavailable)
		return
	}
	// Stamp the authenticated value even after equality validation so future
	// changes cannot accidentally make wire-supplied identity authoritative.
	report.Node = principal.NodeName
	report.NodeUID = principal.NodeUID
	reportBackend, ok := s.backend.(AcceleratorReportBackend)
	if !ok {
		http.Error(w, "accelerator report persistence unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := reportBackend.HandleAcceleratorReport(r, report); err != nil {
		// A stale observation is not a storage outage. Returning Conflict keeps
		// the agent from treating an obsolete snapshot as acknowledged; its next
		// preflight must produce a newer observation. All other errors remain
		// retryable service failures.
		if errors.Is(err, store.ErrStaleAcceleratorReport) {
			http.Error(w, "accelerator report is stale", http.StatusConflict)
			return
		}
		http.Error(w, "accelerator report persistence unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleNextAction hands the authenticated node its oldest queued action.
// The node identity comes exclusively from the verified principal, so an
// agent can never poll another node's work.
func (s *Server) handleNextAction(w http.ResponseWriter, r *http.Request) {
	principal, ok := AgentPrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "agent authentication unavailable", http.StatusServiceUnavailable)
		return
	}
	queued, err := s.backend.NextAction(r, principal.NodeName)
	if err != nil {
		http.Error(w, "action queue unavailable", http.StatusServiceUnavailable)
		return
	}
	if queued == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if queued.LeaseToken == "" {
		http.Error(w, "action queue returned an unleased action", http.StatusServiceUnavailable)
		return
	}
	if queued.LeaseExpiresAt.IsZero() {
		http.Error(w, "action queue returned a lease without expiry", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(types.AgentActionLeaseHeader, queued.LeaseToken)
	w.Header().Set(types.AgentActionLeaseExpiresHeader, queued.LeaseExpiresAt.UTC().Format(time.RFC3339Nano))
	_ = json.NewEncoder(w).Encode(queued.Action)
}

// handleActionResult records the authenticated node's result for an action.
func (s *Server) handleActionResult(w http.ResponseWriter, r *http.Request) {
	principal, ok := AgentPrincipalFromContext(r.Context())
	if !ok {
		http.Error(w, "agent authentication unavailable", http.StatusServiceUnavailable)
		return
	}
	var res types.ActionResult
	r.Body = http.MaxBytesReader(w, r.Body, maxAgentEventBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		writeJSONDecodeError(w, "bad action result", err)
		return
	}
	if err := ensureJSONEOF(dec); err != nil {
		writeJSONDecodeError(w, "bad action result", err)
		return
	}
	// The refusal code rides a header rather than the strict-decoded body, so
	// neither direction of a rolling upgrade can reject it. Only codes this
	// build knows are accepted: an unrecognised string must read as "no
	// refusal" rather than as an unknown one, since every consumer treats a
	// known code as a positive claim.
	if refusal := r.Header.Get(types.AgentActionRefusalHeader); types.KnownRefusal(refusal) {
		res.Refusal = refusal
	}
	// The diagnostic's reading rides a header for the same reason. A value
	// that is not the canonical form this build reads is dropped, which
	// leaves the outcome as it was before the header existed. What is kept
	// is the value as this build writes it, so an unread reason outside the
	// closed set is stored as "unreadable", never as the agent sent it.
	if diag := r.Header.Get(types.AgentDiagResultHeader); diag != "" {
		if parsed, ok := types.ParseDiagResult(diag); ok {
			res.Diag = types.FormatDiagResult(parsed)
		}
	}
	actionID := r.PathValue("id")
	if actionID == "" || res.ActionID != actionID {
		http.Error(w, "bad action result: action ID mismatch", http.StatusBadRequest)
		return
	}
	leaseToken := r.Header.Get(types.AgentActionLeaseHeader)
	if leaseToken == "" {
		http.Error(w, "bad action result: missing action lease", http.StatusBadRequest)
		return
	}
	if err := s.backend.CompleteAction(r, principal.NodeName, actionID, leaseToken, res); err != nil {
		// Only a genuine authorization/definitive rejection is a 403: a foreign
		// node, an unknown action, a stale/incorrect lease, or a boot mismatch —
		// none of which the agent should retry. Every other error is a store or
		// transient failure and must be signalled honestly as a 5xx so the agent
		// keeps the action in its persisted lease and retries, rather than
		// discarding a real result because the database was briefly unreachable.
		switch {
		case errors.Is(err, store.ErrActionForeignNode),
			errors.Is(err, store.ErrNotFound),
			errors.Is(err, store.ErrLeaseLost),
			errors.Is(err, store.ErrExecutorBootMismatch):
			http.Error(w, "action result rejected", http.StatusForbidden)
		default:
			http.Error(w, "action result could not be recorded", http.StatusServiceUnavailable)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeJSONDecodeError answers a request whose body did not decode. What is
// wrong with the JSON is the client's to fix, so the answer says it; a body
// too large is a 413. Any other error, as a connection that failed while the
// body was read, is logged, and the answer is a fixed sentence.
func writeJSONDecodeError(w http.ResponseWriter, prefix string, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		writeAPIError(w, prefix+": request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	feedback := jsonFeedback(err)
	if feedback == "" {
		slog.Warn("request body could not be read", "err", err)
		writeAPIError(w, prefix+": the request body could not be read", http.StatusBadRequest)
		return
	}
	writeAPIError(w, prefix+": "+feedback, http.StatusBadRequest)
}

// refusalText escapes control characters in application-authored guidance
// that includes a public field, such as a class or an object name.
func refusalText(err error) string {
	text := err.Error()
	var escaped strings.Builder
	for len(text) > 0 {
		r, size := utf8.DecodeRuneInString(text)
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&escaped, `\x%02x`, text[0])
		case strconv.IsPrint(r):
			escaped.WriteString(text[:size])
		default:
			quoted := strconv.QuoteRuneToASCII(r)
			escaped.WriteString(quoted[1 : len(quoted)-1])
		}
		text = text[size:]
	}
	return escaped.String()
}

// jsonFeedback classifies the failure without returning the decoder's text.
// A body reader can also supply a JSON-looking error, including a quoted key.
func jsonFeedback(err error) string {
	var syntax *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &typeErr):
		if typeErr.Field == "requirements.min_duration" {
			return "requirements.min_duration must be a positive Go duration string"
		}
		return "a JSON value has the wrong type"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "incomplete JSON body"
	case errors.Is(err, errMultipleJSONValues):
		return "multiple JSON values"
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		return "unknown field in JSON body"
	case errors.As(err, &syntax), strings.HasPrefix(err.Error(), "json: "):
		return "invalid JSON body"
	default:
		return ""
	}
}

var errMultipleJSONValues = errors.New("multiple JSON values")

func ensureJSONEOF(dec *json.Decoder) error {
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errMultipleJSONValues
		}
		return err
	}
	return nil
}
