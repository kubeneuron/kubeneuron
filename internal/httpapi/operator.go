// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kubeneuron/kubeneuron/internal/approval"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/kubeneuron/kubeneuron/internal/auditrows"
	"github.com/kubeneuron/kubeneuron/internal/detect"
	"github.com/kubeneuron/kubeneuron/internal/evidence"
	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/metrics"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// OperatorBackend is the controller surface behind the operator/UI API.
type OperatorBackend interface {
	ListIncidents(ctx context.Context, states []string, node string, limit int) ([]*types.Incident, error)
	IncidentDetail(ctx context.Context, id string) (*types.Incident, []*types.AuditEntry, error)
	DecideApproval(ctx context.Context, id, actor, channel string, decision types.ApprovalDecision, expectedEpoch int, reason, impactDigest string) error
	ResolveIncident(ctx context.Context, id, actor, reason string) error
	Nodes(ctx context.Context) ([]*types.Node, error)
	Node(ctx context.Context, name string) (*types.Node, error)
	SetPaused(ctx context.Context, paused bool, actor string) error
	Paused() bool
}

// ImpactPreviewBackend is the optional extension behind the
// impact preview routes. Absent, the routes answer 503.
type ImpactPreviewBackend interface {
	// ImpactPreview returns the newest preview of one round (0 = the
	// incident's current round); store.ErrNotFound when none exists.
	ImpactPreview(ctx context.Context, id string, round int) (*types.ImpactPreview, error)
	// RecomputeImpactPreview recomputes the current round's preview under the
	// Idempotency-Key; replayed reports true.
	RecomputeImpactPreview(ctx context.Context, id, actor, idempotencyKey string) (*types.ImpactPreview, bool, error)
}

// RoundDecisionBackend supplies the current round's decision and impact
// digest. For a waiting round only store.ErrNotFound means still undecided.
type RoundDecisionBackend interface {
	RoundDecision(ctx context.Context, id string, round int) (*types.Approval, error)
}

// IncidentAcknowledgementBackend is an optional extension. Keeping it
// separate preserves fail-closed compatibility for an older controller: the
// new endpoint returns 503 instead of accepting an acknowledgement it cannot
// persist with idempotency and optimistic concurrency.
type IncidentAcknowledgementBackend interface {
	AcknowledgeIncident(ctx context.Context, id, actor, reason string, expectedVersion int, idempotencyKey string) (*types.Incident, bool, error)
}

// IncidentResolutionBackend is the idempotent resolution extension.
// The legacy OperatorBackend method remains for compatibility with an older
// out-of-tree controller; current controllers expose this form and the public
// route then requires an idempotency key and displayed resource version.
type IncidentResolutionBackend interface {
	ResolveIncidentRequest(ctx context.Context, id, actor, reason string, expectedVersion int, idempotencyKey string) (*types.Incident, bool, error)
}

// AcceleratorReportOperatorBackend is an optional read-only extension for
// the versioned accelerator observation store. Keeping it separate prevents
// an older controller from returning an empty success response when it cannot
// actually retain or expose the preflight evidence.
type AcceleratorReportOperatorBackend interface {
	AcceleratorReports(ctx context.Context, node string) ([]*types.AgentAcceleratorReport, error)
}

// KeptMachineBackend lists the machines KubeNeuron left running for an
// operator. It is optional for the reason the accelerator reports are: a
// controller that cannot list them answers 503, not an empty list that reads
// as "nothing is billed".
type KeptMachineBackend interface {
	KeptMachines(ctx context.Context) ([]types.KeptIncident, error)
}

// AcceleratorHealthBackend serves the elected leader's last read of every
// accelerator health source.
type AcceleratorHealthBackend interface {
	AcceleratorHealth(ctx context.Context, node string) types.AcceleratorHealthView
}

// RecoveryReportBackend is an optional read-only extension that aggregates
// the incident store into the capacity-owner view of a window. It is separate
// from OperatorBackend for the same reason the accelerator reports are: a
// controller that cannot compute the report must say so with a 503 rather
// than return a plausible-looking empty one — a zero recovery report reads as
// "nothing broke", which is the opposite of "I could not tell you".
type RecoveryReportBackend interface {
	RecoveryReport(ctx context.Context, window time.Duration) (*types.RecoveryReport, error)
}

// OperationsProvider exposes the durable product service.  It remains
// optional so an older/out-of-tree controller fails closed with 503 instead of
// presenting an in-memory-looking candidate, diagnostic, or simulation API.
type OperationsProvider interface {
	Operations() *operations.Manager
}

// OperatorIdentity is the authenticated principal behind an operator API
// request. Actor is empty for the shared static token: the token proves
// possession, not identity, so the caller's self-asserted name is recorded
// with a "token:" prefix instead of being presented as verified.
type OperatorIdentity struct {
	// Actor is the authenticated principal name (e.g.
	// "system:serviceaccount:ops:sre-bot" or an OIDC username). Empty when
	// only the shared static token authenticated the request.
	Actor string
	// Method names the authentication path, e.g. "kubernetes".
	Method string
	// HoldsRoles, set by Kubernetes authentication only, asks the cluster
	// which KubeNeuron roles the identity lacks. Roles are never read from
	// an API request body, and nil holds none.
	HoldsRoles RoleCheck
	// session is set when a panel session, not a bearer credential,
	// authenticated the request. A session carries no roles.
	session bool
}

// RoleCheck reports which of roles an identity lacks. Each role is a
// Kubernetes right of its own, so the answer comes from the cluster at the
// time of the request; an error means the cluster could not be asked, and
// holds no role.
type RoleCheck func(ctx context.Context, roles []string) (missing []string, err error)

// OperatorAuthenticator authenticates one operator API request with a
// per-caller credential and authorizes it for the given verb ("get" for
// reads, "update" for mutations). Implementations return HTTPStatusError to
// select the response status.
type OperatorAuthenticator interface {
	AuthenticateOperator(r *http.Request, verb string) (OperatorIdentity, error)
}

// SubresourceAuthenticator is an OperatorAuthenticator that also authorizes a
// verb on a subresource of the installation's KubeNeuron object, such as
// "get" on "backup". A route that names a subresource refuses every
// per-caller credential when the authenticator cannot check one.
type SubresourceAuthenticator interface {
	AuthenticateOperatorSubresource(r *http.Request, verb, subresource string) (OperatorIdentity, error)
}

// backupSubresource is the subresource of the KubeNeuron object whose "get"
// downloads the workflow-store backup.
const backupSubresource = "backup"

// diagnosticsSubresource is the KubeNeuron subresource whose "get" verb
// allows a Kubernetes identity to read the audit details omitted from an
// ordinary incident response.
const diagnosticsSubresource = "diagnostics"

// DiagnosticsRuleHint names the RBAC rule a Kubernetes identity needs to read
// an incident's details.
const DiagnosticsRuleHint = `get on the subresource kubeneurons/diagnostics of this installation (an RBAC rule in a ClusterRole bound with a ClusterRoleBinding, with apiGroups: ["kubeneuron.io"], resources: ["kubeneurons/diagnostics"], verbs: ["get"])`

// BackupRuleHint names the RBAC rule a Kubernetes identity needs to download
// the workflow-store backup.
const BackupRuleHint = `get on the subresource kubeneurons/backup of this installation (an RBAC rule in a ClusterRole bound with a ClusterRoleBinding, with apiGroups: ["kubeneuron.io"], resources: ["kubeneurons/backup"], verbs: ["get"])`

// OperatorPrincipal is who a Kubernetes credential belongs to, as
// TokenReview said: what a SubjectAccessReview is asked about.
type OperatorPrincipal struct {
	User   string
	UID    string
	Groups []string
	Extra  map[string][]string
}

// PrincipalAuthenticator is the optional extension of an
// OperatorAuthenticator that the panel's token sign-in needs: it reviews a
// token once and authorizes the principal behind it for each request, so the
// controller keeps the principal, not the credential.
type PrincipalAuthenticator interface {
	ReviewOperatorToken(ctx context.Context, token string) (OperatorPrincipal, error)
	AuthorizeOperator(ctx context.Context, principal OperatorPrincipal, verb string) (OperatorIdentity, error)
}

type operatorIdentityContextKey struct{}

// OperatorIdentityFromContext returns the identity installed by requireOperator.
func OperatorIdentityFromContext(ctx context.Context) (OperatorIdentity, bool) {
	identity, ok := ctx.Value(operatorIdentityContextKey{}).(OperatorIdentity)
	return identity, ok
}

const (
	roleExtendedDiagnostics      = "diagnostics-extended"
	roleDisruptionBudgetApprover = "disruption-budget-approver"
)

// requireVerifiedRoles fences operations whose authorization cannot safely be
// delegated to a shared token or a caller-supplied JSON field. A static token
// intentionally carries no principal or roles, while a Kubernetes identity
// holds a role only when the cluster grants it the role's own right. The
// caller needs every role.
//
// A panel session never carries roles, so it is told which kubeneuronctl
// command does the same with the caller's own token. A refusal for missing
// roles names, after what (the request, for a person), every role missing
// at once and nothing the token does hold.
func (s *Server) requireVerifiedRoles(w http.ResponseWriter, r *http.Request, command, what string, roles ...string) bool {
	identity, ok := OperatorIdentityFromContext(r.Context())
	if ok && identity.session {
		writeAPIError(w, "This action needs your own Kubernetes token. Run it with kubeneuronctl: "+command, http.StatusForbidden)
		return false
	}
	required := make([]string, 0, len(roles))
	for _, role := range roles {
		role = strings.TrimSpace(role)
		if role == "" {
			writeAPIError(w, "a verified identity with the required role is required", http.StatusForbidden)
			return false
		}
		required = append(required, role)
	}
	if !ok || identity.Actor == "" {
		refuseRoles(w, what, required, nil)
		return false
	}
	missing := required
	if identity.HoldsRoles != nil {
		var err error
		missing, err = identity.HoldsRoles(r.Context(), required)
		if err != nil {
			// A role the cluster could not be asked about is not held.
			status := http.StatusServiceUnavailable
			var statusErr HTTPStatusError
			if errors.As(err, &statusErr) {
				status = statusErr.HTTPStatus()
			}
			writeAPIError(w, RoleCheckUnavailable, status)
			return false
		}
	}
	if len(missing) > 0 {
		refuseRoles(w, what, required, missing)
		return false
	}
	return true
}

// RoleCheckUnavailable answers a request needing roles when the cluster could
// not be asked about them. It is fixed text: nothing from the API server.
const RoleCheckUnavailable = "KubeNeuron could not ask the cluster whether this token holds the required roles, so the request was refused. Try again."

// RefusalHeader marks a 403 whose body is a whole explanation for a person,
// so a client shows it as it is.
const (
	RefusalHeader      = "KubeNeuron-Refusal"
	RefusalRoles       = "roles"
	RefusalObjectRight = "object-right"
)

// ObjectRightRefused is an authenticator's answer when the access review on
// the installation's KubeNeuron object refuses verb. It carries nothing about
// the caller, so the refusal written from it cannot name them.
type ObjectRightRefused struct {
	Verb         string
	Installation string
}

func (e ObjectRightRefused) Error() string {
	return "the access review refused " + e.Verb + " on kubeneurons/" + e.Installation
}
func (ObjectRightRefused) HTTPStatus() int { return http.StatusForbidden }

// refuseOperatorAuthentication answers a failed operator authentication with
// status: a refused right on the KubeNeuron object is explained, anything else
// gets the one fixed body.
func refuseOperatorAuthentication(w http.ResponseWriter, err error, status int) {
	refuseOperator(w, err, status, "operator authentication failed")
}

// refuseOperator explains a refused right on the KubeNeuron object and answers
// anything else with fixed.
func refuseOperator(w http.ResponseWriter, err error, status int, fixed string) {
	if refused := (ObjectRightRefused{}); status == http.StatusForbidden && errors.As(err, &refused) {
		w.Header().Set(RefusalHeader, RefusalObjectRight)
		writeAPIError(w, ObjectRightRefusal(refused.Verb, refused.Installation), status)
		return
	}
	writeAPIError(w, fixed, status)
}

// ObjectRightRefusal explains a refusal for a missing right on the
// installation's KubeNeuron object: the verb the route needs and the rule
// that grants it.
func ObjectRightRefusal(verb, installation string) string {
	refusal := `operator authorization failed: this request needs ` + verb + ` on the KubeNeuron object ` + installation +
		` (an RBAC rule in a ClusterRole bound with a ClusterRoleBinding, with apiGroups: ["kubeneuron.io"], resources: ["kubeneurons"], resourceNames: ["` +
		installation + `"], verbs: ["` + verb + `"])`
	if verb == "update" {
		refusal += ". update on the object is also the Kubernetes right to change the object itself."
	}
	return refusal
}

// RolesDocs is the section of the documentation that explains the
// KubeNeuron roles; a role refusal points to it.
const RolesDocs = "docs/operations.md#roles-for-extended-health-checks-and-autonomy-approvals"

// refuseRoles answers a request whose credential lacks roles. It names only
// the roles the request needs: never a group the token holds, nor its user.
func refuseRoles(w http.ResponseWriter, what string, required, missing []string) {
	w.Header().Set(RefusalHeader, RefusalRoles)
	writeAPIError(w, RoleRefusal(what, required, missing), http.StatusForbidden)
}

// RoleRefusal explains a refusal of what, which needs the required roles: a
// token lacks the missing ones, or, with none missing, the shared operator token
// was used, which cannot hold roles.
func RoleRefusal(what string, required, missing []string) string {
	noun := "role"
	if len(required) > 1 {
		noun = "roles"
	}
	needs := fmt.Sprintf("%s needs the %s %s", what, noun, quotedList(required))
	if len(missing) == 0 {
		return needs + "; the shared operator token cannot hold roles. Use your own Kubernetes token: see " + RolesDocs
	}
	lacks := quotedList(missing)
	if len(required) == 1 {
		lacks = "it"
	}
	return needs + "; this token lacks " + lacks + ". A role is the right \"use\" on kubeneurons/role-<role> in the API group kubeneuron.io, granted with a ClusterRoleBinding: see " + RolesDocs
}

// quotedList is `"a"`, `"a" and "b"` or `"a", "b" and "c"`.
func quotedList(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = strconv.Quote(value)
	}
	if len(quoted) < 2 {
		return strings.Join(quoted, "")
	}
	return strings.Join(quoted[:len(quoted)-1], ", ") + " and " + quoted[len(quoted)-1]
}

// EnableOperatorAPI attaches the operator routes behind a required bearer
// token. An empty token keeps the API disabled (fail closed).
func (s *Server) EnableOperatorAPI(backend OperatorBackend, token string) {
	s.operator = backend
	s.operatorToken = token
}

// SetOperatorAuthenticator additionally accepts per-caller credentials (e.g.
// Kubernetes TokenReview + SubjectAccessReview). The static token from
// EnableOperatorAPI keeps working as a break-glass path; audit rows then
// record the caller's claim as "token:<name>" rather than a verified actor.
func (s *Server) SetOperatorAuthenticator(authenticator OperatorAuthenticator) {
	s.operatorAuth = authenticator
}

// SetWebhookToken requires the given bearer token on the Alertmanager
// webhook. Empty keeps the webhook open (development only).
func (s *Server) SetWebhookToken(token string) { s.webhookToken = token }

// SetOperatorTokenProvider resolves the operator token per request so a
// rotated Secret takes effect without a controller restart. The provider's
// value wins whenever it is non-empty.
func (s *Server) SetOperatorTokenProvider(fn func() string) { s.operatorTokenFn = fn }

// SetWebhookTokenProvider is SetOperatorTokenProvider for the webhook token.
func (s *Server) SetWebhookTokenProvider(fn func() string) { s.webhookTokenFn = fn }

func (s *Server) currentOperatorToken() string {
	if s.operatorTokenFn != nil {
		if token := s.operatorTokenFn(); token != "" {
			return token
		}
	}
	return s.operatorToken
}

func (s *Server) currentWebhookToken() string {
	if s.webhookTokenFn != nil {
		if token := s.webhookTokenFn(); token != "" {
			return token
		}
	}
	return s.webhookToken
}

// requireOperator fences reads to the leader as well: a standby answers from
// its own process, and its pause, configuration and caches are not the
// leader's. It restores none of the state the replicas share.
func (s *Server) requireOperator(next http.HandlerFunc) http.HandlerFunc {
	return s.requireOperatorVerb("get", s.requireLeader(next).ServeHTTP)
}

// requireOperatorWithoutStore is requireOperator for a read the leader
// answers from memory, which still answers while its store is unusable.
func (s *Server) requireOperatorWithoutStore(next http.HandlerFunc) http.HandlerFunc {
	return s.requireOperatorVerb("get", s.requireLeaderWithoutStore(next).ServeHTTP)
}

func (s *Server) requireOperatorMutation(next http.HandlerFunc) http.HandlerFunc {
	return s.requireOperatorVerb("update", s.requireLeader(next).ServeHTTP)
}

// requireOperationalMutation adds a bounded per-source quota after ordinary
// operator authentication and leader fencing.  Candidate compilation,
// fleet-wide preview, diagnostics, and simulation are intentionally more
// expensive than a normal incident decision; direct Pod access must not turn
// one valid credential into an unbounded parser or inventory-evaluation loop.
func (s *Server) requireOperationalMutation(operation string, limit int, next http.HandlerFunc) http.HandlerFunc {
	return s.requireOperatorMutation(func(w http.ResponseWriter, r *http.Request) {
		if s.operationLimiter != nil {
			allowed, retryAfter := s.operationLimiter.allow(remoteSource(r)+"\x00"+operation, limit)
			if !allowed {
				seconds := int(retryAfter.Seconds())
				if retryAfter%time.Second != 0 {
					seconds++
				}
				if seconds < 1 {
					seconds = 1
				}
				w.Header().Set("Retry-After", strconv.Itoa(seconds))
				writeAPIError(w, "operational request quota exceeded; retry later", http.StatusTooManyRequests)
				return
			}
		}
		next(w, r)
	})
}

// requireBackupAccess admits a backup download: the shared operator token, or
// a Kubernetes identity allowed "get" on the backup subresource. A panel
// session is refused whatever its sign-in, and so is a reader that may only
// get the KubeNeuron object itself.
func (s *Server) requireBackupAccess(next http.HandlerFunc) http.HandlerFunc {
	return s.requireOperatorAccess("get", backupSubresource, s.requireLeader(next).ServeHTTP)
}

// requireDiagnosticsAccess admits a read of an incident's details: the
// shared operator token, or a Kubernetes identity allowed "get" on the
// diagnostics subresource. A panel session is refused whatever its sign-in.
func (s *Server) requireDiagnosticsAccess(next http.HandlerFunc) http.HandlerFunc {
	return s.requireOperatorAccess("get", diagnosticsSubresource, s.requireLeader(next).ServeHTTP)
}

func (s *Server) requireOperatorVerb(verb string, next http.HandlerFunc) http.HandlerFunc {
	return s.requireOperatorAccess(verb, "", next)
}

// requireOperatorAccess authenticates an operator request and authorizes it
// for verb, on subresource of the installation's KubeNeuron object when one
// is named.
func (s *Server) requireOperatorAccess(verb, subresource string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.operator == nil || s.operatorToken == "" {
			writeOperatorAPIDisabled(w)
			return
		}
		source := remoteSource(r)
		var identity OperatorIdentity
		if fromSession, principal, ok := s.sessionIdentity(r); ok {
			switch subresource {
			case backupSubresource:
				writeAPIError(w, "A panel session cannot download the workflow-store backup. Download it with your own Kubernetes token, which needs "+BackupRuleHint+", or with the operator API token: GET /api/v1/backup with the token as a bearer credential.", http.StatusForbidden)
				return
			case diagnosticsSubresource:
				writeAPIError(w, "A panel session cannot read an incident's details. Read them with kubeneuronctl incidents show <id> --details and your own Kubernetes token, which needs "+DiagnosticsRuleHint+", or with the operator API token.", http.StatusForbidden)
				return
			}
			if verb != "get" {
				if status, reason := s.checkSessionMutation(r); status != 0 {
					http.Error(w, reason, status)
					return
				}
			}
			if principal != nil {
				authorized, err := s.authorizePrincipal(r.Context(), *principal, verb)
				if err != nil {
					refuseOperator(w, err, httpStatusOf(err), "operator authorization failed")
					return
				}
				// A session holds no role: a role needs the caller's own
				// token.
				authorized.HoldsRoles = nil
				fromSession = authorized
			}
			fromSession.session = true
			next(w, r.WithContext(context.WithValue(r.Context(), operatorIdentityContextKey{}, fromSession)))
			return
		}
		switch {
		case bearerMatches(r, s.currentOperatorToken()):
			identity = OperatorIdentity{Method: "static-token"}
		case s.operatorAuth != nil:
			// Authenticate before consulting the per-source-IP throttle: a valid
			// SAR-token operator must never be locked out because other clients
			// behind the same shared egress IP (NAT / load balancer) exhausted the
			// failure budget during an incident. Only a *failed* authentication
			// feeds and is gated by the limiter, so online brute force is still
			// throttled while known principals keep working.
			//
			// But full verification is expensive (a TokenReview round-trip). A
			// blocked source replaying the SAME already-proven-bad credential must
			// not force a fresh TokenReview every time, or the failure limiter is
			// cosmetic. Short-circuit that exact case from a short-TTL negative
			// cache. A *different* credential from the same source is not in the
			// cache and is still verified, so a valid principal behind a shared NAT
			// keeps working.
			// The negative cache short-circuits a REPEATED bad credential, and
			// that is all it can do — an attacker guessing tokens presents a
			// novel one every time, so nothing it sends is ever in the cache
			// and every attempt still costs a full TokenReview against the
			// kube-apiserver. Against the one attacker this limiter exists for,
			// the cache is not the throttle; the concurrency bound below is.
			//
			// Bounding rather than rejecting outright keeps the property the
			// comment above argues for: a valid principal behind a shared NAT
			// egress still authenticates, it just queues behind at most a few
			// verifications instead of amplifying into the apiserver.
			credKey := s.negativeAuth.hash(bearerCredential(r))
			select {
			case s.operatorAuthSlots <- struct{}{}:
				defer func() { <-s.operatorAuthSlots }()
			default:
				metrics.AuthFailures.WithLabelValues("operator").Inc()
				w.Header().Set("Retry-After", "1")
				writeAPIError(w, "too many authentications in flight; try again", http.StatusServiceUnavailable)
				return
			}
			if s.authLimiter.blocked(source) && s.negativeAuth.seen(credKey) {
				metrics.AuthFailures.WithLabelValues("operator").Inc()
				writeAPIError(w, TooManyFailedAuthentications, http.StatusTooManyRequests)
				return
			}
			// Bounded, like the agent path. Without it a wedged apiserver holds
			// operator requests open for as long as the client will wait —
			// including the panel's, and including the requests an operator
			// makes to find out what is wrong.
			authCtx, cancel := context.WithTimeout(r.Context(), agentAuthenticationTimeout)
			authenticated, err := s.authenticateOperatorAccess(r.WithContext(authCtx), verb, subresource)
			cancel()
			if err != nil {
				status := http.StatusUnauthorized
				var statusErr HTTPStatusError
				if errors.As(err, &statusErr) {
					status = statusErr.HTTPStatus()
				}
				if status == http.StatusUnauthorized || status == http.StatusForbidden {
					s.authLimiter.record(source)
					s.negativeAuth.remember(credKey)
					metrics.AuthFailures.WithLabelValues("operator").Inc()
					slog.Warn("operator authentication failed", "remote", source, "status", status)
				}
				if s.authLimiter.blocked(source) {
					writeAPIError(w, TooManyFailedAuthentications, http.StatusTooManyRequests)
					return
				}
				if status == http.StatusUnauthorized {
					w.Header().Set("WWW-Authenticate", `Bearer realm="kubeneuron-operator"`)
				}
				if status == http.StatusForbidden && subresource == backupSubresource {
					writeAPIError(w, "operator authorization failed: downloading the workflow-store backup needs "+BackupRuleHint, status)
					return
				}
				if status == http.StatusForbidden && subresource == diagnosticsSubresource {
					writeAPIError(w, "operator authorization failed: reading an incident's details needs "+DiagnosticsRuleHint, status)
					return
				}
				refuseOperatorAuthentication(w, err, status)
				return
			}
			identity = authenticated
		case s.authLimiter.blocked(source):
			writeAPIError(w, TooManyFailedAuthentications, http.StatusTooManyRequests)
			return
		default:
			s.authLimiter.record(source)
			metrics.AuthFailures.WithLabelValues("operator").Inc()
			slog.Warn("operator authentication failed", "remote", source)
			w.Header().Set("WWW-Authenticate", `Bearer realm="kubeneuron-operator"`)
			writeAPIError(w, "operator authentication failed", http.StatusUnauthorized)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), operatorIdentityContextKey{}, identity)))
	}
}

// authenticateOperatorAccess runs the per-caller authentication for verb, on
// subresource when one is named. An authenticator that cannot check a
// subresource admits nobody to it.
func (s *Server) authenticateOperatorAccess(r *http.Request, verb, subresource string) (OperatorIdentity, error) {
	if subresource == "" {
		return s.operatorAuth.AuthenticateOperator(r, verb)
	}
	scoped, ok := s.operatorAuth.(SubresourceAuthenticator)
	if !ok {
		return OperatorIdentity{}, authorizationRefused{}
	}
	return scoped.AuthenticateOperatorSubresource(r, verb, subresource)
}

// authorizationRefused is a 403 for a subresource the authenticator cannot
// check.
type authorizationRefused struct{}

func (authorizationRefused) Error() string {
	return "this credential cannot be authorized for the subresource"
}
func (authorizationRefused) HTTPStatus() int { return http.StatusForbidden }

// resolveActor derives the audited actor. An authenticated principal is
// authoritative and cannot be overridden by the request body; the static
// shared token records the caller's claim as "token:<claim>" so audit
// readers can tell a verified identity from an asserted one.
func (s *Server) resolveActor(r *http.Request, claimed string) (string, error) {
	identity, _ := OperatorIdentityFromContext(r.Context())
	if identity.Actor != "" {
		return identity.Actor, nil
	}
	claimed = strings.TrimSpace(claimed)
	if claimed == "" {
		return "", fmt.Errorf("actor is required with the static operator token")
	}
	return "token:" + claimed, nil
}

func bearerMatches(r *http.Request, token string) bool {
	// An empty configured token matches nothing, ever.
	//
	// ConstantTimeCompare("", "") returns 1, so without this an empty token
	// plus a bare "Authorization: Bearer " header authenticates. Today the
	// enable-gate above rejects an empty s.operatorToken before reaching here,
	// so this is unreachable — but that gate reads the FIELD while this reads
	// currentOperatorToken(), and the day someone aligns the two (a
	// provider-only install whose file has not landed yet) the difference
	// between "disabled" and "open to everyone" would be this line.
	if token == "" {
		return false
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return false
	}
	presented := strings.TrimSpace(strings.TrimPrefix(auth, prefix))
	return subtle.ConstantTimeCompare([]byte(presented), []byte(token)) == 1
}

// routeMux is the part of *http.ServeMux the operator routes need. Tests
// register onto a recorder through it to enumerate every operator route.
type routeMux interface {
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// registerOperatorRoutes wires the operator/UI API onto the public mux.
func (s *Server) registerOperatorRoutes(mux routeMux) {
	mux.HandleFunc("POST /api/v1/login", s.handleLogin)
	mux.HandleFunc("POST /api/v1/session/token", s.handleTokenLogin)
	mux.HandleFunc("POST /api/v1/logout", s.handleLogout)
	mux.HandleFunc("GET /api/v1/session", s.handleSession)
	mux.HandleFunc("GET /api/v1/auth/oidc/login", s.handleOIDCLogin)
	mux.HandleFunc("GET /api/v1/auth/oidc/callback", s.handleOIDCCallback)
	mux.HandleFunc("GET /api/v1/incidents", s.requireOperator(s.handleListIncidents))
	mux.HandleFunc("GET /api/v1/incidents/{id}", s.requireOperator(s.handleIncidentDetail))
	mux.HandleFunc("GET /api/v1/incidents/{id}/diagnostics", s.requireDiagnosticsAccess(s.handleIncidentDiagnostics))
	mux.HandleFunc("POST /api/v1/incidents", s.requireOperatorMutation(s.handleManualIncident))
	mux.HandleFunc("POST /api/v1/incidents/{id}/approve", s.requireOperatorMutation(s.handleDecision(types.ApprovalApproved)))
	mux.HandleFunc("POST /api/v1/incidents/{id}/reject", s.requireOperatorMutation(s.handleDecision(types.ApprovalRejected)))
	mux.HandleFunc("GET /api/v1/incidents/{id}/impact-preview", s.requireOperator(s.handleImpactPreview))
	mux.HandleFunc("POST /api/v1/incidents/{id}/impact-preview/recompute", s.requireOperationalMutation("impact-recompute", 30, s.handleRecomputeImpactPreview))
	mux.HandleFunc("POST /api/v1/incidents/{id}/acknowledge", s.requireOperatorMutation(s.handleAcknowledge))
	mux.HandleFunc("POST /api/v1/incidents/{id}/resolve", s.requireOperatorMutation(s.handleResolve))
	mux.HandleFunc("GET /api/v1/readiness", s.requireOperator(s.handleFleetReadiness))
	mux.HandleFunc("GET /api/v1/audit-events", s.requireOperator(s.handleListOperationalAuditEvents))
	mux.HandleFunc("GET /api/v1/inventory-summary", s.requireOperator(s.handleInventorySummary))
	mux.HandleFunc("GET /api/v1/nodes", s.requireOperator(s.handleListNodes))
	mux.HandleFunc("GET /api/v1/nodes/{node}", s.requireOperator(s.handleGetNode))
	mux.HandleFunc("GET /api/v1/nodes/{node}/readiness", s.requireOperator(s.handleNodeReadiness))
	mux.HandleFunc("GET /api/v1/nodes/{node}/evidence", s.requireOperator(s.handleNodeEvidence))
	mux.HandleFunc("GET /api/v1/nodes/{node}/health-checks", s.requireOperator(s.handleListNodeHealthChecks))
	mux.HandleFunc("GET /api/v1/nodes/{node}/accelerators", s.requireOperator(s.handleAcceleratorReports))
	mux.HandleFunc("GET "+types.PoolAvailabilityPath, s.requireOperator(s.handlePoolAvailability))
	mux.HandleFunc("GET "+types.AcceleratorHealthPath, s.requireOperator(s.handleAcceleratorHealth))
	mux.HandleFunc("GET /api/v1/nodes/{node}/runtime-contract", s.requireOperator(s.handleNodeRuntimeContract))
	mux.HandleFunc("GET /api/v1/nodes/{node}/topology", s.requireOperator(s.handleNodeTopology))
	mux.HandleFunc("GET /api/v1/runtime-contracts/coverage", s.requireOperator(s.handleFleetRuntimeContractCoverage))
	// Runtime contract qualifications are evidence-only: create, list, get,
	// and observe. No approve/promote/delete/apply/enable route exists here
	// on purpose; see runtime_contract_qualification.go.
	mux.HandleFunc("POST /api/v1/runtime-contract-qualifications", s.requireOperationalMutation("runtime-contract-qualification", 20, s.handleCreateRuntimeContractQualification))
	mux.HandleFunc("GET /api/v1/runtime-contract-qualifications", s.requireOperator(s.handleListRuntimeContractQualifications))
	mux.HandleFunc("GET /api/v1/runtime-contract-qualifications/{id}", s.requireOperator(s.handleGetRuntimeContractQualification))
	mux.HandleFunc("POST /api/v1/runtime-contract-qualifications/{id}/observe", s.requireOperationalMutation("runtime-contract-qualification-observe", 30, s.handleObserveRuntimeContractQualification))
	mux.HandleFunc("POST /api/v1/candidates", s.requireOperationalMutation("candidate-upload", 20, s.handleCreateCandidate))
	mux.HandleFunc("GET /api/v1/candidates", s.requireOperator(s.handleListCandidates))
	mux.HandleFunc("GET /api/v1/candidates/{id}", s.requireOperator(s.handleGetCandidate))
	mux.HandleFunc("DELETE /api/v1/candidates/{id}", s.requireOperationalMutation("candidate-revoke", 60, s.handleRevokeCandidate))
	mux.HandleFunc("POST /api/v1/candidates/{id}/preview", s.requireOperationalMutation("candidate-preview", 20, s.handleCreatePreview))
	mux.HandleFunc("GET /api/v1/candidates/{id}/preview", s.requireOperator(s.handleGetCandidatePreview))
	mux.HandleFunc("GET /api/v1/previews", s.requireOperator(s.handleListPreviews))
	mux.HandleFunc("GET /api/v1/previews/{id}", s.requireOperator(s.handleGetPreview))
	mux.HandleFunc("POST /api/v1/health-checks", s.requireOperationalMutation("health-check", 30, s.handleCreateHealthCheck))
	mux.HandleFunc("GET /api/v1/health-checks", s.requireOperator(s.handleListHealthChecks))
	mux.HandleFunc("GET /api/v1/health-checks/{id}", s.requireOperator(s.handleGetHealthCheck))
	mux.HandleFunc("POST /api/v1/health-checks/{id}/cancel", s.requireOperationalMutation("health-check-cancel", 60, s.handleCancelHealthCheck))
	mux.HandleFunc("POST /api/v1/simulations", s.requireOperationalMutation("simulation", 30, s.handleCreateSimulation))
	mux.HandleFunc("GET /api/v1/simulations", s.requireOperator(s.handleListSimulations))
	mux.HandleFunc("GET /api/v1/simulations/{id}", s.requireOperator(s.handleGetSimulation))
	mux.HandleFunc("POST /api/v1/incidents/from-simulation", s.requireOperationalMutation("incident-from-simulation", 30, s.handleCreateIncidentFromSimulation))
	mux.HandleFunc("POST /api/v1/autonomy/plans", s.requireOperationalMutation("autonomy-plan", 20, s.handleCreateAutonomyPlan))
	mux.HandleFunc("GET /api/v1/autonomy/plans", s.requireOperator(s.handleListAutonomyPlans))
	mux.HandleFunc("GET /api/v1/autonomy/plans/{id}", s.requireOperator(s.handleGetAutonomyPlan))
	mux.HandleFunc("GET /api/v1/autonomy/plans/{id}/rollout", s.requireOperator(s.handleGetAutonomyRollout))
	mux.HandleFunc("POST /api/v1/autonomy/plans/{id}/simulation", s.requireOperationalMutation("autonomy-simulation", 30, s.handleAttachAutonomySimulation))
	mux.HandleFunc("POST /api/v1/autonomy/plans/{id}/approve", s.requireOperationalMutation("autonomy-approve", 60, s.handleApproveAutonomyPlan))
	mux.HandleFunc("POST /api/v1/autonomy/plans/{id}/pause", s.requireOperationalMutation("autonomy-pause", 60, s.handlePauseAutonomyPlan))
	mux.HandleFunc("POST /api/v1/autonomy/plans/{id}/resume", s.requireOperationalMutation("autonomy-resume", 60, s.handleResumeAutonomyPlan))
	mux.HandleFunc("POST /api/v1/autonomy/plans/{id}/rollback", s.requireOperationalMutation("autonomy-rollback", 60, s.handleRollbackAutonomyPlan))
	mux.HandleFunc("GET /api/v1/report/recovery", s.requireOperator(s.handleRecoveryReport))
	mux.HandleFunc("GET /api/v1/targets", s.requireOperator(s.handleTargets))
	mux.HandleFunc("GET /api/v1/runtime-config", s.requireOperatorWithoutStore(s.handleRuntimeConfig))
	mux.HandleFunc("GET "+StoreRetentionPath, s.requireOperator(s.handleStoreRetention))
	mux.HandleFunc("GET "+NotificationDropsPath, s.requireOperator(s.handleNotificationDrops))
	mux.HandleFunc("GET "+ProviderHoldsPath, s.requireOperator(s.handleProviderHolds))
	mux.HandleFunc("GET /api/v1/version", s.requireOperatorWithoutStore(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{"version": s.controllerVersion})
	}))
	mux.HandleFunc("GET /api/v1/pause", s.requireOperatorWithoutStore(s.handleGetPause))
	mux.HandleFunc("POST /api/v1/pause", s.requireOperatorMutation(s.handleSetPause(true)))
	mux.HandleFunc("DELETE /api/v1/pause", s.requireOperatorMutation(s.handleSetPause(false)))
	if s.backupStore != nil {
		mux.HandleFunc("GET /api/v1/backup", s.requireBackupAccess(s.handleBackup))
	}
}

// backupWriteIdle bounds a backup download by its progress instead of its
// length: each chunk of backupChunk bytes must be sent within it. The public
// server's write timeout counts from the request, so it also counted the
// snapshot and cut off any store too large to snapshot and send within it.
const (
	backupWriteIdle = 30 * time.Second
	backupChunk     = 256 << 10
)

// handleBackup streams a transactionally consistent snapshot of the workflow
// store. The snapshot is produced with VACUUM INTO next to the live database
// (same volume, so no cross-device copies) and removed after streaming; the
// distroless controller image needs no sqlite3 binary for this. One backup
// runs at a time, so the volume holds at most one extra copy.
func (s *Server) handleBackup(w http.ResponseWriter, r *http.Request) {
	select {
	case s.backupSlot <- struct{}{}:
		defer func() { <-s.backupSlot }()
	default:
		w.Header().Set("Retry-After", "30")
		writeAPIError(w, "another backup is in progress; retry later", http.StatusServiceUnavailable)
		return
	}
	// The snapshot sends nothing, so it has no write deadline: it ends when
	// it is done, when the client goes away, or when the controller stops.
	deadline := &backupDeadline{rc: http.NewResponseController(w), served: r.Context().Value(http.ServerContextKey) != nil}
	deadline.set(time.Time{})
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if s.backupStop != nil {
		defer context.AfterFunc(s.backupStop, cancel)()
	}

	// A copy left by a controller that was killed during a snapshot, with the
	// rollback journal SQLite keeps beside the copy while it writes it: none
	// is in progress, this request holds the slot.
	for _, pattern := range []string{".backup-*.db", ".backup-*.db-journal"} {
		stale, _ := filepath.Glob(filepath.Join(s.backupDir, pattern))
		for _, path := range stale {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				slog.Warn("removing a stale backup temp file failed", "path", path, "err", err)
			}
		}
	}
	started := time.Now()
	stamp := started.UTC().Format("20060102T150405Z")
	tmpPath := filepath.Join(s.backupDir, fmt.Sprintf(".backup-%s-%d.db", stamp, os.Getpid()))
	defer func() {
		if err := os.Remove(tmpPath); err != nil && !os.IsNotExist(err) {
			// The next backup removes it; until then it only costs space.
			slog.Warn("removing backup temp file failed", "path", tmpPath, "err", err)
		}
	}()
	if err := s.backupStore.BackupTo(ctx, tmpPath); err != nil {
		writeOwnError(w, fmt.Errorf("backup failed: %w", err), http.StatusInternalServerError, "backup failed")
		return
	}
	// No copy leaves the controller unless the audit says who took it.
	if err := s.recordBackupDownload(ctx, r, started); err != nil {
		slog.Warn("recording the backup download in the audit failed", "err", err)
		writeAPIError(w, "backup failed: the download could not be recorded in the audit", http.StatusInternalServerError)
		return
	}
	if s.backupTaken != nil {
		s.backupTaken(ctx)
	}
	f, err := os.Open(tmpPath)
	if err != nil {
		writeOwnError(w, fmt.Errorf("backup failed: %w", err), http.StatusInternalServerError, "backup failed")
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		writeOwnError(w, fmt.Errorf("backup failed: %w", err), http.StatusInternalServerError, "backup failed")
		return
	}
	// The open file stays readable without its name, and nothing is left
	// behind should the controller stop during the download.
	_ = os.Remove(tmpPath)
	snapshot := time.Since(started)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", "kubeneuron-"+stamp+".db"))
	sent, err := s.sendBackup(ctx, deadline, w, f)
	if err != nil {
		slog.Warn("streaming backup interrupted", "err", err, "sent_bytes", sent, "size_bytes", info.Size())
		return
	}
	slog.Info("backup sent", "size_bytes", info.Size(),
		"snapshot", snapshot.Round(time.Millisecond).String(),
		"download", (time.Since(started) - snapshot).Round(time.Millisecond).String())
}

// recordBackupDownload appends who downloads the backup, and when, to the
// operational audit, under a resource of its own.
func (s *Server) recordBackupDownload(ctx context.Context, r *http.Request, at time.Time) error {
	identity, _ := OperatorIdentityFromContext(r.Context())
	actor := identity.Actor
	if actor == "" {
		actor = backupTokenActor
	}
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	return s.backupStore.AppendOperationalAudit(ctx, &types.OperationalAuditEvent{
		Kind:       types.ResourceWorkflowStoreBackup,
		ResourceID: "backup-" + at.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(raw),
		Time:       at.UTC(),
		Actor:      actor,
		Action:     "download",
		Params:     map[string]string{"method": identity.Method},
	})
}

// backupTokenActor is the audited actor of a backup downloaded with the
// shared operator token, which names nobody.
const backupTokenActor = "operator-api-token"

// backupDeadline sets the write deadlines of one backup. A writer that hides
// them, as a middleware's wrapper without Unwrap does, leaves the server's
// write timeout on the whole backup, so a large store's backup is cut off
// again; the first failure in a request is logged. A writer outside a
// server, as in tests, has no deadlines to set.
type backupDeadline struct {
	rc     *http.ResponseController
	served bool
	warned bool
}

func (d *backupDeadline) set(deadline time.Time) {
	if err := d.rc.SetWriteDeadline(deadline); err != nil && d.served && !d.warned {
		d.warned = true
		slog.Warn("setting the backup write deadline failed", "err", err)
	}
}

// sendBackup copies the snapshot to the client a chunk at a time, each
// under a deadline of its own, and stops when ctx ends.
func (s *Server) sendBackup(ctx context.Context, deadline *backupDeadline, w io.Writer, snapshot io.Reader) (int64, error) {
	buf := make([]byte, backupChunk)
	var sent int64
	for {
		if err := ctx.Err(); err != nil {
			return sent, err
		}
		n, readErr := snapshot.Read(buf)
		if n > 0 {
			deadline.set(time.Now().Add(s.backupIdle))
			written, err := w.Write(buf[:n])
			sent += int64(written)
			if err != nil {
				return sent, err
			}
		}
		if readErr == io.EOF {
			return sent, nil
		}
		if readErr != nil {
			return sent, readErr
		}
	}
}

// maxStateFilter caps the ?state= list. See the comment at its use.
const maxStateFilter = 32

// incidentStateNames lists the incident states for a refusal.
func incidentStateNames() string {
	names := make([]string, 0, len(types.IncidentStates()))
	for _, state := range types.IncidentStates() {
		names = append(names, string(state))
	}
	return strings.Join(names, ", ")
}

func (s *Server) handleListIncidents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if v := q.Get("kept_machines"); v != "" {
		if kept, err := strconv.ParseBool(v); err != nil {
			writeAPIError(w, "bad kept_machines", http.StatusBadRequest)
			return
		} else if kept {
			for key := range q {
				if key != "kept_machines" {
					writeAPIError(w, "kept_machines cannot be combined with other filters", http.StatusBadRequest)
					return
				}
			}
			s.listKeptMachines(w, r)
			return
		}
	}
	var states []string
	if v := strings.TrimSpace(q.Get("state")); v != "" {
		states = strings.Split(v, ",")
		// Every element becomes one SQL placeholder. PostgreSQL's extended
		// protocol refuses a statement past 65535 of them and SQLite's limit is
		// lower, so an unbounded list turns one authenticated GET into a 500.
		// There are ten incident states; anything beyond a generous multiple
		// of that is a mistake or an attempt.
		if len(states) > maxStateFilter {
			writeAPIError(w, "too many state values", http.StatusBadRequest)
			return
		}
		// The store matches a state exactly, so a padded, lower-case or
		// unknown state used to give an empty list.
		allowed := types.IncidentStates()
		for i, state := range states {
			state = strings.TrimSpace(state)
			known, ok := operations.MatchListState(allowed, state)
			if !ok {
				writeAPIError(w, fmt.Sprintf("state %q is not an incident state: send one or more of %s, separated by commas", state, incidentStateNames()), http.StatusBadRequest)
				return
			}
			states[i] = string(known)
		}
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeAPIError(w, "bad limit", http.StatusBadRequest)
			return
		}
		limit = n
	}
	incidents, err := s.operator.ListIncidents(r.Context(), states, strings.TrimSpace(q.Get("node")), limit)
	if err != nil {
		slog.Error("listing incidents failed", "err", err)
		writeAPIError(w, "listing incidents failed; the controller log has the error", http.StatusInternalServerError)
		return
	}
	rows := make([]incidentRow, len(incidents))
	for i, inc := range incidents {
		rows[i] = incidentRow{Incident: types.WithholdRecordDetails(inc), RemoveFirstHeld: types.RemoveFirstHeld(inc),
			ObservedLifetimeCount: detect.ObservedLifetimeCount(inc)}
	}
	writeJSON(w, rows)
}

// incidentRow is one incident of the list. RemoveFirstHeld is the line
// kubeneuronctl status prints for a remove-first replacement that waits;
// absent otherwise. ObservedLifetimeCount marks an incident that only records
// a lifetime count of errors, which the panel's overview, as kubeneuronctl
// status, does not count as active; absent otherwise.
type incidentRow struct {
	*types.Incident
	RemoveFirstHeld       string `json:"remove_first_held,omitempty"`
	ObservedLifetimeCount bool   `json:"observed_lifetime_count,omitempty"`
}

// IncidentDetail is the incident plus its full audit trail. ImpactPreviewDigest
// is the digest of the current round's newest impact preview when one
// exists; absent otherwise. ImpactPreviewUnavailable is
// set when that preview could not be computed. Decision is the human
// decision recorded on the current round, when there is one, and
// DecisionImpactDigest the digest THAT row persisted ("" when the decision
// was not bound to a preview): the two digests agree only when the human
// decided on the preview that is still current.
type IncidentDetail struct {
	ApprovalStep     string     `json:"approval_step,omitempty"`
	ApprovalDeadline *time.Time `json:"approval_deadline,omitempty"`
	// Evidence is the latest evidence block recorded for the incident: fault
	// location, vendor software and network resource. Absent when none was
	// recorded; every row in it that could not be read says unknown.
	Evidence                  *types.IncidentEvidence      `json:"evidence,omitempty"`
	NodeConditions            *types.NodeConditionSnapshot `json:"node_conditions,omitempty"`
	NodeConditionsUnavailable string                       `json:"node_conditions_unavailable,omitempty"`
	AffectedJobsUnavailable   string                       `json:"affected_jobs_unavailable,omitempty"`
	AffectedJobs              []types.AffectedJob          `json:"affected_jobs"`
	RecoveryAvailability      *types.RecoveryAvailability  `json:"recovery_availability,omitempty"`
	Incident                  *types.Incident              `json:"incident"`
	Audit                     []*types.AuditEntry          `json:"audit"`
	ImpactPreviewDigest       string                       `json:"impact_preview_digest,omitempty"`
	ImpactPreviewUnavailable  string                       `json:"impact_preview_unavailable,omitempty"`
	Decision                  string                       `json:"decision,omitempty"`
	DecisionImpactDigest      string                       `json:"decision_impact_digest,omitempty"`
	// DecisionChannel is where the round's decision came from; for a
	// withdrawal, it says why the controller withdrew the round.
	DecisionChannel string `json:"decision_channel,omitempty"`
	// ObserveOnly says, for a class that never starts recovery, why.
	ObserveOnly string `json:"observe_only,omitempty"`
	// SuccessorFacts describe the incident's add-first successor, as
	// kubeneuronctl incidents show prints them. Absent without a successor.
	SuccessorFacts []types.SuccessorFact `json:"successor_facts,omitempty"`
	// CloudSettlement is what to check and the command to run for a halted
	// incident whose cloud operation has no recorded outcome. Absent when the
	// incident owes none.
	CloudSettlement *types.CloudSettlement `json:"cloud_settlement,omitempty"`
	// Replacement names the node that replaced the target, as the replaced
	// line of kubeneuronctl incidents show does. Absent without a verified
	// replacement.
	Replacement string `json:"replacement,omitempty"`
	// RemoveFirstNotice says whether the notice of a remove-first hand-over
	// was sent when the incident had already ended, as the notice line of
	// kubeneuronctl incidents show does. Absent without such a notice.
	RemoveFirstNotice string `json:"remove_first_notice,omitempty"`
}

// Audit entries arrive in insertion order. An unsuccessful read supersedes
// earlier observations, which remain available in the decision history.
//
// A step's rows also have the parameters of the playbook, which can have the
// same names. The controller writes one of the two over them where it reads
// the node, and then the rows outside a step have one as well. So a step's row
// counts only next to such a row, and not when it has both.
func latestNodeConditions(audit []*types.AuditEntry) (*types.NodeConditionSnapshot, string) {
	observed := slices.ContainsFunc(audit, func(e *types.AuditEntry) bool {
		return e != nil && !auditRow(e).StepNamed() && e.Action != "open" &&
			(e.Params["node_conditions"] != "" || e.Params["node_conditions_unavailable"] != "")
	})
	for i := len(audit) - 1; i >= 0; i-- {
		entry := audit[i]
		// The open record contains signal-supplied evidence, not a controller observation.
		if entry == nil || auditRow(entry).Control("open") {
			continue
		}
		_, read := entry.Params["node_conditions"]
		_, failed := entry.Params["node_conditions_unavailable"]
		if auditRow(entry).StepNamed() && (!observed || read && failed) {
			continue
		}
		if reason := entry.Params["node_conditions_unavailable"]; reason != "" {
			return nil, reason
		}
		if raw, ok := entry.Params["node_conditions"]; ok {
			var snap types.NodeConditionSnapshot
			if json.Unmarshal([]byte(raw), &snap) != nil || snap.ObservedAt.IsZero() {
				return nil, "InvalidSnapshot"
			}
			return &snap, ""
		}
	}
	return nil, ""
}

// recordedStartRefusal is the start refusal the controller recorded on the
// row that sent the incident to OBSERVING (see detect.AgentDoesNotStart), ""
// where it recorded none.
func recordedStartRefusal(audit []*types.AuditEntry) string {
	for i := len(audit) - 1; i >= 0; i-- {
		if entry := audit[i]; entry != nil && auditRow(entry).Control("observe-only") {
			return entry.Params[detect.AgentStartRefusalParam]
		}
	}
	return ""
}

// handleIncidentDetail serves the ordinary incident view. It omits audit
// causes and details, including KubeNeuron's own explanations, and masks
// older results that may contain step output or errors.
func (s *Server) handleIncidentDetail(w http.ResponseWriter, r *http.Request) {
	s.serveIncidentDetail(w, r, true)
}

// handleIncidentDiagnostics returns the stored audit entries to a caller
// with diagnostics access. The incident itself still passes through
// types.DiagnosticRecord.
func (s *Server) handleIncidentDiagnostics(w http.ResponseWriter, r *http.Request) {
	s.serveIncidentDetail(w, r, false)
}

func (s *Server) serveIncidentDetail(w http.ResponseWriter, r *http.Request, withhold bool) {
	inc, audit, err := s.operator.IncidentDetail(r.Context(), r.PathValue("id"))
	if err != nil {
		writeAPIError(w, "incident not found", http.StatusNotFound)
		return
	}
	shown := audit
	if withhold {
		inc, shown = types.WithholdRecordDetails(inc), types.WithholdDetails(audit)
	} else {
		inc = types.DiagnosticRecord(inc)
	}
	detail := IncidentDetail{Incident: inc, Audit: shown, RecoveryAvailability: types.RecoveryAvailabilityFromAudit(shown)}
	if recovery := detail.RecoveryAvailability; recovery != nil && recovery.OwnerID != "" {
		owner, _, err := s.operator.IncidentDetail(r.Context(), recovery.OwnerID)
		if err == nil && owner != nil {
			if hint := owner.RepairWaitHint(recovery.Source); hint != "" {
				recovery.Reason += "\n" + hint
			}
		}
	}
	detail.CloudSettlement = inc.PendingCloudSettlement()
	detail.SuccessorFacts = inc.Successor.Facts(time.Now(), detail.CloudSettlement)
	detail.Replacement = types.Replacement(shown)
	detail.RemoveFirstNotice = types.RemoveFirstNotice(inc)
	detail.NodeConditions, detail.NodeConditionsUnavailable = latestNodeConditions(shown)
	detail.Evidence = evidence.Latest(shown)
	if reason, ok := detect.ObserveOnly(inc.Class); ok {
		advice := detect.ObserveOnlyAdvice(inc.Class)
		if why, what, refused := detect.AgentDoesNotStart(recordedStartRefusal(audit)); refused && inc.Class == types.ClassAgentDown {
			reason, advice = why, what
		}
		detail.ObserveOnly = reason + "; no recovery step runs"
		if advice != "" {
			detail.ObserveOnly += ". " + advice
		}
	}
	if reader, ok := s.operator.(interface {
		IncidentTrainingWorkers(context.Context, string) ([]types.TrainingWorker, error)
	}); ok {
		workers, err := reader.IncidentTrainingWorkers(r.Context(), inc.ID)
		if err != nil {
			detail.AffectedJobsUnavailable = "SnapshotReadFailed"
			workers = nil
		}
		detail.AffectedJobs = types.GroupAffectedJobs(workers)
		readyAt := types.VerifiedInfrastructureTime(audit)
		var confirmations map[string]time.Time
		if reader, ok := s.operator.(interface {
			TrainingConfirmations(context.Context, string, time.Time) (map[string]time.Time, error)
		}); ok && readyAt != nil {
			if times, err := reader.TrainingConfirmations(r.Context(), inc.ID, *readyAt); err == nil {
				confirmations = times
			}
		}
		for i := range detail.AffectedJobs {
			job := &detail.AffectedJobs[i]
			job.Recovery.InfrastructureReadyAt = readyAt
			job.Recovery.ProgressStatus = "unknown"
			if job.Owner != nil {
				if at, ok := confirmations[job.Owner.UID]; ok {
					job.Recovery.ProgressStatus = "not_confirmed"
					if !at.IsZero() {
						job.Recovery.ProgressStatus = "confirmed"
						job.Recovery.ProgressConfirmedAt = &at
					}
				}
			}
		}
	}

	if backend, ok := s.operator.(ImpactPreviewBackend); ok && inc.ApprovalEpoch > 0 {
		if preview, err := backend.ImpactPreview(r.Context(), inc.ID, inc.ApprovalEpoch); err == nil && preview != nil {
			detail.ImpactPreviewDigest = preview.Digest
			detail.ImpactPreviewUnavailable = preview.UnavailableReason
		}
	}
	if inc.ApprovalEpoch > 0 {
		var decision *types.Approval
		var readErr error
		if backend, ok := s.operator.(RoundDecisionBackend); ok {
			decision, readErr = backend.RoundDecision(r.Context(), inc.ID, inc.ApprovalEpoch)
		}
		switch {
		case readErr == nil && decision != nil && decision.Decision != "":
			detail.Decision = string(decision.Decision)
			detail.DecisionImpactDigest = decision.ImpactDigest
			detail.DecisionChannel = decision.Channel
		case inc.State == types.StateAwaitingApproval && !errors.Is(readErr, store.ErrNotFound):
			// Existing clients take an omitted decision as permission to offer a vote.
			writeAPIError(w, "could not read the decision for this approval round", http.StatusServiceUnavailable)
			return
		}
	}
	if inc.State == types.StateAwaitingApproval && inc.ApprovalEpoch > 0 {
		if reader, ok := s.operator.(interface {
			PendingApproval(context.Context, *types.Incident, types.ApprovalDecision) (string, time.Time, error)
		}); ok {
			if step, deadline, err := reader.PendingApproval(r.Context(), inc, types.ApprovalDecision(detail.Decision)); err == nil {
				detail.ApprovalStep, detail.ApprovalDeadline = step, &deadline
			}
		}
	}
	writeJSON(w, detail)
}

// handleImpactPreview serves the newest impact preview of one approval round
// (?round=N; the incident's current round by default) as the stored
// impact-preview/v1 document.
func (s *Server) handleImpactPreview(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.operator.(ImpactPreviewBackend)
	if !ok {
		writeAPIError(w, "impact previews are unavailable", http.StatusServiceUnavailable)
		return
	}
	round := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("round")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			writeAPIError(w, "round must be a positive integer", http.StatusBadRequest)
			return
		}
		round = n
	}
	preview, err := backend.ImpactPreview(r.Context(), r.PathValue("id"), round)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, "no impact preview for this round", http.StatusNotFound)
			return
		}
		slog.Warn("reading the impact preview failed", "err", err)
		writeAPIError(w, "impact preview unavailable", http.StatusServiceUnavailable)
		return
	}
	writeImpactPreview(w, preview)
}

// handleRecomputeImpactPreview recomputes the current round's preview. It is
// an operational mutation: operator token with update, leader fencing, a
// per-source quota and a required Idempotency-Key.
func (s *Server) handleRecomputeImpactPreview(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.operator.(ImpactPreviewBackend)
	if !ok {
		writeAPIError(w, "impact previews are unavailable", http.StatusServiceUnavailable)
		return
	}
	key, ok := operationalIdempotencyKey(w, r)
	if !ok {
		return
	}
	// The route used to take a whole DecisionRequest and read only its actor.
	var req struct {
		Actor string `json:"actor,omitempty"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	actor, err := s.resolveActor(r, req.Actor)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	preview, replayed, err := backend.RecomputeImpactPreview(r.Context(), r.PathValue("id"), actor, key)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, "incident not found", http.StatusNotFound)
		case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrOperationalConflict):
			writeOwnError(w, err, http.StatusConflict, "conflicting request")
		default:
			slog.Warn("recomputing the impact preview failed", "err", err)
			writeAPIError(w, "impact preview unavailable", http.StatusServiceUnavailable)
		}
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeImpactPreview(w, preview)
}

// writeImpactPreview writes the stored document itself when there is one, so
// the client reads exactly what was sealed, and the record envelope otherwise.
func writeImpactPreview(w http.ResponseWriter, preview *types.ImpactPreview) {
	if preview == nil {
		writeAPIError(w, "no impact preview", http.StatusNotFound)
		return
	}
	if len(preview.Payload) > 0 {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(preview.Payload)
		return
	}
	writeJSON(w, preview)
}

// ManualIncidentRequest triggers a manual remediation signal. GPUIndex is a
// pointer so that an absent index and index 0 differ.
type ManualIncidentRequest struct {
	Node     string `json:"node"`
	GPUUUID  string `json:"gpu_uuid,omitempty"`
	GPUIndex *int   `json:"gpu_index,omitempty"`
	Class    string `json:"class"`
	Actor    string `json:"actor"`
}

func (s *Server) handleManualIncident(w http.ResponseWriter, r *http.Request) {
	var req ManualIncidentRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Node) == "" || strings.TrimSpace(req.Class) == "" {
		writeAPIError(w, "node and class are required", http.StatusBadRequest)
		return
	}
	// Both become part of the incident's ID, which the panel, notifications
	// and the commands they print carry.
	if len(validation.IsDNS1123Subdomain(req.Node)) != 0 {
		writeAPIError(w, "node is not the name of a Kubernetes node: use a lowercase DNS subdomain", http.StatusBadRequest)
		return
	}
	if err := types.ProblemClass(req.Class).Validate(); err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	actor, err := s.resolveActor(r, req.Actor)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	// The agent trims the UUID before it looks the GPU up, so the server
	// looks it up, and stores it, trimmed too.
	req.GPUUUID = strings.TrimSpace(req.GPUUUID)
	node, status, err := s.manualIncidentNode(r.Context(), req)
	if err != nil {
		writeAPIError(w, err.Error(), status)
		return
	}
	gpuIndex, status, err := manualIncidentGPUIndex(node, req)
	if err != nil {
		writeAPIError(w, err.Error(), status)
		return
	}
	signal := types.Signal{
		Target:   types.Target{Node: req.Node, GPUUUID: req.GPUUUID, GPUIndex: gpuIndex},
		Class:    types.ProblemClass(req.Class),
		Severity: types.SeverityWarning,
		Source:   types.SourceManual,
		Evidence: map[string]string{"actor": actor, "trigger": "manual"},
	}
	// A 202 is a promise that the incident can survive this process. The old
	// in-memory fallback was appropriate only for pre-durable webhook tests;
	// for a human-triggered remediation it could acknowledge work that vanished
	// on a full signal channel or leader restart.
	durable, ok := s.backend.(DurableSignalBackend)
	if !ok {
		writeAPIError(w, "manual incident intake is unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := durable.IngestSignal(r.Context(), signal); err != nil {
		writeAPIError(w, "manual incident persistence unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

// ClusterNodeReader is implemented by an operator backend that can tell
// whether the cluster has a node of a name, from the cluster's own node
// objects rather than the inventory. The inventory records a node without a
// registered agent only while it advertises an accelerator device, so a node
// whose agent never started can be missing from it.
type ClusterNodeReader interface {
	// NodeInCluster reports whether the cluster has the node. A backend that
	// cannot read the cluster's nodes answers false.
	NodeInCluster(ctx context.Context, name string) (bool, error)
}

// manualIncidentNode is the node a manual incident names. It must be a node
// of the cluster that the controller has not marked gone, so that an
// incident is not opened for a node no agent can act on. A node of the
// cluster that is not in the inventory, such as one whose agent never
// started, takes a whole-node incident; it has no GPUs to name. So does a
// node marked gone that has joined the cluster again under its name: the
// mark is cleared only when its agent registers with the new Node's UID, and
// a device the Node advertises does not clear it.
func (s *Server) manualIncidentNode(ctx context.Context, req ManualIncidentRequest) (*types.Node, int, error) {
	node, err := s.operator.Node(ctx, req.Node)
	if errors.Is(err, store.ErrNotFound) {
		return s.manualIncidentClusterNode(ctx, req)
	}
	if err != nil || node == nil {
		return nil, http.StatusServiceUnavailable, fmt.Errorf("node inventory unavailable")
	}
	if node.DeletedAt != nil {
		return s.manualIncidentGoneNode(ctx, req)
	}
	return node, 0, nil
}

// manualIncidentGoneNode is the node of a manual incident that the inventory
// has marked gone: refused unless the cluster has a node of that name again.
func (s *Server) manualIncidentGoneNode(ctx context.Context, req ManualIncidentRequest) (*types.Node, int, error) {
	gone := fmt.Errorf("node %q is gone from the cluster, so no incident is opened for it", req.Node)
	cluster, ok := s.operator.(ClusterNodeReader)
	if !ok {
		return nil, http.StatusBadRequest, gone
	}
	found, err := cluster.NodeInCluster(ctx, req.Node)
	if err != nil {
		return nil, http.StatusServiceUnavailable, fmt.Errorf("node inventory unavailable")
	}
	if !found {
		return nil, http.StatusBadRequest, gone
	}
	return manualIncidentAgentlessNode(req)
}

// manualIncidentClusterNode is the node of a manual incident that the
// inventory does not have, read from the cluster's nodes.
func (s *Server) manualIncidentClusterNode(ctx context.Context, req ManualIncidentRequest) (*types.Node, int, error) {
	cluster, ok := s.operator.(ClusterNodeReader)
	if !ok {
		if req.GPUUUID != "" {
			return nil, http.StatusBadRequest, fmt.Errorf("node %q is not in the inventory, so GPU %q cannot be found on it", req.Node, req.GPUUUID)
		}
		return nil, http.StatusBadRequest, fmt.Errorf("node %q is not in the inventory: send a node from GET /api/v1/nodes", req.Node)
	}
	found, err := cluster.NodeInCluster(ctx, req.Node)
	if err != nil {
		return nil, http.StatusServiceUnavailable, fmt.Errorf("node inventory unavailable")
	}
	if !found {
		return nil, http.StatusBadRequest, fmt.Errorf("node %q is not a node of the cluster, so no incident is opened for it", req.Node)
	}
	return manualIncidentAgentlessNode(req)
}

// manualIncidentAgentlessNode is a node of the cluster without a registered
// agent: it takes a whole-node incident and has no GPU to name.
func manualIncidentAgentlessNode(req ManualIncidentRequest) (*types.Node, int, error) {
	if req.GPUUUID != "" {
		return nil, http.StatusBadRequest, fmt.Errorf("node %q has no registered agent, so GPU %q is not known on it: leave gpu_uuid out for an incident for the whole node", req.Node, req.GPUUUID)
	}
	return &types.Node{Name: req.Node}, 0, nil
}

// manualIncidentGPUIndex is the index of the GPU a manual incident names. A
// GPU is named by its UUID; its index is the one the node's agent last
// reported for that UUID, so every step of the incident reads and acts on the
// same GPU. An index sent with the UUID must be that index, and an index
// without a UUID names no GPU. With neither, the incident is for the whole
// node, at index 0 as before.
func manualIncidentGPUIndex(node *types.Node, req ManualIncidentRequest) (int, int, error) {
	uuid := req.GPUUUID
	if uuid == "" {
		if req.GPUIndex != nil {
			return 0, http.StatusBadRequest, fmt.Errorf("gpu_index needs gpu_uuid: send the UUID of the GPU, with or without its index, or neither for the whole node")
		}
		return 0, 0, nil
	}
	switch index, count := types.RegisteredGPUIndex(node.GPUs, uuid); {
	case count > 1:
		return 0, http.StatusBadRequest, fmt.Errorf("GPU %q appears %d times among the GPUs that the agent of node %q reported, so its index is not known: no incident is opened for that GPU", uuid, count, req.Node)
	case count == 1:
		if req.GPUIndex != nil && *req.GPUIndex != index {
			return 0, http.StatusBadRequest, fmt.Errorf("gpu_index %d is not the index of GPU %q on node %q, which is %d: send %d, or leave gpu_index out", *req.GPUIndex, uuid, req.Node, index, index)
		}
		return index, 0, nil
	}
	return 0, http.StatusBadRequest, fmt.Errorf("GPU %q is not among the GPUs that the agent of node %q reported: send a UUID from GET /api/v1/nodes/%s", uuid, req.Node, req.Node)
}

// DecisionRequest carries the audited actor of an approve/reject/resolve.
type DecisionRequest struct {
	Actor  string `json:"actor"`
	Reason string `json:"reason,omitempty"`
	// ParkEpoch is the approval round the client DISPLAYED when the human
	// decided (Incident.ApprovalEpoch at read time). When set (>0) the
	// decision is refused if a re-park has since minted a newer round, so a
	// click can never be recorded against content the human never saw. Zero
	// (older clients) keeps the bind-to-current behavior.
	ParkEpoch int `json:"park_epoch,omitempty"`
	// ImpactDigest is the digest of the impact preview the client DISPLAYED.
	// When set, an approve is refused if the round's
	// current preview differs; when the policy requires it, an approve
	// without it is refused. Empty keeps the bind-to-round behavior.
	ImpactDigest string `json:"impact_digest,omitempty"`
}

func setTerminalIncidentHeader(w http.ResponseWriter, err error) {
	var terminal *types.TerminalIncidentError
	if errors.As(err, &terminal) {
		w.Header().Set("X-Incident-Terminal-State", string(terminal.State))
	}
}

// versionNotNegative answers 400 for a negative optimistic version or
// approval round and reports whether v may be used. A positive value is the
// one the client read and 0 leaves it out; a negative one is neither, and
// used to be taken as 0.
func versionNotNegative(w http.ResponseWriter, field string, v int) bool {
	if v < 0 {
		writeAPIError(w, fmt.Sprintf("%s must not be negative, got %d: send the value you read, or leave it out for no check", field, v), http.StatusBadRequest)
		return false
	}
	return true
}

func (s *Server) handleDecision(decision types.ApprovalDecision) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req DecisionRequest
		if !decodeStrict(w, r, &req) {
			return
		}
		actor, err := s.resolveActor(r, req.Actor)
		if err != nil {
			writeAPIError(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !versionNotNegative(w, "park_epoch", req.ParkEpoch) {
			return
		}
		if err := s.operator.DecideApproval(r.Context(), r.PathValue("id"), actor, "api", decision, req.ParkEpoch, req.Reason, req.ImpactDigest); err != nil {
			setTerminalIncidentHeader(w, err)
			var decided approval.AlreadyDecided
			var changed approval.ChangedRequest
			var invalid approval.InvalidDecision
			var notRecorded approval.NotRecorded
			switch {
			case errors.As(err, &invalid):
				writeOwnError(w, err, http.StatusBadRequest, "invalid decision")
				return
			case errors.As(err, &notRecorded):
				w.Header().Set(UnavailableHeader, UnavailableDecisionNotRecorded)
				writeAPIError(w, notRecorded.Error(), http.StatusServiceUnavailable)
				return
			case errors.As(err, &decided):
				w.Header().Set("X-Approval-Conflict", "already-decided")
				w.Header().Set("X-Approval-Decision", string(decided.Prior.Decision))
				// Who decided, how and when, so the panel can show the
				// recorded decision. The actor is escaped: a header value
				// carries no arbitrary text.
				w.Header().Set("X-Approval-Actor", url.PathEscape(decided.Prior.Actor))
				w.Header().Set("X-Approval-Channel", url.PathEscape(decided.Prior.Channel))
				if !decided.Prior.At.IsZero() {
					w.Header().Set("X-Approval-Decided-At", decided.Prior.At.UTC().Format(time.RFC3339))
				}
			case errors.As(err, &changed):
				w.Header().Set("X-Approval-Conflict", "request-changed")
			}
			writeOwnError(w, err, http.StatusConflict, "the decision was not recorded")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Server) handleResolve(w http.ResponseWriter, r *http.Request) {
	if backend, ok := s.operator.(IncidentResolutionBackend); ok {
		s.handleIdempotentResolve(w, r, backend)
		return
	}
	var req DecisionRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	actor, err := s.resolveActor(r, req.Actor)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.operator.ResolveIncident(r.Context(), r.PathValue("id"), actor, req.Reason); err != nil {
		writeOwnError(w, err, http.StatusConflict, "the incident was not resolved")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type resolveIncidentRequest struct {
	CloudOperationSettled bool   `json:"cloud_operation_settled,omitempty"`
	Actor                 string `json:"actor"`
	Reason                string `json:"reason,omitempty"`
	ResourceVersion       int    `json:"resource_version,omitempty"`
}

func (s *Server) handleIdempotentResolve(w http.ResponseWriter, r *http.Request, backend IncidentResolutionBackend) {
	key, ok := operationalIdempotencyKey(w, r)
	if !ok {
		return
	}
	var request resolveIncidentRequest
	if !decodeStrict(w, r, &request) {
		return
	}
	actor, err := s.resolveActor(r, request.Actor)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	resolve := backend.ResolveIncidentRequest
	if request.CloudOperationSettled {
		settler, ok := backend.(interface {
			ResolveSettledCloudOperation(context.Context, string, string, string, int, string) (*types.Incident, bool, error)
		})
		if !ok {
			writeAPIError(w, "cloud settlement unavailable", http.StatusNotImplemented)
			return
		}
		resolve = settler.ResolveSettledCloudOperation
	}
	if !versionNotNegative(w, "resource_version", request.ResourceVersion) {
		return
	}
	incident, replayed, err := resolve(r.Context(), r.PathValue("id"), actor, request.Reason, request.ResourceVersion, key)
	if err != nil {
		setTerminalIncidentHeader(w, err)
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, "incident not found", http.StatusNotFound)
		case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrOperationalConflict):
			writeOwnError(w, err, http.StatusConflict, "conflicting request")
		default:
			writeOwnError(w, err, http.StatusBadRequest, "invalid request")
		}
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	// Replays show the current state, including a later resolution of the incident.
	if request.CloudOperationSettled && !incident.State.Terminal() {
		writeOperationalJSON(w, http.StatusOK, struct {
			*types.Incident
			EarlierSuccessorSettled bool `json:"earlier_successor_settled"`
		}{types.WithholdRecordDetails(incident), true})
		return
	}
	writeOperationalJSON(w, http.StatusOK, types.WithholdRecordDetails(incident))
}

type acknowledgeIncidentRequest struct {
	Actor           string `json:"actor"`
	Reason          string `json:"reason,omitempty"`
	ResourceVersion int    `json:"resource_version,omitempty"`
}

func (s *Server) handleAcknowledge(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.operator.(IncidentAcknowledgementBackend)
	if !ok {
		writeAPIError(w, "incident acknowledgement is unavailable", http.StatusServiceUnavailable)
		return
	}
	key, ok := operationalIdempotencyKey(w, r)
	if !ok {
		return
	}
	var request acknowledgeIncidentRequest
	if !decodeStrict(w, r, &request) {
		return
	}
	actor, err := s.resolveActor(r, request.Actor)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !versionNotNegative(w, "resource_version", request.ResourceVersion) {
		return
	}
	incident, replayed, err := backend.AcknowledgeIncident(r.Context(), r.PathValue("id"), actor, request.Reason, request.ResourceVersion, key)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, "incident not found", http.StatusNotFound)
		case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrOperationalConflict):
			writeOwnError(w, err, http.StatusConflict, "conflicting request")
		default:
			writeOwnError(w, err, http.StatusBadRequest, "invalid request")
		}
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeOperationalJSON(w, http.StatusOK, types.WithholdRecordDetails(incident))
}

func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.operator.Nodes(r.Context())
	if err != nil {
		slog.Error("listing nodes failed", "err", err)
		writeAPIError(w, "listing nodes failed; the controller log has the error", http.StatusInternalServerError)
		return
	}
	type nodeRow struct {
		*types.Node
		OutsideAgentSelector bool   `json:"outside_agent_selector,omitempty"`
		AgentStartRefusal    string `json:"agent_start_refusal,omitempty"`
		// AgentReporting is whether the node's agent reported within
		// inventory.AgentFreshness, the bound by which the inventory summary
		// counts reporting nodes, so the panel needs no clock of its own.
		AgentReporting bool `json:"agent_reporting"`
	}
	var outside map[string]bool
	if backend, ok := s.operator.(interface {
		NodesOutsideAgentSelector(context.Context, []*types.Node) map[string]bool
	}); ok {
		outside = backend.NodesOutsideAgentSelector(r.Context(), nodes)
	}
	var refused map[string]string
	if backend, ok := s.operator.(interface {
		NodesAgentStartRefusals(context.Context) map[string]string
	}); ok {
		refused = backend.NodesAgentStartRefusals(r.Context())
	}
	now := time.Now()
	rows := make([]nodeRow, 0, len(nodes))
	for _, node := range nodes {
		rows = append(rows, nodeRow{withoutNodeAddresses(node), outside[node.Name], refused[node.Name], inventory.AgentReporting(node.AgentLastSeen, now)})
	}
	writeJSON(w, rows)
}

func (s *Server) handleGetNode(w http.ResponseWriter, r *http.Request) {
	node, err := s.operator.Node(r.Context(), r.PathValue("node"))
	if err != nil {
		writeAPIError(w, "node not found", http.StatusNotFound)
		return
	}
	writeJSON(w, withoutNodeAddresses(node))
}

// withoutNodeAddresses is a copy of node without the SSH and BMC addresses
// of the bare-metal inventory: the actuators use them, the API does not
// send them.
func withoutNodeAddresses(node *types.Node) *types.Node {
	if node == nil {
		return nil
	}
	out := *node
	out.SSHAddr, out.BMCAddr = "", ""
	return &out
}

// listKeptMachines answers GET /api/v1/incidents?kept_machines=true: one
// entry per incident, with what is known of the machine it keeps.
func (s *Server) listKeptMachines(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.operator.(KeptMachineBackend)
	if !ok {
		writeAPIError(w, "the list of kept machines is unavailable", http.StatusServiceUnavailable)
		return
	}
	kept, err := backend.KeptMachines(r.Context())
	if err != nil {
		slog.Error("listing kept machines failed", "err", err)
		writeAPIError(w, "listing kept machines failed; the controller log has the error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, listOrEmpty(kept))
}

// handleAcceleratorReports exposes persisted current reports only behind the
// operator bearer token. It has no mutation path and a report's capabilities
// remain subject to the server-owned runtime profile gate.
func (s *Server) handleAcceleratorReports(w http.ResponseWriter, r *http.Request) {
	reportsBackend, ok := s.operator.(AcceleratorReportOperatorBackend)
	if !ok {
		writeAPIError(w, "accelerator report visibility unavailable", http.StatusServiceUnavailable)
		return
	}
	reports, err := reportsBackend.AcceleratorReports(r.Context(), r.PathValue("node"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, "node not found", http.StatusNotFound)
			return
		}
		writeAPIError(w, "accelerator report visibility unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, listOrEmpty(reports))
}

// handlePoolAvailability reads the leader's cached assessments. An operator
// request never initiates a cloud check.
func (s *Server) handlePoolAvailability(w http.ResponseWriter, _ *http.Request) {
	backend, ok := s.operator.(interface {
		PoolAvailability() types.PoolAvailabilityView
	})
	if !ok {
		writeAPIError(w, "pool assessments unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, backend.PoolAvailability())
}

// handleAcceleratorHealth serves what the controller last read from every
// accelerator health source. The read is held in the leader's memory.
// ?node= is an exact node name.
func (s *Server) handleAcceleratorHealth(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.operator.(AcceleratorHealthBackend)
	if !ok {
		writeAPIError(w, "accelerator health view unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, backend.AcceleratorHealth(r.Context(), r.URL.Query().Get("node")))
}

const (
	// defaultReportWindow matches `kubeneuronctl report`'s default: a week is
	// the shortest window in which a fleet's weekend behaviour is visible.
	defaultReportWindow = 7 * 24 * time.Hour
	// maxReportWindow rejects windows longer than any retention policy keeps.
	// A year of "no incidents" that is really "no rows" must not be served as
	// an answer. The backend enforces the same bound independently.
	maxReportWindow = 366 * 24 * time.Hour
)

// handleRecoveryReport aggregates the window server-side. The alternative —
// letting the client pull the incident list and add it up — would ship
// thousands of rows to compute six numbers, and would put the definition of
// "recovered" in every client instead of in one place.
func (s *Server) handleRecoveryReport(w http.ResponseWriter, r *http.Request) {
	reportBackend, ok := s.operator.(RecoveryReportBackend)
	if !ok {
		writeAPIError(w, "recovery report unavailable", http.StatusServiceUnavailable)
		return
	}
	window := defaultReportWindow
	if v := strings.TrimSpace(r.URL.Query().Get("window")); v != "" {
		parsed, err := time.ParseDuration(v)
		if err != nil || parsed <= 0 || parsed > maxReportWindow {
			writeAPIError(w, "window must be a positive Go duration no longer than 8784h, e.g. 720h", http.StatusBadRequest)
			return
		}
		window = parsed
	}
	report, err := reportBackend.RecoveryReport(r.Context(), window)
	if err != nil {
		slog.Error("recovery report failed", "err", err)
		writeAPIError(w, "recovery report failed; the controller log has the error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, report)
}

// sdTarget is one Prometheus HTTP service-discovery group.
type sdTarget struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels,omitempty"`
}

// handleTargets serves vmagent/Prometheus http_sd for bare-metal fleets:
// every registered node becomes a dcgm-exporter scrape target. Configure
// vmagent with the operator bearer token (http_sd_configs authorization).
func (s *Server) handleTargets(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.operator.Nodes(r.Context())
	if err != nil {
		slog.Error("listing nodes failed", "err", err)
		writeAPIError(w, "listing nodes failed; the controller log has the error", http.StatusInternalServerError)
		return
	}
	port := strings.TrimSpace(r.URL.Query().Get("port"))
	if port == "" {
		port = "9400" // dcgm-exporter default
	}
	// Atoi used to take 0, a negative or a signed number and any number past
	// 65535, and the scrape targets then named a port no exporter listens on.
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		writeAPIError(w, fmt.Sprintf("port %q is not a TCP port: send a number from 1 to 65535, or leave port out for 9400", port), http.StatusBadRequest)
		return
	}
	port = strconv.FormatUint(n, 10)
	groups := make([]sdTarget, 0, len(nodes))
	for _, n := range nodes {
		groups = append(groups, sdTarget{
			Targets: []string{n.Name + ":" + port},
			Labels: map[string]string{
				"node":                n.Name,
				"kubeneuron_platform": n.Platform,
			},
		})
	}
	writeJSON(w, groups)
}

// StoreOlderReporter is the optional extension that says whether the pause
// includes the controller's own, made because the store is older than the
// one it last used.
type StoreOlderReporter interface {
	PausedForOlderStore() bool
}

// StoreOtherReporter is the optional extension that says whether the pause
// includes the controller's own, made because the store is not the one it
// last used.
type StoreOtherReporter interface {
	PausedForOtherStore() bool
}

// PauseChangeReporter is the optional extension that says who made the last
// change of the global pause and when.
type PauseChangeReporter interface {
	PauseChange() (actor string, at time.Time)
}

// PauseInfo is the body of GET /api/v1/pause.
type PauseInfo struct {
	Paused bool `json:"paused"`
	// StoreOlder says the pause includes the controller's own, made because
	// the store is older than the one it last used.
	StoreOlder bool `json:"store_older,omitempty"`
	// StoreOther says the pause includes the controller's own, made because
	// the store is not the one it last used.
	StoreOther bool `json:"store_other,omitempty"`
	// Actor and ChangedAt say who made the last change of the pause, a pause
	// or a resume, and when. Both are absent before the first change, and
	// Actor is absent after a resume: the audit of the automation pause
	// names who resumed.
	Actor     string     `json:"actor,omitempty"`
	ChangedAt *time.Time `json:"changed_at,omitempty"`
}

func (s *Server) handleGetPause(w http.ResponseWriter, _ *http.Request) {
	body := PauseInfo{Paused: s.operator.Paused()}
	if reporter, ok := s.operator.(StoreOlderReporter); ok && reporter.PausedForOlderStore() {
		body.StoreOlder = true
	}
	if reporter, ok := s.operator.(StoreOtherReporter); ok && reporter.PausedForOtherStore() {
		body.StoreOther = true
	}
	if reporter, ok := s.operator.(PauseChangeReporter); ok {
		if actor, at := reporter.PauseChange(); !at.IsZero() {
			at = at.UTC()
			body.Actor, body.ChangedAt = actor, &at
		}
	}
	writeJSON(w, body)
}

// PauseReasonRecorder is the optional extension that records the operator's
// reason for a pause in the audit row of the change.
type PauseReasonRecorder interface {
	SetPausedWithReason(ctx context.Context, paused bool, actor, reason string) error
}

// ActorHeader carries a path-escaped actor claim on writes.
const ActorHeader = "X-KubeNeuron-Actor"

// AuditActorHeader selects an exact, path-escaped actor on audit reads.
// This actor can differ from the caller.
const AuditActorHeader = "X-KubeNeuron-Audit-Actor"

// ActorFilterHeader confirms that the controller used the header filter.
// Older controllers silently ignore the request header.
const ActorFilterHeader = "X-KubeNeuron-Actor-Filter"

// actorParameter reports whether the value came from the header. Keep the
// query for earlier clients and for a blank header, as on resume.
func actorParameter(r *http.Request, header string) (actor string, fromHeader bool, err error) {
	value, err := url.PathUnescape(r.Header.Get(header))
	if err != nil {
		return "", false, fmt.Errorf("%s is not path-escaped", header)
	}
	if actor := strings.TrimSpace(value); actor != "" {
		return actor, true, nil
	}
	return strings.TrimSpace(r.URL.Query().Get("actor")), false, nil
}

// Only pause, resume and candidate upload have a legacy query actor.
// An explicit pause body wins among claims. resolveActor still gives the
// authenticated identity precedence over any claim.
func (s *Server) resolveRequestActor(r *http.Request, body string) (string, error) {
	if strings.TrimSpace(body) != "" {
		return s.resolveActor(r, body)
	}
	claimed, _, err := actorParameter(r, ActorHeader)
	if err != nil {
		return "", err
	}
	return s.resolveActor(r, claimed)
}

// pauseRequest is the body of POST /api/v1/pause. The route used to take a
// whole DecisionRequest and read only its actor.
type pauseRequest struct {
	Actor  string `json:"actor,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func (s *Server) handleSetPause(paused bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req pauseRequest
		if r.Method == http.MethodPost && !decodeStrict(w, r, &req) {
			return
		}
		actor, err := s.resolveRequestActor(r, req.Actor)
		if err != nil {
			writeAPIError(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Reason != "" {
			recorder, ok := s.operator.(PauseReasonRecorder)
			if !ok {
				writeAPIError(w, "the reason of a pause cannot be recorded here, so automation was not paused: send the pause without reason", http.StatusServiceUnavailable)
				return
			}
			err = recorder.SetPausedWithReason(r.Context(), paused, actor, req.Reason)
		} else {
			err = s.operator.SetPaused(r.Context(), paused, actor)
		}
		if err != nil {
			slog.Error("pausing or resuming automation failed", "paused", paused, "err", err)
			writeAPIError(w, "the pause or resume was not completed, and automation may be paused or not: check it with kubeneuronctl status, then send the request again; the controller log has the error", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func decodeStrict(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxAgentEventBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeJSONDecodeError(w, "bad request", err)
		return false
	}
	if err := ensureJSONEOF(dec); err != nil {
		writeJSONDecodeError(w, "bad request", err)
		return false
	}
	return true
}

// listOrEmpty keeps an empty list a JSON array: a nil slice encodes as null,
// which clients would have to read as "no items" by hand.
func listOrEmpty[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// handleRuntimeConfig reports the identity and coarse shape of the runtime
// configuration currently live in this process — the observable end of the
// config pipeline (operator compiles → ConfigMap → kubelet sync → in-place
// reload). When this digest lags KubeNeuron.status.configDigest, the rollout
// has not landed here yet.
func (s *Server) handleRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	loaded := s.runtimeConfigInfo.Load()
	if loaded == nil {
		writeAPIError(w, "runtime configuration identity not published yet", http.StatusServiceUnavailable)
		return
	}
	info := *loaded
	if reload, ok := s.operator.(interface {
		ConfigReloadFailedAt() (time.Time, bool)
	}); ok {
		if since, failing := reload.ConfigReloadFailedAt(); failing {
			info.ReloadFailedAt = &since
		}
	}
	if reload, ok := s.operator.(interface {
		ConfigReloadPauseSetNotWritten() bool
	}); ok && info.ReloadFailedAt != nil && reload.ConfigReloadPauseSetNotWritten() {
		info.ReloadFailure = ReloadFailurePauseSetNotWritten
	}
	if write, ok := s.operator.(interface {
		PauseSetNotWrittenSince() (time.Time, bool)
	}); ok {
		if since, failing := write.PauseSetNotWrittenSince(); failing {
			info.PauseSetNotWrittenSince = &since
		}
	}
	if reader, ok := s.operator.(interface {
		PublishedConfig(context.Context) (string, time.Time, bool, error)
	}); ok {
		digest, at, configured, err := reader.PublishedConfig(r.Context())
		switch {
		case err != nil:
			slog.Warn("reading the published configuration failed", "err", err)
			info.Published = &PublishedConfigInfo{Error: "published configuration could not be read"}
		case configured:
			info.Published = &PublishedConfigInfo{Digest: digest, At: at}
		}
	}
	writeJSON(w, info)
}

func (s *Server) handleInventorySummary(w http.ResponseWriter, r *http.Request) {
	provider, ok := s.operator.(interface {
		InventorySummary(context.Context) (inventory.Summary, error)
	})
	if !ok {
		writeAPIError(w, "inventory unavailable", http.StatusServiceUnavailable)
		return
	}
	summary, err := provider.InventorySummary(r.Context())
	if err != nil {
		writeAPIError(w, "inventory unavailable", http.StatusServiceUnavailable)
		return
	}
	// diagnosticText is the diagnostic in the words of kubeneuronctl status
	// and the GPUVisibility condition, and unselectedText the line of
	// kubeneuronctl status about nodes outside the agent selector, for the
	// panel. Neither is part of the published summary.
	data := summary.Data()
	if summary.Diagnostic != "" {
		data["diagnosticText"] = inventory.DiagnosticText(summary)
	}
	if summary.UnselectedNodes > 0 {
		data["unselectedText"] = inventory.UnselectedNodesText(summary.UnselectedNodes)
	}
	writeJSON(w, data)
}

func auditRow(e *types.AuditEntry) auditrows.Row {
	return auditrows.Row{From: string(e.FromState), To: string(e.ToState), Actor: e.Actor, Action: e.Action, Result: e.Result, Params: e.Params}
}
