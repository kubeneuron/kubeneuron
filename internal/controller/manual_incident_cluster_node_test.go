// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var _ httpapi.ClusterNodeReader = (*Controller)(nil)

// A node of the cluster whose agent never registered, and which advertises no
// accelerator device, is not in the inventory. A manual incident for the whole
// node still opens; a GPU on it cannot be named, and a name the cluster does
// not have, or a node marked gone, is refused.
func TestManualIncidentForAClusterNodeWithoutAnAgentOpens(t *testing.T) {
	c, st := newIngestTestController(t)
	c.platform = &labelledNodes{labels: map[string]map[string]string{"no-agent": {}, "gone": {}}}
	if err := st.UpsertAgentRegistration(t.Context(), &types.Node{Name: "gone", UID: "gone-uid", AgentLastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkAgentNodeDeleted(t.Context(), "gone", "gone-uid", time.Now()); err != nil {
		t.Fatal(err)
	}
	api := httpapi.New(c)
	api.EnableOperatorAPI(c, "test-token")
	api.SetReadyCheck(func() bool { return true })
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/incidents", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		api.Routes().ServeHTTP(rec, req)
		return rec
	}

	for _, tc := range []struct {
		name, body, want string
	}{
		{"node the cluster does not have", `{"node":"nowhere","class":"ecc-dbe","actor":"alice"}`,
			`node "nowhere" is not a node of the cluster`},
		{"GPU on a node without an agent", `{"node":"no-agent","class":"ecc-dbe","gpu_uuid":"GPU-0","actor":"alice"}`,
			`node "no-agent" has no registered agent, so GPU "GPU-0" is not known on it`},
		{"node marked gone", `{"node":"gone","class":"ecc-dbe","actor":"alice"}`,
			`node "gone" is gone from the cluster`},
	} {
		if rec := post(tc.body); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("%s: manual incident = %d %q, want 400 %q", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}
	if incidents, err := st.ListIncidents(t.Context(), store.IncidentFilter{}); err != nil || len(incidents) != 0 {
		t.Fatalf("incidents after refusals = %+v, %v; want none", incidents, err)
	}

	if rec := post(`{"node":"no-agent","class":"ecc-dbe","actor":"alice"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("whole-node incident = %d %q, want 202", rec.Code, rec.Body.String())
	}
	incidents, err := st.ListIncidents(t.Context(), store.IncidentFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(incidents) != 1 || incidents[0].Target.Node != "no-agent" || incidents[0].Target.GPUUUID != "" {
		t.Fatalf("incidents = %+v, want one whole-node incident on no-agent", incidents)
	}
}
