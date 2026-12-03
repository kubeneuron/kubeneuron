// SPDX-License-Identifier: Apache-2.0

package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/controller"
	"github.com/kubeneuron/kubeneuron/internal/httpapi"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

var incidentCommands = [][]string{
	{"incidents", "show"},
	{"incidents", "impact"},
	{"approve"},
	{"reject"},
	{"acknowledge"},
	{"resolve"},
}

// An empty incident ID, as a quickstart line that found no incident leaves
// it, is refused before any request. The controller has no route for it, and
// the 404 of a missing route would read as an older controller.
func TestEmptyIncidentIDIsRefusedBeforeTheRequest(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.NotFound(w, r)
	}))
	defer server.Close()

	for _, command := range incidentCommands {
		for _, id := range []string{"", "  "} {
			_, err := runCommand(t, server.URL, append(command, id)...)
			want := "incident ID is empty. List incidents and pass one of their IDs: kubeneuronctl incidents"
			if err == nil || err.Error() != want {
				t.Errorf("%s %q: error = %v\nwant    %s", strings.Join(command, " "), id, err, want)
			}

			_, err = runCommand(t, "http://localhost:8080", append([]string{"--server", server.URL}, append(command, id)...)...)
			want = "incident ID is empty. List incidents and pass one of their IDs: kubeneuronctl --server " + server.URL + " incidents"
			if err == nil || err.Error() != want {
				t.Errorf("%s %q with --server: error = %v\nwant    %s", strings.Join(command, " "), id, err, want)
			}
		}
	}
	if requests != 0 {
		t.Fatalf("%d requests reached the controller, want none", requests)
	}
}

// An incident the controller does not know is named as such, not explained
// as an older controller.
func TestUnknownIncidentIsNamed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "incident not found", http.StatusNotFound)
	}))
	defer server.Close()

	for _, command := range [][]string{{"incidents", "show"}, {"incidents", "impact"}, {"acknowledge"}, {"resolve"}} {
		_, err := runCommand(t, server.URL, append(command, "inc-404")...)
		want := "No incident inc-404. To list incidents, run: kubeneuronctl incidents"
		if err == nil || err.Error() != want {
			t.Errorf("%s: error = %v\nwant    %s", strings.Join(command, " "), err, want)
		}
	}
}

// An ID with a slash reaches the incident's own route, so the controller's
// answer is about the incident and never about a missing route.
func TestIncidentIDIsEscapedInThePath(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath())
		http.Error(w, "incident not found", http.StatusNotFound)
	}))
	defer server.Close()

	for _, command := range incidentCommands {
		paths = nil
		_, err := runCommand(t, server.URL, append(command, "a/b")...)
		if err != nil && strings.Contains(err.Error(), "older release") {
			t.Errorf("%s: %v", strings.Join(command, " "), err)
		}
		if len(paths) == 0 || !strings.HasPrefix(paths[0], "/api/v1/incidents/a%2Fb") {
			t.Errorf("%s: paths = %q, want the ID escaped", strings.Join(command, " "), paths)
		}
	}
}

// A node that no Kubernetes node could be named is refused, as its name would
// become part of the incident's ID, and the command says why.
func TestRemediateSaysWhyItsNodeIsRefused(t *testing.T) {
	server := fleetServer(t, 0)
	_, err := runCommand(t, server.URL, "remediate", "node-a'", "--class", "ecc-dbe", "--actor", "alice")
	if err == nil || !strings.Contains(err.Error(), "400 Bad Request: node is not the name of a Kubernetes node") {
		t.Fatalf("remediate of a node with a quote: %v", err)
	}
}

// An incident stored before its node and class were checked can have an ID
// with characters that a shell, HTML or a URL would read. It is still listed,
// shown and resolved by that ID.
func TestAnIncidentWithAnyIDIsShownAndResolved(t *testing.T) {
	ctx := t.Context()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node := "gpu a'\"<b>;$(x)`/%2F?#"
	inc := &types.Incident{ID: "fell-off-bus-" + node + "-1a2b3c4d", State: types.StateNeedsHuman, Target: types.Target{Node: node}, Class: types.ClassFellOffBus}
	if err := st.WithTx(ctx, func(tx store.Tx) error { return tx.CreateIncident(ctx, inc) }); err != nil {
		t.Fatal(err)
	}
	api := httpapi.New(nil)
	api.EnableOperatorAPI(controller.New(st, st, nil, nil, nil, nil, nil, nil, slog.Default()), "test-token")
	server := httptest.NewServer(api.Routes())
	defer server.Close()

	for _, command := range [][]string{{"incidents"}, {"incidents", "show", inc.ID}} {
		out, err := runCommand(t, server.URL, command...)
		if err != nil || !strings.Contains(out, inc.ID) {
			t.Fatalf("%s: %v\n%s", strings.Join(command, " "), err, out)
		}
	}
	out, err := runCommand(t, server.URL, "resolve", inc.ID)
	if err != nil || !strings.Contains(out, "resolved: "+inc.ID) {
		t.Fatalf("resolve: %v\n%s", err, out)
	}
	got, err := st.GetIncident(ctx, inc.ID)
	if err != nil || got.State != types.StateResolved {
		t.Fatalf("incident after resolve: %+v, %v", got, err)
	}
}
