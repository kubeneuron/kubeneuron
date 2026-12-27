// SPDX-License-Identifier: Apache-2.0

package controller

// Removing the checkpoint requests of finished incidents (checkpoint_clear.go).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeneuron/kubeneuron/internal/checkpoint"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	kubernetesplatform "github.com/kubeneuron/kubeneuron/internal/platform/kubernetes"
	"github.com/kubeneuron/kubeneuron/internal/store"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

func stampOf(name, incident string) platform.StampedWorkload {
	return platform.StampedWorkload{Namespace: "training", Name: name, UID: "uid-" + name, IncidentID: incident}
}

func setIncidentState(t *testing.T, c *Controller, id string, state types.IncidentState) {
	t.Helper()
	inc, err := c.store.GetIncident(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	inc.State = state
	if err := c.store.UpdateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
}

func assertStamps(t *testing.T, plat *checkpointPlatform, want ...platform.StampedWorkload) {
	t.Helper()
	if got := plat.stamps(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("requests on workloads = %v, want %v", got, want)
	}
}

func assertNotCleared(t *testing.T, plat *checkpointPlatform) {
	t.Helper()
	for _, call := range plat.Calls() {
		if strings.HasPrefix(call, "clear ") {
			t.Fatalf("removal %q, want none", call)
		}
	}
}

// Every way an incident ends, or goes to a person, takes its request off the
// workloads. This process knows neither request: both are found by reading the
// cluster, as after a restart or a change of leader.
func TestCheckpointRequestGoesWhenTheIncidentStops(t *testing.T) {
	for _, state := range []types.IncidentState{
		types.StateResolved, types.StateExpired, types.StateSuperseded, types.StateNeedsHuman,
	} {
		t.Run(string(state), func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, _ := checkpointFixture(t, plat, enabledPolicy())
			plat.stamp(stampOf("train", fixtureIncidentID))
			plat.stamp(stampOf("peer", fixtureIncidentID))
			setIncidentState(t, c, fixtureIncidentID, state)
			if !c.clearCheckpointStamps(t.Context()) {
				t.Fatal("the pass did not see every request")
			}
			assertStamps(t, plat)
		})
	}
}

// A step that is tried again relies on the deadline its request left on the
// workload, so the request stays while the incident goes on, whatever state
// it passes through between two attempts and however old the deadline is.
func TestCheckpointRequestStaysWhileTheIncidentGoesOn(t *testing.T) {
	for _, state := range []types.IncidentState{
		types.StateObserving, types.StateEvaluating, types.StateAwaitingApproval, types.StateExecuting, types.StateVerifying,
	} {
		t.Run(string(state), func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, clock := checkpointFixture(t, plat, enabledPolicy())
			plat.stamp(stampOf("train", fixtureIncidentID))
			setIncidentState(t, c, fixtureIncidentID, state)
			for range 3 {
				if !c.clearCheckpointStamps(t.Context()) {
					t.Fatal("the pass did not see every request")
				}
				clock.Advance(2 * time.Hour)
			}
			assertStamps(t, plat, stampOf("train", fixtureIncidentID))
			assertNotCleared(t, plat)
		})
	}
}

// That an incident goes on is no proof that it ended. If it is gone from the
// store later, as with a new database, its request is one of an incident this
// store does not know.
func TestCheckpointRequestOfAnIncidentNeverSeenClosedStays(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateExecuting)
	c.clearCheckpointStamps(t.Context())
	c.store = &forgetfulStore{Store: c.store}
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat, stampOf("train", fixtureIncidentID))
	assertNotCleared(t, plat)
}

// An installation that does not use the feature has its workloads not read.
func TestNoCheckpointRemovalWhileCoordinationIsOff(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	switchCoordination(c, false)
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	if !c.clearCheckpointStamps(t.Context()) {
		t.Fatal("a feature that is off kept store retention waiting")
	}
	if calls := plat.Calls(); len(calls) != 0 {
		t.Fatalf("calls = %v, want none", calls)
	}
}

// The value names whatever incident the writer put there. One this store does
// not know, and one that only simulates, are left alone.
func TestCheckpointRequestOfAnotherOwnerStays(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	now := time.Now()
	simulated := &types.Incident{
		ID: "inc-sim", Target: types.Target{Node: "n2"}, Class: types.ClassECCDBE, State: types.StateResolved,
		DryRun: true, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
	if err := c.store.CreateIncident(t.Context(), simulated); err != nil {
		t.Fatal(err)
	}
	plat.stamp(stampOf("a", "inc-other-installation"))
	plat.stamp(stampOf("b", "inc-sim"))
	if !c.clearCheckpointStamps(t.Context()) {
		t.Fatal("the pass did not see every request")
	}
	assertStamps(t, plat, stampOf("a", "inc-other-installation"), stampOf("b", "inc-sim"))
	assertNotCleared(t, plat)
}

// A store that was replaced knows none of the incidents before it. What
// carries the mark of this installation is cleared all the same: by the next
// pass, and by the last one after the switch-off. The rest stays.
func TestMarkedCheckpointStampsGoWithoutTheirIncident(t *testing.T) {
	foreign := []platform.StampedWorkload{noticeStamp("other", "inc-foreign", 2), stampOf("train", "inc-foreign")}
	fill := func(plat *checkpointPlatform) {
		for _, s := range foreign {
			plat.stamp(s)
		}
		plat.stampOwn(stampOf("other", "inc-lost"))
		plat.stampOwn(noticeStamp("train", "inc-lost", 1))
	}
	t.Run("pass", func(t *testing.T) {
		plat := &checkpointPlatform{}
		c, _, _ := checkpointFixture(t, plat, advisoryPolicy())
		fill(plat)
		if !c.clearCheckpointStamps(t.Context()) {
			t.Fatal("the pass did not see every stamp")
		}
		assertStamps(t, plat, foreign...)
	})
	t.Run("switch-off", func(t *testing.T) {
		plat := &checkpointPlatform{}
		c, _, kube := cleanupFixture(t, plat, firstSwitchOff)
		fill(plat)
		c.finishCheckpointCoordination(t.Context())
		assertStamps(t, plat, foreign...)
		assertReported(t, kube, firstSwitchOff)
	})
}

// An installation that is removed with its data kept and then installed again has
// the same store and a new UID. A stamp its uninstall could not remove carries
// the old mark. The store still knows the incident, so the incident decides:
// the mark matters only for one the store does not know.
func TestReinstallClearsStampsWithItsOldMark(t *testing.T) {
	stamped := func(name, incident string) *corev1.Pod {
		mark := checkpoint.InstallationMark("uid-old", incident)
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "training", Name: name, UID: ktypes.UID("uid-" + name), Annotations: map[string]string{
			checkpoint.AnnotationIncident:             incident,
			checkpoint.AnnotationDeadlineAt:           "2026-09-29T11:00:00Z",
			checkpoint.AnnotationInstallation:         mark,
			checkpoint.AnnotationAdvisory:             checkpoint.AdvisoryValue,
			checkpoint.AnnotationAdvisoryAt:           "2026-09-29T09:00:00Z",
			checkpoint.AnnotationAdvisoryIncident:     incident,
			checkpoint.AnnotationAdvisoryRound:        "1",
			checkpoint.AnnotationAdvisoryInstallation: mark,
		}}}
	}
	for _, tc := range []struct {
		state   types.IncidentState
		cleared bool
	}{{types.StateResolved, true}, {types.StateAwaitingApproval, false}} {
		t.Run(string(tc.state), func(t *testing.T) {
			client := fake.NewClientset(stamped("train", fixtureIncidentID), stamped("other", "inc-unknown"))
			plat := podAPIPlatform(t, client)
			plat.ConfigureInstallation("uid-new")
			c, _, _ := checkpointFixture(t, plat, advisoryPolicy())
			setApprovalRound(t, c, fixtureIncidentID, 1)
			setIncidentState(t, c, fixtureIncidentID, tc.state)
			if !c.clearCheckpointStamps(t.Context()) {
				t.Fatal("the pass did not see every stamp")
			}
			for name, cleared := range map[string]bool{"train": tc.cleared, "other": false} {
				pod, err := client.CoreV1().Pods("training").Get(t.Context(), name, metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range checkpoint.RequestAnnotations {
					before := stamped(name, "inc").Annotations[key] != ""
					if _, present := pod.Annotations[key]; present != (before && !cleared) {
						t.Errorf("%s: %s present = %v", name, key, present)
					}
				}
				if checkpoint.IsAdvisoryWithdrawn(pod.Annotations) != cleared {
					t.Errorf("%s: notice withdrawn = %v, want %v", name, !cleared, cleared)
				}
			}
		})
	}
}

// 1.0.0-rc.1 and rc.2 took any text as a fault class, which is part of the
// incident ID, and wrote no mark. Once such an incident is closed its request
// and its notice go like every other. A value of that kind that the store does
// not know stays, also with our mark beside it, and is not logged.
func TestStampsOfAnOlderReleasesIncidentGo(t *testing.T) {
	const old, planted = "GPU lost/é-n1-0123abcd", "planted\nvalue"
	stamped := func(name, incident, mark string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "training", Name: name, UID: ktypes.UID("uid-" + name), Annotations: map[string]string{
			checkpoint.AnnotationIncident:             incident,
			checkpoint.AnnotationDeadlineAt:           "2026-09-29T11:00:00Z",
			checkpoint.AnnotationInstallation:         mark,
			checkpoint.AnnotationAdvisory:             checkpoint.AdvisoryValue,
			checkpoint.AnnotationAdvisoryAt:           "2026-09-29T09:00:00Z",
			checkpoint.AnnotationAdvisoryIncident:     incident,
			checkpoint.AnnotationAdvisoryRound:        "1",
			checkpoint.AnnotationAdvisoryInstallation: mark,
		}}}
	}
	client := fake.NewClientset(stamped("train", old, ""), stamped("other", planted, checkpoint.InstallationMark("cr-1", planted)))
	plat := podAPIPlatform(t, client)
	plat.ConfigureInstallation("cr-1")
	c, _, clock := checkpointFixture(t, plat, advisoryPolicy())
	var logged bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logged, nil))
	now := clock.Now()
	if err := c.store.CreateIncident(t.Context(), &types.Incident{
		ID: old, Target: types.Target{Node: "n1"}, Class: "GPU lost/é", State: types.StateResolved,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if !c.clearCheckpointStamps(t.Context()) {
		t.Fatal("the pass did not see every stamp")
	}
	for name, cleared := range map[string]bool{"train": true, "other": false} {
		pod, err := client.CoreV1().Pods("training").Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, present := pod.Annotations[checkpoint.AnnotationIncident]; present == cleared {
			t.Errorf("%s: request present = %v", name, present)
		}
		if checkpoint.IsAdvisoryWithdrawn(pod.Annotations) != cleared {
			t.Errorf("%s: notice withdrawn = %v, want %v", name, !cleared, cleared)
		}
	}
	if log := logged.String(); strings.Contains(log, "planted") || strings.Contains(log, "GPU lost") {
		t.Errorf("the value of an annotation is logged: %s", log)
	} else if !strings.Contains(log, "workload=training/train") {
		t.Errorf("the log does not name the workload: %s", log)
	}
	// A failed write is logged with the same names.
	logged.Reset()
	for _, id := range []string{old, "gpu-lost-n1-0123abcd"} {
		c.logCheckpointClear(platform.StampedWorkload{Namespace: "training", Name: "train", UID: "uid-1", IncidentID: id}, errors.New("refused"))
	}
	if log := logged.String(); strings.Count(log, "workload=training/train") != 2 || strings.Contains(log, "GPU lost") ||
		!strings.Contains(log, "incident=gpu-lost-n1-0123abcd") {
		t.Errorf("log of the failed writes: %s", log)
	}
}

// podAPIPlatform is the production platform adapter over the Pods of client.
func podAPIPlatform(t *testing.T, client *fake.Clientset) *kubernetesplatform.Platform {
	t.Helper()
	return platformOver(t, func(w http.ResponseWriter, r *http.Request) {
		var result any
		var err error
		namespace, name, named := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/"), "/pods/")
		pods := client.CoreV1().Pods(namespace)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/pods":
			result, err = client.CoreV1().Pods("").List(r.Context(), metav1.ListOptions{})
		case r.Method == http.MethodGet && named:
			result, err = pods.Get(r.Context(), name, metav1.GetOptions{})
		case r.Method == http.MethodPatch && named:
			var body []byte
			if body, err = io.ReadAll(r.Body); err == nil {
				result, err = pods.Patch(r.Context(), name, ktypes.PatchType(r.Header.Get("Content-Type")), body, metav1.PatchOptions{})
			}
		default:
			err = fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if err != nil {
			t.Error(err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(result); err != nil {
			t.Error(err)
		}
	})
}

// platformOver is the production platform adapter with api as its API server.
func platformOver(t *testing.T, api http.HandlerFunc) *kubernetesplatform.Platform {
	t.Helper()
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	config := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: %s\ncontexts:\n- name: test\n  context:\n    cluster: test\ncurrent-context: test\n", server.URL)
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	plat, err := kubernetesplatform.New(path)
	if err != nil {
		t.Fatal(err)
	}
	return plat
}

// The process that wrote a stamp learns of its mark from the next full read,
// so it clears it too if the store is replaced while it runs. What it writes
// afterwards does not undo that.
func TestMarkOfACheckpointStampIsLearnedAndKept(t *testing.T) {
	s := stampOf("train", "inc-lost")
	for name, notes := range map[string][]platform.ListedStamp{
		"learned": {{StampedWorkload: s}, {StampedWorkload: s, Own: true}},
		"kept":    {{StampedWorkload: s, Own: true}, {StampedWorkload: s}},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, clock := checkpointFixture(t, plat, enabledPolicy())
			c.clearCheckpointStamps(t.Context())
			clock.Advance(time.Second)
			plat.stamp(s)
			for _, n := range notes {
				c.checkpointStamps.note(n)
			}
			c.clearCheckpointStamps(t.Context())
			assertStamps(t, plat)
		})
	}
}

// The mark says whose a stamp is, not that it is over.
func TestMarkedCheckpointStampStaysWhileItsIncidentGoesOn(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, clock := checkpointFixture(t, plat, advisoryPolicy())
	setApprovalRound(t, c, fixtureIncidentID, 1)
	now := time.Now()
	if err := c.store.CreateIncident(t.Context(), &types.Incident{
		ID: "inc-sim", Target: types.Target{Node: "n2"}, Class: types.ClassECCDBE, State: types.StateResolved,
		DryRun: true, OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	simulated, request, notice := stampOf("a", "inc-sim"), stampOf("b", fixtureIncidentID), noticeStamp("c", fixtureIncidentID, 1)
	awaited := stampOf("d", "inc-lost")
	for _, s := range []platform.StampedWorkload{simulated, request, notice, awaited} {
		plat.stampOwn(s)
	}
	waiting, done := context.WithCancel(t.Context())
	defer done()
	c.checkpointStamps.await(waiting, awaited)
	for range 2 {
		c.clearCheckpointStamps(t.Context())
		assertStamps(t, plat, simulated, request, notice, awaited)
		clock.Advance(checkpointListEvery)
	}
	done()
	waitNotAwaited(t, c, awaited)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat, simulated, request, notice)
}

// An incident can close while its step still waits. The request goes then, not
// when the wait is over, and a request sent in between two full reads is found
// without another one.
func TestCheckpointRequestGoesDuringTheWait(t *testing.T) {
	plat := &checkpointPlatform{}
	plat.workloads = []platform.Workload{optedIn("train", true)}
	c, inc, clock := checkpointFixture(t, plat, enabledPolicy())
	if !c.clearCheckpointStamps(t.Context()) {
		t.Fatal("the pass did not see every request")
	}
	plat.observe = func(w platform.Workload, pass int) checkpoint.Observation {
		if pass == 1 {
			assertStamps(t, plat, stampOf("train", fixtureIncidentID))
			setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
			c.clearCheckpointStamps(t.Context())
			assertStamps(t, plat)
		}
		clock.Advance(time.Hour)
		return checkpoint.Observation{Found: true, UID: w.UID, Annotations: w.Annotations}
	}
	step := &disruptivePlaybook().Steps[0]
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	if _, err := c.coordinateCheckpoint(ctx, inc, step, "drain", nil); err != nil {
		t.Fatal(err)
	}
	if plat.observes["train"] == 0 {
		t.Fatal("the step did not wait")
	}
	if n := strings.Count(strings.Join(plat.Calls(), "\n"), "list stamps"); n != 1 {
		t.Fatalf("read every workload %d times, want once", n)
	}
}

// The API server may apply a write whose answer is lost.
func TestCheckpointRequestWithALostAnswerGoes(t *testing.T) {
	plat := &checkpointPlatform{}
	c, inc, _ := checkpointFixture(t, plat, enabledPolicy())
	c.clearCheckpointStamps(t.Context())
	plat.request = func(w platform.Workload, req checkpoint.Request, _ int) (checkpoint.Request, error) {
		plat.stamp(stampOf(w.Name, req.IncidentID))
		return checkpoint.Request{}, context.DeadlineExceeded
	}
	_, outcome := c.requestCheckpoint(t.Context(), plat, enabledPolicy(), inc, "n1", optedIn("train", true), checkpoint.Request{IncidentID: inc.ID}, time.Time{})
	if outcome != checkpoint.OutcomeUnreachable {
		t.Fatalf("outcome = %q", outcome)
	}
	setIncidentState(t, c, inc.ID, types.StateResolved)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat)
}

// A failed removal blocks nothing, is logged once, and is tried again, also
// when retention removes the incident in between.
func TestFailedCheckpointRequestRemovalIsRetried(t *testing.T) {
	for name, failure := range map[string]error{
		"conflict":  fmt.Errorf("%w: training/train", platform.ErrCheckpointConflict),
		"forbidden": errors.New("pods is forbidden"),
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			plat.clear = func(s platform.StampedWorkload, attempt int) error {
				if s.Name == "train" && attempt < 3 {
					return failure
				}
				return nil
			}
			c, _, _ := checkpointFixture(t, plat, enabledPolicy())
			var logs bytes.Buffer
			c.log = slog.New(slog.NewTextHandler(&logs, nil))
			plat.stamp(stampOf("other", fixtureIncidentID))
			plat.stamp(stampOf("train", fixtureIncidentID))
			setIncidentState(t, c, fixtureIncidentID, types.StateResolved)

			if !c.clearCheckpointStamps(t.Context()) {
				t.Fatal("a failed removal kept store retention waiting")
			}
			assertStamps(t, plat, stampOf("train", fixtureIncidentID))
			c.store = &forgetfulStore{Store: c.store}
			c.clearCheckpointStamps(t.Context())
			c.clearCheckpointStamps(t.Context())
			assertStamps(t, plat)
			if n := strings.Count(logs.String(), "could not remove a request"); n != 1 {
				t.Fatalf("logged the failure %d times, want once:\n%s", n, logs.String())
			}
			c.clearCheckpointStamps(t.Context())
			if n := plat.clears[stampOf("train", fixtureIncidentID)]; n != 3 {
				t.Fatalf("%d removals, want no more after the one that worked", n)
			}
		})
	}
}

// The full read that finds a request again does not undo what is known of it:
// its incident was closed, and may be past retention by now.
func TestAnotherListKeepsWhatIsKnownOfACheckpointRequest(t *testing.T) {
	plat := &checkpointPlatform{}
	plat.clear = func(_ platform.StampedWorkload, attempt int) error {
		if attempt == 1 {
			return errors.New("pods is forbidden")
		}
		return nil
	}
	c, _, clock := checkpointFixture(t, plat, enabledPolicy())
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat, stampOf("train", fixtureIncidentID))
	c.store = &forgetfulStore{Store: c.store}
	clock.Advance(checkpointListEvery)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat)
}

// forgetfulStore is a store whose retention removed every incident.
type forgetfulStore struct{ store.Store }

func (*forgetfulStore) ListIncidents(context.Context, store.IncidentFilter) ([]*types.Incident, error) {
	return nil, nil
}

func (*forgetfulStore) GetIncident(context.Context, string) (*types.Incident, error) {
	return nil, store.ErrNotFound
}

// staleStore lists an incident as it was before somebody resumed it, or fails.
type staleStore struct {
	store.Store
	listed  types.IncidentState
	listErr error
	getErr  error
	// trailErr fails the reads of the audit trail.
	trailErr error
}

func (s *staleStore) DecisionTrail(ctx context.Context, id string) ([]*types.AuditEntry, error) {
	if s.trailErr != nil {
		return nil, s.trailErr
	}
	return s.Store.DecisionTrail(ctx, id)
}

func (s *staleStore) AuditMatches(ctx context.Context, id string, f store.AuditFilter) ([]*types.AuditEntry, error) {
	if s.trailErr != nil {
		return nil, s.trailErr
	}
	return s.Store.AuditMatches(ctx, id, f)
}

func (s *staleStore) ListIncidents(ctx context.Context, f store.IncidentFilter) ([]*types.Incident, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	rows, err := s.Store.ListIncidents(ctx, f)
	for _, inc := range rows {
		inc.State = s.listed
	}
	return rows, err
}

func (s *staleStore) GetIncident(ctx context.Context, id string) (*types.Incident, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.Store.GetIncident(ctx, id)
}

// The removal decides on the incident as it is at that moment, not as the pass
// listed it: a resumed incident may have asked again since.
func TestResumedIncidentKeepsItsCheckpointRequest(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateExecuting)
	c.store = &staleStore{Store: c.store, listed: types.StateNeedsHuman}
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat, stampOf("train", fixtureIncidentID))
	assertNotCleared(t, plat)
}

// A pass that lists an incident as closed knows its stamps as ours, also when
// it can read the incident no second time and retention deletes it before the
// next pass.
func TestCheckpointPassRemembersTheIncidentsItListedClosed(t *testing.T) {
	for name, stamp := range map[string]platform.StampedWorkload{
		"request": stampOf("train", fixtureIncidentID),
		"notice":  noticeStamp("train", fixtureIncidentID, 1),
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, _ := checkpointFixture(t, plat, enabledPolicy())
			plat.stamp(stamp)
			working := c.store
			c.store = &staleStore{Store: working, listed: types.StateResolved, getErr: errors.New("store is down")}
			c.clearCheckpointStamps(t.Context())
			assertStamps(t, plat, stamp)
			c.store = &forgetfulStore{Store: working}
			c.clearCheckpointStamps(t.Context())
			assertStamps(t, plat)
		})
	}
}

// A store that does not answer says nothing about an incident.
func TestCheckpointRequestStaysWhenTheIncidentCannotBeRead(t *testing.T) {
	for name, broken := range map[string]*staleStore{
		"list": {listErr: errors.New("store is down")},
		"get":  {listed: types.StateResolved, getErr: errors.New("store is down")},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, _ := checkpointFixture(t, plat, enabledPolicy())
			plat.stamp(stampOf("train", fixtureIncidentID))
			setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
			working := c.store
			broken.Store = working
			c.store = broken
			if c.clearCheckpointStamps(t.Context()) {
				t.Fatal("a pass that could not read an incident says it did")
			}
			assertStamps(t, plat, stampOf("train", fixtureIncidentID))
			c.store = working
			c.clearCheckpointStamps(t.Context())
			assertStamps(t, plat)
		})
	}
}

// Store retention waits until the requests were read once: it could otherwise
// remove the incident that says a request may go.
func TestFirstJanitorPassWaitsForTheCheckpointRequests(t *testing.T) {
	plat := &checkpointPlatform{stampErr: errors.New("apiserver unavailable")}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	c.reconcileEvery = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.runJanitors(ctx) }()
	defer func() { cancel(); <-done }()

	select {
	case <-c.FirstJanitorPass():
		t.Fatal("FirstJanitorPass closed after passes that could not list the requests")
	case <-time.After(100 * time.Millisecond):
	}
	plat.mu.Lock()
	plat.stampErr = nil
	plat.mu.Unlock()
	select {
	case <-c.FirstJanitorPass():
	case <-time.After(10 * time.Second):
		t.Fatal("FirstJanitorPass did not close after a pass that listed the requests")
	}
	assertStamps(t, plat)
}

// The full read is repeated: another process may have written a request that
// this one never knew of.
func TestCheckpointRequestsAreListedAgain(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, clock := checkpointFixture(t, plat, enabledPolicy())
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	c.clearCheckpointStamps(t.Context())
	plat.stamp(stampOf("train", fixtureIncidentID))
	clock.Advance(checkpointListEvery - time.Second)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat, stampOf("train", fixtureIncidentID))
	clock.Advance(time.Second)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat)
}

// A step that waits on the live request of another incident keeps it on the
// workload until it is done, although that incident closed.
func TestAwaitedCheckpointRequestStaysUntilTheWaitEnds(t *testing.T) {
	plat := &checkpointPlatform{}
	c, inc, clock := checkpointFixture(t, plat, enabledPolicy())
	now := time.Now()
	if err := c.store.CreateIncident(t.Context(), &types.Incident{
		ID: "inc-first", Target: types.Target{Node: "n2"}, Class: types.ClassECCDBE, State: types.StateResolved,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	first := stampOf("train", "inc-first")
	plat.stamp(first)
	live := checkpoint.Request{IncidentID: "inc-first", RequestedAt: clock.Now(), DeadlineAt: clock.Now().Add(time.Minute)}
	plat.request = refuseLikeAdapter(live.Annotations())

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tr, outcome := c.requestCheckpoint(ctx, plat, enabledPolicy(), inc, "n1", optedIn("train", true),
		checkpoint.Request{IncidentID: inc.ID, RequestedAt: clock.Now(), DeadlineAt: clock.Now().Add(time.Hour)}, time.Time{})
	if outcome != "" || !tr.foreign {
		t.Fatalf("tracked %+v, outcome %q; want the other incident's request honored", tr, outcome)
	}
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat, first)

	cancel()
	waitNotAwaited(t, c, first)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat)
}

func waitNotAwaited(t *testing.T, c *Controller, s platform.StampedWorkload) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); c.checkpointStamps.isAwaited(s); {
		if time.Now().After(deadline) {
			t.Fatal("the request is still awaited after the step ended")
		}
		time.Sleep(time.Millisecond)
	}
}

// While a request is being written nothing is removed, and the pass does not
// wait for it. That is no failure to report.
func TestCheckpointRemovalDoesNotWaitForAWrite(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	var logs bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&logs, nil))
	c.checkpointStamps.stamping.RLock()
	c.clearCheckpointStamps(t.Context())
	assertNotCleared(t, plat)
	if logs.Len() != 0 {
		t.Fatalf("logged: %s", logs.String())
	}
	c.checkpointStamps.stamping.RUnlock()
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat)
}

// Every removal has its own short deadline.
func TestCheckpointRemovalIsBounded(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, _ := checkpointFixture(t, plat, enabledPolicy())
	plat.stamp(stampOf("train", fixtureIncidentID))
	setIncidentState(t, c, fixtureIncidentID, types.StateResolved)
	checked := map[string]bool{}
	plat.seen = func(ctx context.Context, call string) {
		limit := checkpointClearBudget
		if strings.HasPrefix(call, "clear ") {
			limit = checkpointClearTimeout
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > limit {
			t.Errorf("%s: deadline %v, want one within %v", call, deadline, limit)
		}
		checked[strings.Fields(call)[0]] = true
	}
	c.clearCheckpointStamps(t.Context())
	if !checked["list"] || !checked["clear"] {
		t.Fatalf("calls seen: %v", checked)
	}
}

// A person who takes over a cloud interruption does not stop the cloud: the
// request stands until the deadline. A notice that is over takes it off.
func TestCloudInterruptionKeepsItsRequestUntilTheDeadline(t *testing.T) {
	plat := &checkpointPlatform{}
	c, _, clock := checkpointFixture(t, plat, enabledPolicy())
	now := time.Now()
	inc := &types.Incident{
		ID: "inc-cloud", Target: types.Target{Node: "n2"}, Class: types.ClassCloudInterruption, State: types.StateVerifying,
		OpenedAt: now, UpdatedAt: now, StateChangedAt: now,
	}
	if err := c.store.CreateIncident(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	c.recordWarning(t.Context(), inc, interruptionNotice{}, clock.Now(), clock.Now().Add(time.Minute), 1, "asked")
	stamp := stampOf("train", inc.ID)
	plat.stamp(stamp)

	setIncidentState(t, c, inc.ID, types.StateNeedsHuman)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat, stamp)
	// A deadline that cannot be read is not one that has passed.
	working := c.store
	c.store = &staleStore{Store: working, listed: types.StateNeedsHuman, trailErr: errors.New("store is down")}
	if c.clearCheckpointStamps(t.Context()) {
		t.Error("a pass that could not read the deadline says it did")
	}
	assertStamps(t, plat, stamp)
	c.store = working
	setIncidentState(t, c, inc.ID, types.StateResolved)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat)

	plat.stamp(stamp)
	c.checkpointStamps.note(platform.ListedStamp{StampedWorkload: stamp})
	setIncidentState(t, c, inc.ID, types.StateNeedsHuman)
	clock.Advance(time.Minute)
	c.clearCheckpointStamps(t.Context())
	assertStamps(t, plat)
}

// A step that ended while it waited for a removal writes nothing any more.
func TestNoCheckpointRequestFromAnEndedStep(t *testing.T) {
	plat := &checkpointPlatform{}
	c, inc, _ := checkpointFixture(t, plat, enabledPolicy())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.stampCheckpoint(ctx, plat, enabledPolicy(), "n1", optedIn("train", true), checkpoint.Request{IncidentID: inc.ID}, time.Time{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("stampCheckpoint() error = %v", err)
	}
	if calls := plat.Calls(); len(calls) != 0 {
		t.Fatalf("calls = %v, want none", calls)
	}
}

// A step pinned to the configuration of before the switch-off writes nothing.
func TestNoCheckpointRequestAfterTheSwitchOff(t *testing.T) {
	plat := &checkpointPlatform{}
	c, inc, _ := checkpointFixture(t, plat, enabledPolicy())
	pinned := c.pinRuntimeConfig(t.Context())
	c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.Checkpoint.Enabled = false })
	_, outcome := c.requestCheckpoint(pinned, plat, enabledPolicy(), inc, "n1", optedIn("train", true), checkpoint.Request{IncidentID: inc.ID}, time.Time{})
	if outcome != checkpoint.OutcomeSkipped {
		t.Fatalf("outcome = %q, want skipped", outcome)
	}
	if calls := plat.Calls(); len(calls) != 0 {
		t.Fatalf("calls = %v, want none", calls)
	}
}
