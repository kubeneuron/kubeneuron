// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"context"
	"net/http"

	"github.com/kubeneuron/kubeneuron/pkg/types"
)

// ProviderHoldsPath reports the incidents that wait because their cloud
// provider does not let KubeNeuron take the node out of service.
const ProviderHoldsPath = "/api/v1/provider-holds"

// ProviderHoldsInfo is the body of GET /api/v1/provider-holds: one line for
// each kind of provider hold incidents wait in, as kubeneuronctl status
// prints it.
type ProviderHoldsInfo struct {
	Holds []types.ProviderHoldLine `json:"holds"`
}

// ProviderHoldBackend reports the provider holds incidents wait in. A
// controller without it answers 503, not an empty list that reads as
// "nothing waits".
type ProviderHoldBackend interface {
	ProviderHolds(ctx context.Context) []types.ProviderHoldLine
}

func (s *Server) handleProviderHolds(w http.ResponseWriter, r *http.Request) {
	backend, ok := s.operator.(ProviderHoldBackend)
	if !ok {
		writeAPIError(w, "provider holds unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, ProviderHoldsInfo{Holds: listOrEmpty(backend.ProviderHolds(r.Context()))})
}
