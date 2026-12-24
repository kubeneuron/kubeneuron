// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/config"
	"github.com/kubeneuron/kubeneuron/internal/decision"
	"github.com/kubeneuron/kubeneuron/internal/operations"
	"github.com/kubeneuron/kubeneuron/internal/owntext"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const (
	maxOperationalRequestBytes = 1 << 20
	maxIdempotencyKeyBytes     = 256
)

func (s *Server) operationsManager(w http.ResponseWriter) *operations.Manager {
	provider, ok := s.operator.(OperationsProvider)
	if !ok || provider.Operations() == nil {
		writeAPIError(w, "operational workflows are unavailable", http.StatusServiceUnavailable)
		return nil
	}
	return provider.Operations()
}

func operationalIdempotencyKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		writeAPIError(w, "Idempotency-Key header is required", http.StatusBadRequest)
		return "", false
	}
	if len(key) > maxIdempotencyKeyBytes {
		writeAPIError(w, "Idempotency-Key is too long", http.StatusBadRequest)
		return "", false
	}
	return key, true
}

// operationsError selects the status independently of the origin of the text.
func operationsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, operations.ErrNodeGone):
		writeOwnError(w, err, http.StatusNotFound, operations.ErrNodeGone.Error())
	case errors.Is(err, store.ErrNotFound):
		if !owntext.Is(err) {
			slog.Warn("operator API request failed", "status", http.StatusNotFound, "err", err)
		}
		writeAPIError(w, "resource not found", http.StatusNotFound)
	case errors.Is(err, store.ErrOperationalConflict), errors.Is(err, operations.ErrIdempotencyConflict), errors.Is(err, operations.ErrInvalidState):
		writeOwnError(w, err, http.StatusConflict, "conflicting request")
	case errors.Is(err, operations.ErrIncompleteInventory):
		writeOwnError(w, err, http.StatusUnprocessableEntity, "inventory snapshot is incomplete or stale")
	case errors.Is(err, operations.ErrUnavailable):
		writeOwnError(w, err, http.StatusServiceUnavailable, "operational workflows are unavailable")
	default:
		writeOwnError(w, err, http.StatusBadRequest, "invalid request")
	}
}

// writeOwnError sends err's text when owntext.Is says KubeNeuron wrote it
// all, and otherwise fixed, with err in the controller log.
func writeOwnError(w http.ResponseWriter, err error, status int, fixed string) {
	if owntext.Is(err) {
		writeAPIError(w, refusalText(err), status)
		return
	}
	slog.Warn("operator API request failed", "status", status, "err", err)
	writeAPIError(w, fixed+"; the controller log has the error", status)
}

func (s *Server) handleFleetReadiness(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	filter, err := readinessFilterFromRequest(r)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	items, nextNode, err := manager.FleetReadinessPage(r.Context(), filter)
	if err != nil {
		operationsError(w, err)
		return
	}
	response := map[string]any{"items": listOrEmpty(items), "evaluator_version": decision.EvaluatorVersion}
	if nextNode != "" {
		response["next_cursor"] = encodeReadinessCursor(nextNode)
	}
	writeJSON(w, response)
}

func (s *Server) handleNodeReadiness(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	item, err := manager.NodeReadinessWithTopology(r.Context(), r.PathValue("node"))
	if err != nil {
		operationsError(w, err)
		return
	}
	writeJSON(w, item)
}

// handleNodeTopology serves one live, read-only device topology
// classification (topology-classification/v1). It is a GET on the existing
// operator listener behind the same operator authorization as readiness; it
// never writes and never changes what the controller admits.
func (s *Server) handleNodeTopology(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	item, err := manager.NodeTopology(r.Context(), r.PathValue("node"))
	if err != nil {
		operationsError(w, err)
		return
	}
	writeJSON(w, item)
}

func (s *Server) handleNodeEvidence(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	item, err := manager.NodeReadiness(r.Context(), r.PathValue("node"))
	if err != nil {
		operationsError(w, err)
		return
	}
	writeJSON(w, map[string]any{
		"node": item.Node, "evidence_refs": item.Decision.EvidenceRefs,
		"evidence_age": evidenceAge(item.Snapshot), "config_digest": item.Decision.ConfigDigest,
	})
}

// invalidVendorMessage is the client error for a malformed vendor id. Any
// well-formed id is accepted; see types.AcceleratorVendor.Valid.
const invalidVendorMessage = "vendor must be a vendor id: lowercase letters, digits, and hyphens, at most 32 characters"

// runtimeContractVendor parses the required vendor query parameter shared by
// the runtime contract routes. Coverage is defined per (node, vendor) pair,
// so a missing vendor is a client error rather than a default.
func runtimeContractVendor(r *http.Request) (types.AcceleratorVendor, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("vendor"))
	if raw == "" {
		return "", errors.New("vendor is required")
	}
	vendor := types.AcceleratorVendor(raw)
	if !vendor.Valid() {
		return "", errors.New(invalidVendorMessage)
	}
	return vendor, nil
}

// handleNodeRuntimeContract serves one live, read-only runtime contract
// coverage assessment. It never writes and never changes what the controller
// would admit; it only explains the evidence.
func (s *Server) handleNodeRuntimeContract(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	vendor, err := runtimeContractVendor(r)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	item, err := manager.NodeRuntimeContractCoverage(r.Context(), r.PathValue("node"), vendor)
	if err != nil {
		operationsError(w, err)
		return
	}
	writeJSON(w, item)
}

// handleFleetRuntimeContractCoverage serves a stable node-name ordered page
// of coverage assessments for one vendor with the same opaque cursor scheme
// as fleet readiness.
func (s *Server) handleFleetRuntimeContractCoverage(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	filter, err := runtimeContractCoverageFilterFromRequest(r)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	items, nextNode, err := manager.FleetRuntimeContractCoveragePage(r.Context(), filter)
	if err != nil {
		operationsError(w, err)
		return
	}
	response := map[string]any{"items": listOrEmpty(items), "coverage_version": config.RuntimeContractCoverageVersion}
	if nextNode != "" {
		response["next_cursor"] = encodeReadinessCursor(nextNode)
	}
	writeJSON(w, response)
}

func runtimeContractCoverageFilterFromRequest(r *http.Request) (operations.RuntimeContractCoverageFilter, error) {
	vendor, err := runtimeContractVendor(r)
	if err != nil {
		return operations.RuntimeContractCoverageFilter{}, err
	}
	limit, err := positiveLimit(r.URL.Query().Get("limit"))
	if err != nil {
		return operations.RuntimeContractCoverageFilter{}, err
	}
	filter := operations.RuntimeContractCoverageFilter{
		Vendor:  vendor,
		Tenant:  strings.TrimSpace(r.URL.Query().Get("tenant")),
		Cluster: strings.TrimSpace(r.URL.Query().Get("cluster")),
		Limit:   limit,
	}
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		node, ok := decodeReadinessCursor(raw)
		if !ok {
			return operations.RuntimeContractCoverageFilter{}, errors.New("cursor is invalid")
		}
		filter.AfterNode = node
	}
	return filter, nil
}

func evidenceAge(snapshot decision.Snapshot) string {
	if snapshot.Report == nil || snapshot.Report.ObservedAt.IsZero() || snapshot.EvaluatedAt.IsZero() {
		return ""
	}
	if snapshot.Report.ObservedAt.After(snapshot.EvaluatedAt) {
		return "0s"
	}
	return snapshot.EvaluatedAt.Sub(snapshot.Report.ObservedAt).String()
}

func writeOperationalJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// Candidate bytes deliberately travel as the HTTP body rather than a JSON
// string.  This avoids a second escaping/parser layer and lets deployments
// apply content-type scanning controls before the isolated compiler boundary.
func (s *Server) handleCreateCandidate(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
	if contentType != "application/yaml" && contentType != "application/x-yaml" && contentType != "application/json" && contentType != "text/yaml" {
		writeAPIError(w, "candidate Content-Type must be application/yaml or application/json", http.StatusUnsupportedMediaType)
		return
	}
	key, ok := operationalIdempotencyKey(w, r)
	if !ok {
		return
	}
	actor, err := s.resolveRequestActor(r, "")
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	body := http.MaxBytesReader(w, r.Body, maxOperationalRequestBytes)
	content, err := io.ReadAll(body)
	if errors.As(err, new(*http.MaxBytesError)) {
		writeAPIError(w, fmt.Sprintf("candidate is too large: one upload carries at most %d bytes", maxOperationalRequestBytes), http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		writeAPIError(w, "reading candidate failed", http.StatusBadRequest)
		return
	}
	var expiry time.Time
	if raw := strings.TrimSpace(r.URL.Query().Get("expires_at")); raw != "" {
		expiry, err = time.Parse(time.RFC3339, raw)
		if err != nil {
			writeAPIError(w, "expires_at must be RFC3339", http.StatusBadRequest)
			return
		}
	}
	candidate, replayed, err := manager.CreateCandidate(r.Context(), actor, operations.CandidateUpload{
		Content: content, Tenant: strings.TrimSpace(r.URL.Query().Get("tenant")), Cluster: strings.TrimSpace(r.URL.Query().Get("cluster")),
		IdempotencyKey: key, ExpiresAt: expiry,
	})
	if err != nil {
		operationsError(w, err)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	w.Header().Set("Location", "/api/v1/candidates/"+candidate.ID)
	writeOperationalJSON(w, http.StatusCreated, candidate)
}

func (s *Server) handleGetCandidate(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	candidate, err := manager.GetCandidate(r.Context(), r.PathValue("id"))
	if err != nil {
		operationsError(w, err)
		return
	}
	writeJSON(w, candidate)
}

func (s *Server) handleListCandidates(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	options, err := operationalListOptions(r, true, types.ResourceCandidateConfiguration)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	items, err := manager.ListCandidates(r.Context(), options)
	if err != nil {
		operationsError(w, err)
		return
	}
	writeOperationalPage(w, items, options.Limit, func(item *operations.CandidateConfiguration) (time.Time, string) { return item.CreatedAt, item.ID })
}

type revokeCandidateRequest struct {
	Actor           string `json:"actor"`
	Reason          string `json:"reason"`
	ResourceVersion int    `json:"resource_version,omitempty"`
}

func (s *Server) handleRevokeCandidate(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	key, ok := operationalIdempotencyKey(w, r)
	if !ok {
		return
	}
	var request revokeCandidateRequest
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
	candidate, replayed, err := manager.RevokeCandidate(r.Context(), actor, r.PathValue("id"), request.Reason, key, request.ResourceVersion)
	if err != nil {
		operationsError(w, err)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeOperationalJSON(w, http.StatusOK, candidate)
}

type actorOnlyRequest struct {
	Actor string `json:"actor"`
}

func (s *Server) handleCreatePreview(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	key, ok := operationalIdempotencyKey(w, r)
	if !ok {
		return
	}
	var request actorOnlyRequest
	if !decodeStrict(w, r, &request) {
		return
	}
	actor, err := s.resolveActor(r, request.Actor)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	preview, replayed, err := manager.CreatePreview(r.Context(), actor, r.PathValue("id"), key)
	if err != nil {
		operationsError(w, err)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeOperationalJSON(w, http.StatusCreated, preview)
}

func (s *Server) handleGetCandidatePreview(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	preview, err := manager.LatestPreviewForCandidate(r.Context(), r.PathValue("id"))
	if err != nil {
		operationsError(w, err)
		return
	}
	writeJSON(w, preview)
}

func (s *Server) handleGetPreview(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	preview, err := manager.GetPreview(r.Context(), r.PathValue("id"))
	if err != nil {
		operationsError(w, err)
		return
	}
	writeJSON(w, preview)
}

func (s *Server) handleListPreviews(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	options, err := operationalListOptions(r, true, types.ResourcePolicyImpactPreview)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	items, err := manager.ListPreviews(r.Context(), options)
	if err != nil {
		operationsError(w, err)
		return
	}
	writeOperationalPage(w, items, options.Limit, func(item *operations.PolicyImpactPreview) (time.Time, string) { return item.CreatedAt, item.ID })
}

type healthCheckAPIRequest struct {
	Actor    string                        `json:"actor"`
	Node     string                        `json:"node"`
	DeviceID string                        `json:"device_id,omitempty"`
	Profile  operations.HealthCheckProfile `json:"profile"`
	Reason   string                        `json:"reason"`
	Deadline time.Time                     `json:"deadline,omitempty"`
	Tenant   string                        `json:"tenant,omitempty"`
	Cluster  string                        `json:"cluster,omitempty"`
}

func (s *Server) handleCreateHealthCheck(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	key, ok := operationalIdempotencyKey(w, r)
	if !ok {
		return
	}
	var request healthCheckAPIRequest
	if !decodeStrict(w, r, &request) {
		return
	}
	actor, err := s.resolveActor(r, request.Actor)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	elevatedAuthorizationGranted := false
	disruptionBudgetApproved := false
	if request.Profile == operations.HealthCheckExtended {
		if !s.requireVerifiedRoles(w, r, extendedHealthCheckCommand, "an Extended health check", roleExtendedDiagnostics, roleDisruptionBudgetApprover) {
			return
		}
		elevatedAuthorizationGranted = true
		disruptionBudgetApproved = true
	}
	run, replayed, err := manager.CreateHealthCheck(r.Context(), actor, operations.HealthCheckRequest{
		Node: request.Node, DeviceID: request.DeviceID, Profile: request.Profile, Reason: request.Reason,
		Deadline: request.Deadline, Tenant: request.Tenant, Cluster: request.Cluster,
		ElevatedAuthorizationGranted: elevatedAuthorizationGranted, DisruptionBudgetApproved: disruptionBudgetApproved,
		IdempotencyKey: key,
	})
	if err != nil {
		operationsError(w, err)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	if run.State == "queued" {
		writeOperationalJSON(w, http.StatusAccepted, run)
	} else {
		writeOperationalJSON(w, http.StatusCreated, run)
	}
}

func (s *Server) handleGetHealthCheck(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	run, err := manager.GetHealthCheck(r.Context(), r.PathValue("id"))
	if err != nil {
		operationsError(w, err)
		return
	}
	writeJSON(w, run)
}

func (s *Server) handleListHealthChecks(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	options, err := operationalListOptions(r, true, types.ResourceHealthCheckRun)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	items, err := manager.ListHealthChecks(r.Context(), options)
	if err != nil {
		operationsError(w, err)
		return
	}
	writeOperationalPage(w, items, options.Limit, func(item *operations.HealthCheckRun) (time.Time, string) { return item.CreatedAt, item.ID })
}

func (s *Server) handleListNodeHealthChecks(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	options, err := operationalListOptions(r, true, types.ResourceHealthCheckRun)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	runs, nextAt, nextID, err := manager.ListNodeHealthChecksPage(r.Context(), r.PathValue("node"), options)
	if err != nil {
		operationsError(w, err)
		return
	}
	response := map[string]any{"items": listOrEmpty(runs)}
	if !nextAt.IsZero() && nextID != "" {
		response["next_cursor"] = encodeOperationalCursor(nextAt, nextID)
	}
	writeJSON(w, response)
}

type cancelHealthCheckRequest struct {
	Actor           string `json:"actor"`
	ResourceVersion int    `json:"resource_version,omitempty"`
}

func (s *Server) handleCancelHealthCheck(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	key, ok := operationalIdempotencyKey(w, r)
	if !ok {
		return
	}
	var request cancelHealthCheckRequest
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
	run, replayed, err := manager.CancelHealthCheckRequest(r.Context(), actor, r.PathValue("id"), key, request.ResourceVersion)
	if err != nil {
		operationsError(w, err)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeOperationalJSON(w, http.StatusOK, run)
}

type simulationAPIRequest struct {
	Actor     string                       `json:"actor"`
	Node      string                       `json:"node"`
	DeviceID  string                       `json:"device_id,omitempty"`
	Action    types.AcceleratorAction      `json:"action,omitempty"`
	Scope     types.AcceleratorTargetScope `json:"scope,omitempty"`
	Class     types.ProblemClass           `json:"class"`
	Severity  types.Severity               `json:"severity,omitempty"`
	Rationale string                       `json:"rationale"`
	Tenant    string                       `json:"tenant,omitempty"`
	Cluster   string                       `json:"cluster,omitempty"`
}

func (s *Server) handleCreateSimulation(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	key, ok := operationalIdempotencyKey(w, r)
	if !ok {
		return
	}
	var request simulationAPIRequest
	if !decodeStrict(w, r, &request) {
		return
	}
	actor, err := s.resolveActor(r, request.Actor)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	simulation, replayed, err := manager.CreateSimulation(r.Context(), actor, operations.SimulationRequest{
		Node: request.Node, DeviceID: request.DeviceID, Action: request.Action, Scope: request.Scope,
		Class: request.Class, Severity: request.Severity, Rationale: request.Rationale,
		Tenant: request.Tenant, Cluster: request.Cluster, IdempotencyKey: key,
	})
	if err != nil {
		operationsError(w, err)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeOperationalJSON(w, http.StatusCreated, simulation)
}

func (s *Server) handleGetSimulation(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	simulation, err := manager.GetSimulation(r.Context(), r.PathValue("id"))
	if err != nil {
		operationsError(w, err)
		return
	}
	writeJSON(w, simulation)
}

func (s *Server) handleListSimulations(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	options, err := operationalListOptions(r, true, types.ResourceRemediationSimulation)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	items, err := manager.ListSimulations(r.Context(), options)
	if err != nil {
		operationsError(w, err)
		return
	}
	writeOperationalPage(w, items, options.Limit, func(item *operations.RemediationSimulation) (time.Time, string) { return item.CreatedAt, item.ID })
}

type incidentFromSimulationRequest struct {
	Actor           string `json:"actor"`
	SimulationID    string `json:"simulation_id"`
	Rationale       string `json:"rationale"`
	ResourceVersion int    `json:"resource_version,omitempty"`
}

func (s *Server) handleCreateIncidentFromSimulation(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	key, ok := operationalIdempotencyKey(w, r)
	if !ok {
		return
	}
	var request incidentFromSimulationRequest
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
	incident, replayed, err := manager.CreateIncidentFromSimulationRequest(r.Context(), actor, request.SimulationID, request.Rationale, key, request.ResourceVersion)
	if err != nil {
		operationsError(w, err)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeOperationalJSON(w, http.StatusCreated, types.WithholdRecordDetails(incident))
}

func positiveLimit(raw string) (int, error) {
	if raw == "" {
		return 100, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit <= 0 || limit > 500 {
		return 0, errors.New("limit must be an integer between 1 and 500")
	}
	return limit, nil
}

type operationalCursor struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

type readinessCursor struct {
	Node string `json:"node"`
}

type auditCursor struct {
	ID int64 `json:"id"`
}

func readinessFilterFromRequest(r *http.Request) (operations.ReadinessFilter, error) {
	limit, err := positiveLimit(r.URL.Query().Get("limit"))
	if err != nil {
		return operations.ReadinessFilter{}, err
	}
	filter := operations.ReadinessFilter{
		Vendor:  types.AcceleratorVendor(strings.TrimSpace(r.URL.Query().Get("vendor"))),
		Profile: strings.TrimSpace(r.URL.Query().Get("profile")),
		Tenant:  strings.TrimSpace(r.URL.Query().Get("tenant")),
		Cluster: strings.TrimSpace(r.URL.Query().Get("cluster")),
		Limit:   limit,
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("state")); raw != "" {
		state, ok := operations.MatchListState(decision.States, raw)
		if !ok {
			return operations.ReadinessFilter{}, errors.New("state must be Eligible, ObservedOnly, Blocked, Unknown, or NotApplicable")
		}
		filter.State = state
	}
	if filter.Vendor != "" && !filter.Vendor.Valid() {
		return operations.ReadinessFilter{}, errors.New(invalidVendorMessage)
	}
	if raw := r.URL.Query().Get("stale"); raw != "" {
		value, parseErr := strconv.ParseBool(raw)
		if parseErr != nil {
			return operations.ReadinessFilter{}, errors.New("stale must be true or false")
		}
		filter.StaleOnly = value
	}
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		node, ok := decodeReadinessCursor(raw)
		if !ok {
			return operations.ReadinessFilter{}, errors.New("cursor is invalid")
		}
		filter.AfterNode = node
	}
	return filter, nil
}

func encodeReadinessCursor(node string) string {
	blob, _ := json.Marshal(readinessCursor{Node: node})
	return base64.RawURLEncoding.EncodeToString(blob)
}

// decodeReadinessCursor reverses encodeReadinessCursor. It is shared by every
// node-name ordered fleet page so the opaque cursor format stays singular.
func decodeReadinessCursor(raw string) (string, bool) {
	blob, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return "", false
	}
	var cursor readinessCursor
	if err := json.Unmarshal(blob, &cursor); err != nil || strings.TrimSpace(cursor.Node) == "" {
		return "", false
	}
	return cursor.Node, true
}

func operationalListOptions(r *http.Request, includeExpiredDefault bool, kind types.OperationalResourceKind) (operations.OperationalListOptions, error) {
	limit, err := positiveLimit(r.URL.Query().Get("limit"))
	if err != nil {
		return operations.OperationalListOptions{}, err
	}
	options := operations.OperationalListOptions{
		Tenant: strings.TrimSpace(r.URL.Query().Get("tenant")), Cluster: strings.TrimSpace(r.URL.Query().Get("cluster")),
		Limit: limit, IncludeExpired: includeExpiredDefault,
	}
	// The store matches a state exactly, so a state in another case or one
	// the list never holds used to give an empty list.
	if raw := strings.TrimSpace(r.URL.Query().Get("state")); raw != "" {
		state, ok := operations.ListState(kind, raw)
		if !ok {
			return operations.OperationalListOptions{}, fmt.Errorf("state %q is not a state of this list: send one of %s", raw, strings.Join(operations.ListStates(kind), ", "))
		}
		options.State = state
	}
	if raw := r.URL.Query().Get("include_expired"); raw != "" {
		value, parseErr := strconv.ParseBool(raw)
		if parseErr != nil {
			return operations.OperationalListOptions{}, errors.New("include_expired must be true or false")
		}
		options.IncludeExpired = value
	}
	for _, bound := range []struct {
		name   string
		target *time.Time
	}{{"since", &options.CreatedSince}, {"until", &options.CreatedUntil}} {
		raw := r.URL.Query().Get(bound.name)
		if raw == "" {
			continue
		}
		value, parseErr := time.Parse(time.RFC3339, strings.TrimSpace(raw))
		if parseErr != nil {
			return operations.OperationalListOptions{}, fmt.Errorf("%s must be RFC3339", bound.name)
		}
		*bound.target = value.UTC()
	}
	if err := checkListTimeBounds(options.CreatedSince, options.CreatedUntil); err != nil {
		return operations.OperationalListOptions{}, err
	}
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		blob, decodeErr := base64.RawURLEncoding.DecodeString(raw)
		if decodeErr != nil {
			return operations.OperationalListOptions{}, errors.New("cursor is invalid")
		}
		var cursor operationalCursor
		if decodeErr := json.Unmarshal(blob, &cursor); decodeErr != nil || cursor.CreatedAt.IsZero() || strings.TrimSpace(cursor.ID) == "" {
			return operations.OperationalListOptions{}, errors.New("cursor is invalid")
		}
		options.AfterCreatedAt, options.AfterID = cursor.CreatedAt.UTC(), cursor.ID
	}
	return options, nil
}

func checkListTimeBounds(since, until time.Time) error {
	if !since.IsZero() && !until.IsZero() && until.Before(since) {
		return errors.New("until must not be before since")
	}
	return nil
}

func encodeOperationalCursor(createdAt time.Time, id string) string {
	blob, _ := json.Marshal(operationalCursor{CreatedAt: createdAt.UTC(), ID: id})
	return base64.RawURLEncoding.EncodeToString(blob)
}

func writeOperationalPage[T any](w http.ResponseWriter, items []T, limit int, cursor func(T) (time.Time, string)) {
	response := map[string]any{"items": listOrEmpty(items)}
	if len(items) == limit && len(items) > 0 {
		createdAt, id := cursor(items[len(items)-1])
		response["next_cursor"] = encodeOperationalCursor(createdAt, id)
	}
	writeJSON(w, response)
}

type autonomyPlanAPIRequest struct {
	Actor          string                                  `json:"actor"`
	Selector       map[string]string                       `json:"selector"`
	PolicyRef      string                                  `json:"policy_ref"`
	ProfileRef     string                                  `json:"profile_ref"`
	AllowedActions []types.AcceleratorAction               `json:"allowed_actions"`
	Evidence       autonomyEvidenceAPIRequest              `json:"evidence"`
	Guardrails     operations.AutonomyGuardrails           `json:"guardrails"`
	Rollout        autonomyRolloutAPIRequest               `json:"rollout"`
	Approvals      operations.AutonomyApprovalRequirements `json:"approvals"`
	SimulationID   string                                  `json:"simulation_id,omitempty"`
	ExpiresAt      time.Time                               `json:"expires_at"`
	Tenant         string                                  `json:"tenant,omitempty"`
	Cluster        string                                  `json:"cluster,omitempty"`
}

type autonomyEvidenceAPIRequest struct {
	MaxAge          string   `json:"max_age"`
	RequiredSources []string `json:"required_sources"`
}

type autonomyRolloutAPIRequest struct {
	CanaryNodes    int    `json:"canary_nodes"`
	BakeDuration   string `json:"bake_duration"`
	ExpansionSteps []int  `json:"expansion_steps,omitempty"`
}

func (r autonomyPlanAPIRequest) compile() (operations.AutonomyPlanRequest, error) {
	evidenceMaxAge, err := time.ParseDuration(r.Evidence.MaxAge)
	if err != nil || evidenceMaxAge <= 0 {
		return operations.AutonomyPlanRequest{}, errors.New("evidence.max_age must be a positive Go duration")
	}
	bakeDuration, err := time.ParseDuration(r.Rollout.BakeDuration)
	if err != nil || bakeDuration <= 0 {
		return operations.AutonomyPlanRequest{}, errors.New("rollout.bake_duration must be a positive Go duration")
	}
	return operations.AutonomyPlanRequest{
		Selector: r.Selector, PolicyRef: r.PolicyRef, ProfileRef: r.ProfileRef, AllowedActions: r.AllowedActions,
		Evidence:   operations.AutonomyEvidenceRequirements{MaxAge: evidenceMaxAge, RequiredSources: r.Evidence.RequiredSources},
		Guardrails: r.Guardrails,
		Rollout:    operations.AutonomyRolloutPolicy{CanaryNodes: r.Rollout.CanaryNodes, BakeDuration: bakeDuration, ExpansionSteps: r.Rollout.ExpansionSteps},
		Approvals:  r.Approvals, SimulationID: r.SimulationID, ExpiresAt: r.ExpiresAt, Tenant: r.Tenant, Cluster: r.Cluster,
	}, nil
}

func (s *Server) handleCreateAutonomyPlan(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	key, ok := operationalIdempotencyKey(w, r)
	if !ok {
		return
	}
	var request autonomyPlanAPIRequest
	if !decodeStrict(w, r, &request) {
		return
	}
	actor, err := s.resolveActor(r, request.Actor)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	planRequest, err := request.compile()
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	planRequest.IdempotencyKey = key
	plan, replayed, err := manager.CreateAutonomyPlan(r.Context(), actor, planRequest)
	if err != nil {
		operationsError(w, err)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	w.Header().Set("Location", "/api/v1/autonomy/plans/"+plan.ID)
	writeOperationalJSON(w, http.StatusCreated, plan)
}

func (s *Server) handleListAutonomyPlans(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	options, err := operationalListOptions(r, true, types.ResourceAutonomyPlan)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	plans, err := manager.ListAutonomyPlansWithOptions(r.Context(), options)
	if err != nil {
		operationsError(w, err)
		return
	}
	writeOperationalPage(w, plans, options.Limit, func(plan *operations.GPUAutonomyPlan) (time.Time, string) { return plan.CreatedAt, plan.ID })
}

func (s *Server) handleGetAutonomyPlan(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	plan, err := manager.GetAutonomyPlan(r.Context(), r.PathValue("id"))
	if err != nil {
		operationsError(w, err)
		return
	}
	writeJSON(w, plan)
}

func (s *Server) handleGetAutonomyRollout(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	rollout, err := manager.GetAutonomyRollout(r.Context(), r.PathValue("id"))
	if err != nil {
		operationsError(w, err)
		return
	}
	writeJSON(w, rollout)
}

// Each autonomy mutation route has its own body. They used to share one
// with role, reason and simulation_id, and a route that does not read a field
// took it and dropped it.
type autonomyAttachAPIRequest struct {
	Actor           string `json:"actor"`
	SimulationID    string `json:"simulation_id,omitempty"`
	ResourceVersion int    `json:"resource_version,omitempty"`
}

type autonomyApproveAPIRequest struct {
	Actor           string `json:"actor"`
	Role            string `json:"role,omitempty"`
	Reason          string `json:"reason,omitempty"`
	ResourceVersion int    `json:"resource_version,omitempty"`
}

type autonomyTransitionAPIRequest struct {
	Actor           string `json:"actor"`
	Reason          string `json:"reason,omitempty"`
	ResourceVersion int    `json:"resource_version,omitempty"`
}

func decodeAutonomyMutation[T any](s *Server, w http.ResponseWriter, r *http.Request, request *T, claimedActor func(*T) string) (string, bool) {
	key, ok := operationalIdempotencyKey(w, r)
	if !ok {
		return "", false
	}
	if !decodeStrict(w, r, request) {
		return "", false
	}
	actor, err := s.resolveActor(r, claimedActor(request))
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return "", false
	}
	return actor + "\x00" + key, true
}

func splitAutonomyActorKey(value string) (string, string) {
	actor, key, _ := strings.Cut(value, "\x00")
	return actor, key
}

func (s *Server) handleAttachAutonomySimulation(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	var request autonomyAttachAPIRequest
	actorKey, ok := decodeAutonomyMutation(s, w, r, &request, func(r *autonomyAttachAPIRequest) string { return r.Actor })
	if !ok {
		return
	}
	actor, key := splitAutonomyActorKey(actorKey)
	if !versionNotNegative(w, "resource_version", request.ResourceVersion) {
		return
	}
	plan, replayed, err := manager.AttachSimulationRequest(r.Context(), actor, r.PathValue("id"), request.SimulationID, operations.AutonomyMutation{ExpectedVersion: request.ResourceVersion, IdempotencyKey: key})
	s.writeAutonomyMutation(w, plan, replayed, err)
}

// extendedHealthCheckCommand requests an Extended health check with the
// caller's own credential.
const extendedHealthCheckCommand = "kubeneuronctl health-check <node> --profile Extended --reason <reason>"

func (s *Server) handleApproveAutonomyPlan(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	var request autonomyApproveAPIRequest
	actorKey, ok := decodeAutonomyMutation(s, w, r, &request, func(r *autonomyApproveAPIRequest) string { return r.Actor })
	if !ok {
		return
	}
	if !s.requireVerifiedRoles(w, r, "kubeneuronctl autonomy approve <plan-id> --role <role>", "this approval", request.Role) {
		return
	}
	actor, key := splitAutonomyActorKey(actorKey)
	if !versionNotNegative(w, "resource_version", request.ResourceVersion) {
		return
	}
	plan, replayed, err := manager.ApproveAutonomyPlanRequest(r.Context(), actor, r.PathValue("id"), request.Role, request.Reason, operations.AutonomyMutation{ExpectedVersion: request.ResourceVersion, IdempotencyKey: key})
	s.writeAutonomyMutation(w, plan, replayed, err)
}

func (s *Server) handlePauseAutonomyPlan(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	var request autonomyTransitionAPIRequest
	actorKey, ok := decodeAutonomyMutation(s, w, r, &request, func(r *autonomyTransitionAPIRequest) string { return r.Actor })
	if !ok {
		return
	}
	actor, key := splitAutonomyActorKey(actorKey)
	if !versionNotNegative(w, "resource_version", request.ResourceVersion) {
		return
	}
	plan, replayed, err := manager.PauseAutonomyPlanRequest(r.Context(), actor, r.PathValue("id"), request.Reason, operations.AutonomyMutation{ExpectedVersion: request.ResourceVersion, IdempotencyKey: key})
	s.writeAutonomyMutation(w, plan, replayed, err)
}

func (s *Server) handleResumeAutonomyPlan(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	var request autonomyTransitionAPIRequest
	actorKey, ok := decodeAutonomyMutation(s, w, r, &request, func(r *autonomyTransitionAPIRequest) string { return r.Actor })
	if !ok {
		return
	}
	actor, key := splitAutonomyActorKey(actorKey)
	if !versionNotNegative(w, "resource_version", request.ResourceVersion) {
		return
	}
	plan, replayed, err := manager.ResumeAutonomyPlanRequest(r.Context(), actor, r.PathValue("id"), request.Reason, operations.AutonomyMutation{ExpectedVersion: request.ResourceVersion, IdempotencyKey: key})
	s.writeAutonomyMutation(w, plan, replayed, err)
}

func (s *Server) handleRollbackAutonomyPlan(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	var request autonomyTransitionAPIRequest
	actorKey, ok := decodeAutonomyMutation(s, w, r, &request, func(r *autonomyTransitionAPIRequest) string { return r.Actor })
	if !ok {
		return
	}
	actor, key := splitAutonomyActorKey(actorKey)
	if !versionNotNegative(w, "resource_version", request.ResourceVersion) {
		return
	}
	plan, replayed, err := manager.RollbackAutonomyPlanRequest(r.Context(), actor, r.PathValue("id"), request.Reason, operations.AutonomyMutation{ExpectedVersion: request.ResourceVersion, IdempotencyKey: key})
	s.writeAutonomyMutation(w, plan, replayed, err)
}

func (s *Server) writeAutonomyMutation(w http.ResponseWriter, plan *operations.GPUAutonomyPlan, replayed bool, err error) {
	if err != nil {
		operationsError(w, err)
		return
	}
	if replayed {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeOperationalJSON(w, http.StatusOK, plan)
}

func (s *Server) handleListOperationalAuditEvents(w http.ResponseWriter, r *http.Request) {
	manager := s.operationsManager(w)
	if manager == nil {
		return
	}
	query := r.URL.Query()
	limit, err := positiveLimit(query.Get("limit"))
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	// This is a selector, independent of the caller's identity. The same
	// URL can select different rows, including a different next cursor.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Add("Vary", AuditActorHeader)
	actor, fromHeader, err := actorParameter(r, AuditActorHeader)
	if err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	filter := types.OperationalAuditFilter{
		Kind:       types.OperationalResourceKind(strings.TrimSpace(query.Get("kind"))),
		ResourceID: strings.TrimSpace(query.Get("resource_id")),
		Tenant:     strings.TrimSpace(query.Get("tenant")),
		Cluster:    strings.TrimSpace(query.Get("cluster")),
		Actor:      actor,
		RequestID:  strings.TrimSpace(query.Get("request_id")),
		DecisionID: strings.TrimSpace(query.Get("decision_id")),
		Action:     strings.TrimSpace(query.Get("action")),
		Limit:      limit,
	}
	if cursor := query.Get("cursor"); cursor != "" {
		blob, decodeErr := base64.RawURLEncoding.DecodeString(cursor)
		var decoded auditCursor
		if decodeErr != nil || json.Unmarshal(blob, &decoded) != nil || decoded.ID < 0 {
			writeAPIError(w, "cursor is invalid", http.StatusBadRequest)
			return
		}
		filter.AfterID = decoded.ID
	}
	for _, field := range []struct {
		raw    string
		target *time.Time
	}{{query.Get("since"), &filter.Since}, {query.Get("until"), &filter.Until}} {
		if field.raw == "" {
			continue
		}
		parsed, parseErr := time.Parse(time.RFC3339, strings.TrimSpace(field.raw))
		if parseErr != nil {
			writeAPIError(w, "since and until must be RFC3339 timestamps", http.StatusBadRequest)
			return
		}
		*field.target = parsed
	}
	if err := checkListTimeBounds(filter.Since, filter.Until); err != nil {
		writeAPIError(w, err.Error(), http.StatusBadRequest)
		return
	}
	events, err := manager.ListAuditEvents(r.Context(), filter)
	if err != nil {
		operationsError(w, err)
		return
	}
	response := map[string]any{"items": listOrEmpty(events)}
	if len(events) == limit {
		response["next_cursor"] = encodeAuditCursor(events[len(events)-1].ID)
	}
	if fromHeader {
		w.Header().Set(ActorFilterHeader, "applied")
	}
	writeJSON(w, response)
}

func encodeAuditCursor(id int64) string {
	blob, _ := json.Marshal(auditCursor{ID: id})
	return base64.RawURLEncoding.EncodeToString(blob)
}
