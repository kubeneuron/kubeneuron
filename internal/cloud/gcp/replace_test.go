// SPDX-License-Identifier: Apache-2.0

package gcp

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"google.golang.org/api/googleapi"

	"github.com/kubeneuron/kubeneuron/internal/cloud/removefirst"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func autoscaled(n int, zones ...string) *fakeGKE {
	f := newFakeGKE(n, zones...)
	f.autoscaling = true
	return f
}

// On an autoscaled pool the named instance is deleted and the size is left
// to the autoscaler.
func TestReplaceOnAnAutoscaledPoolOnlyDeletes(t *testing.T) {
	f := autoscaled(3)
	p := testProvider(f)
	if err := p.Replace(t.Context(), testInstance(1)); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || f.calls[0] != "delete "+testZone+" "+testName(testZone, 1) || f.groups[0].target != 2 {
		t.Fatalf("calls=%q target=%d", f.calls, f.groups[0].target)
	}
	// The instance is gone: a retry is a finished replacement.
	f.calls = nil
	if err := p.Replace(t.Context(), testInstance(1)); err != nil || len(f.calls) != 0 {
		t.Fatalf("retry: %v, calls %q", err, f.calls)
	}
}

// Replace never deletes from a fixed-size pool: it records nothing of the
// delete, so a lost second call would leave the pool short for good. Such a
// pool goes through PlanRemoveFirst.
func TestReplaceRefusesAFixedSizePool(t *testing.T) {
	f := newFakeGKE(3)
	if err := testProvider(f).Replace(t.Context(), testInstance(1)); !errors.Is(err, errFixedPoolRemoveFirst) || len(f.calls) != 0 {
		t.Fatalf("Replace = %v, calls %q", err, f.calls)
	}
}

func TestReplaceRefusesWithoutAChange(t *testing.T) {
	for name, setup := range map[string]func(*fakeGKE){
		"pool operation": func(f *fakeGKE) { f.addOp("UPGRADE_NODES", "RUNNING", poolLink(testPool)) },
		"cluster autorepair": func(f *fakeGKE) {
			f.addOp(opAutoRepair, "PENDING", strings.TrimSuffix(poolLink(testPool), "/nodePools/gpu"))
		},
		"autopilot": func(f *fakeGKE) { f.autopilot = true },
	} {
		f := autoscaled(2, testZone, "us-central1-b")
		setup(f)
		if err := testProvider(f).Replace(t.Context(), testInstance(0)); err == nil || len(f.calls) != 0 {
			t.Fatalf("%s: %v, calls %q", name, err, f.calls)
		}
	}
}

// Remove-first is refused before the cordon where neither Replace nor a
// planned remove-first can serve the pool.
func TestCheckRemoveFirst(t *testing.T) {
	if err := testProvider(autoscaled(3)).CheckRemoveFirst(t.Context(), testInstance(1)); err != nil {
		t.Fatalf("autoscaled pool: %v", err)
	}
	if err := testProvider(newFakeGKE(3)).CheckRemoveFirst(t.Context(), testInstance(1)); err != nil {
		t.Fatalf("fixed pool: %v", err)
	}
	for name, f := range map[string]*fakeGKE{
		"unequal zones": func() *fakeGKE { f := newFakeGKE(2, testZone, "us-central1-b"); f.groups[1].target = 3; return f }(),
		"autopilot":     func() *fakeGKE { f := autoscaled(3); f.autopilot = true; return f }(),
	} {
		err := testProvider(f).CheckRemoveFirst(t.Context(), testInstance(1))
		if !errors.Is(err, cloud.ErrRemoveFirstUnavailable) || len(f.calls) != 0 {
			t.Fatalf("%s: %v, calls %q", name, err, f.calls)
		}
	}
}

// The instance is recorded with its node pool after every check and
// immediately before the delete. A record that cannot be kept stops the
// delete.
func TestReplaceRecordsTheInstanceBeforeTheDelete(t *testing.T) {
	f := autoscaled(3)
	gone := 0
	named, err := testProvider(f).ReplaceWithIntents(t.Context(), testInstance(1), removefirst.Intents{
		Delete: func(pool, machine, successor string) error {
			f.calls = append(f.calls, "record "+pool+" "+machine+" "+successor)
			return nil
		},
		Gone: func() { gone++ },
	})
	want := []string{"record " + testPool + " " + testName(testZone, 1) + " ", "delete " + testZone + " " + testName(testZone, 1)}
	if err != nil || named != "" || !slices.Equal(f.calls, want) || gone != 0 {
		t.Fatalf("named %q, %v, calls %q, gone %d", named, err, f.calls, gone)
	}
	f = autoscaled(3)
	unkept := errors.New("the store is unavailable")
	if _, err := testProvider(f).ReplaceNamedWithIntent(t.Context(), testInstance(1), func(string, string, string) error { return unkept }); !errors.Is(err, unkept) || len(f.calls) != 0 {
		t.Fatalf("%v, calls %q", err, f.calls)
	}
}

// Where Replace changes nothing, nothing is recorded: an instance already
// gone, an instance its group does not list, Autopilot, a fixed-size pool, a
// GKE operation running on the pool, or an instance its group already
// deletes, as the cluster autoscaler does, or recreates. Only the instance
// already gone is a finished replacement. One its group does not list still
// runs, and may not be a node of the pool any more: it is refused as such.
func TestReplaceRecordsNothingWithoutADelete(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeGKE)
		err   string // what the refusal says
	}{
		{"gone", func(f *fakeGKE) { f.deleted = append(f.deleted, testName(testZone, 0)) }, ""},
		{"not listed by its group", func(f *fakeGKE) { f.groups[0].members = f.groups[0].members[1:] }, "is not a member of node pool " + testPool},
		{"autopilot", func(f *fakeGKE) { f.autopilot = true }, "Autopilot"},
		{"fixed-size pool", func(f *fakeGKE) { f.autoscaling = false }, "fixed-size"},
		{"pool operation", func(f *fakeGKE) { f.addOp("UPGRADE_NODES", "RUNNING", poolLink(testPool)) }, "has GKE operation"},
		{"cluster autorepair", func(f *fakeGKE) {
			f.addOp(opAutoRepair, "PENDING", strings.TrimSuffix(poolLink(testPool), "/nodePools/gpu"))
		}, "has GKE operation"},
		{"deleted by its group", func(f *fakeGKE) { f.groups[0].members[0].Action = "DELETING" }, "is acting on instance " + testName(testZone, 0) + " (DELETING)"},
		{"recreated by its group", func(f *fakeGKE) { f.groups[0].members[0].Action = "RECREATING" }, "is acting on instance " + testName(testZone, 0) + " (RECREATING)"},
	} {
		f := autoscaled(2, testZone, "us-central1-b")
		tc.setup(f)
		recorded, gone := 0, 0
		_, err := testProvider(f).ReplaceWithIntents(t.Context(), testInstance(0), removefirst.Intents{
			Delete: func(string, string, string) error { recorded++; return nil },
			Gone:   func() { gone++ },
		})
		if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) || recorded != 0 || len(f.calls) != 0 {
			t.Fatalf("%s: %v, recorded %d, calls %q; want %q", tc.name, err, recorded, f.calls, tc.err)
		}
		if (gone == 1) != (tc.err == "") || gone > 1 {
			t.Fatalf("%s: gone %d times", tc.name, gone)
		}
	}
}

// A delete Compute Engine refused comes back after the record as a refusal,
// and the instance reads as still in its pool: the record can end with the
// delete not started. A delete whose answer was lost is no refusal, and the
// read of an instance being deleted says nothing. One its group deleted
// itself after the checks, as the cluster autoscaler does, whose delete
// Compute Engine then refused, is a finished replacement: the group no
// longer lists it and Compute Engine has no instance of the name.
func TestReplaceAfterTheRecord(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(*fakeGKE)
		refused bool
		// done is a refused delete answered as finished.
		done bool
		read removefirst.Observation
		// meanwhile is what changes between the checks and the delete.
		meanwhile func(*fakeGKE)
	}{
		{"refused", func(f *fakeGKE) {
			f.deleteErr = refused(&googleapi.Error{Code: http.StatusForbidden, Message: "Required 'compute.instanceGroupManagers.update' permission"})
		}, true, false, removefirst.Listed, nil},
		{"refused under a rate limit", func(f *fakeGKE) {
			f.deleteErr = refused(&googleapi.Error{Code: http.StatusTooManyRequests, Message: "Rate Limit Exceeded"})
		}, true, false, removefirst.Listed, nil},
		{"answer lost", func(f *fakeGKE) { f.slowDelete = true }, false, false, removefirst.Unknown, nil},
		{"connection reset", func(f *fakeGKE) { f.deleteErr = errors.New("connection reset by peer") }, false, false, removefirst.Listed, nil},
		{"deleted by its group meanwhile", func(f *fakeGKE) {
			f.deleteErr = refused(&googleapi.Error{Code: http.StatusBadRequest, Message: "The instance is already being deleted"})
		}, true, false, removefirst.Unknown, func(f *fakeGKE) { f.groups[0].members[1].Action = "DELETING" }},
		{"gone meanwhile", func(f *fakeGKE) {
			f.deleteErr = refused(&googleapi.Error{Code: http.StatusNotFound, Message: "The resource was not found"})
		}, false, true, removefirst.Deleted, func(f *fakeGKE) {
			f.groups[0].members = slices.Delete(f.groups[0].members, 1, 2)
			f.deleted = append(f.deleted, testName(testZone, 1))
		}},
		{"refused, gone from Compute Engine but still in its group", func(f *fakeGKE) {
			f.deleteErr = refused(&googleapi.Error{Code: http.StatusNotFound, Message: "The resource was not found"})
		}, true, false, removefirst.Unknown, func(f *fakeGKE) { f.deleted = append(f.deleted, testName(testZone, 1)) }},
		// After a 5xx the delete may still run: the record stays for the
		// sweep, which reads it deleted.
		{"gone after a server error", func(f *fakeGKE) {
			f.deleteErr = &googleapi.Error{Code: http.StatusServiceUnavailable, Message: "Backend Error"}
		}, false, false, removefirst.Deleted, gone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := autoscaled(3)
			tc.setup(f)
			p := testProvider(f)
			recorded, gone := 0, 0
			_, err := p.ReplaceWithIntents(t.Context(), testInstance(1), removefirst.Intents{
				Delete: func(string, string, string) error {
					recorded++
					if tc.meanwhile != nil {
						tc.meanwhile(f)
					}
					return nil
				},
				Gone: func() { gone++ },
			})
			if recorded != 1 || (err == nil) != tc.done || errors.Is(err, removefirst.ErrRefused) != tc.refused {
				t.Fatalf("recorded %d, %v; want refused %t, done %t", recorded, err, tc.refused, tc.done)
			}
			// Only a delete refused for a machine already gone is one
			// KubeNeuron did not delete.
			if (gone == 1) != tc.done || gone > 1 {
				t.Fatalf("gone %d times", gone)
			}
			if got, err := p.ObserveRemoveFirstDelete(t.Context(), testInstance(1), testPool, testName(testZone, 1)); err != nil || got != tc.read {
				t.Fatalf("read %q, %v; want %q", got, err, tc.read)
			}
		})
	}
}
