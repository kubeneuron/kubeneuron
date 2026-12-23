// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeneuron/kubeneuron/internal/inventory"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/pkg/types"
)

const noPassYet = "no janitor pass has ended yet"

// An installation that never used the feature waits as well while its
// inventory summary cannot be read from the start: the summary would say
// whether checkpoint requests are to be cleared. The gap names that read
// after every pass, although the log has its error only once, and the wait
// ends by itself with the first pass that reads the summary.
func TestRetentionWaitsForAnUnreadableSummaryAndNamesIt(t *testing.T) {
	for name, tc := range map[string]struct {
		breakIt func(ctx context.Context, kube *fake.Clientset) error
		repair  func(ctx context.Context, kube *fake.Clientset) error
		want    string
	}{
		"missing": {
			breakIt: func(ctx context.Context, kube *fake.Clientset) error {
				return kube.CoreV1().ConfigMaps("kube-neuron").Delete(ctx, "fleet"+inventory.Suffix, metav1.DeleteOptions{})
			},
			repair: func(ctx context.Context, kube *fake.Clientset) error {
				_, err := kube.CoreV1().ConfigMaps("kube-neuron").Create(ctx, firstAlertSummary("uid-a"), metav1.CreateOptions{})
				return err
			},
			want: `inventory summary: configmaps "fleet` + inventory.Suffix + `" not found`,
		},
		"another installation's": {
			breakIt: func(ctx context.Context, kube *fake.Clientset) error {
				_, err := kube.CoreV1().ConfigMaps("kube-neuron").Update(ctx, firstAlertSummary("uid-b"), metav1.UpdateOptions{})
				return err
			},
			repair: func(ctx context.Context, kube *fake.Clientset) error {
				_, err := kube.CoreV1().ConfigMaps("kube-neuron").Update(ctx, firstAlertSummary("uid-a"), metav1.UpdateOptions{})
				return err
			},
			want: "inventory summary: inventory ConfigMap belongs to another installation",
		},
	} {
		t.Run(name, func(t *testing.T) {
			plat := &checkpointPlatform{}
			c, _, kube := cleanupFixture(t, plat, "")
			if err := tc.breakIt(t.Context(), kube); err != nil {
				t.Fatal(err)
			}
			if got := c.JanitorGaps(); got != noPassYet {
				t.Fatalf("before any pass: %q, want %q", got, noPassYet)
			}
			c.reconcileEvery = 10 * time.Millisecond
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { defer close(done); c.runJanitors(ctx) }()
			defer func() { cancel(); <-done }()

			// More than one pass: the log names the error only in the first.
			for passes := 0; passes < 3; {
				select {
				case <-c.FirstJanitorPass():
					t.Fatal("retention may start although the summary was never read")
				case <-time.After(20 * time.Millisecond):
				}
				if got := c.JanitorGaps(); got == tc.want {
					passes++
				} else if got != noPassYet {
					t.Fatalf("gaps = %q, want %q", got, tc.want)
				}
			}
			if calls := plat.Calls(); slices.Contains(calls, "list stamps") {
				t.Fatalf("calls = %v: the workloads were read without the operator's word", calls)
			}

			if err := tc.repair(t.Context(), kube); err != nil {
				t.Fatal(err)
			}
			select {
			case <-c.FirstJanitorPass():
			case <-time.After(10 * time.Second):
				t.Fatalf("retention may not start although the summary is readable; gaps = %q", c.JanitorGaps())
			}
		})
	}
}

// gapPlatform fails the listings of the node janitors on demand.
type gapPlatform struct {
	*checkpointPlatform
	platform.CordonJanitor
	platform.NodeTainter
	nodes, cordons, taints error
	cordoned               []platform.CordonedNode
}

func (p *gapPlatform) WithJanitorNodeSnapshot(ctx context.Context) (context.Context, error) {
	return ctx, p.nodes
}

func (p *gapPlatform) CordonedNodes(context.Context) ([]platform.CordonedNode, error) {
	return p.cordoned, p.cordons
}

func (p *gapPlatform) DegradedTaintedNodes(context.Context) ([]string, error) { return nil, p.taints }

// Every read whose failure keeps a pass from counting is named with its
// error, so the wait of the store retention can be explained.
func TestAnIncompleteJanitorPassNamesTheReadThatFailed(t *testing.T) {
	broken := errors.New("the API server does not answer")
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, c *Controller, p *gapPlatform, kube *fake.Clientset)
		want    string
	}{
		"nodes": {
			prepare: func(_ *testing.T, _ *Controller, p *gapPlatform, _ *fake.Clientset) { p.nodes = broken },
			want:    "nodes: " + broken.Error(),
		},
		"cordoned nodes": {
			prepare: func(_ *testing.T, _ *Controller, p *gapPlatform, _ *fake.Clientset) { p.cordons = broken },
			want:    "cordoned nodes: " + broken.Error(),
		},
		"incidents of node holds": {
			prepare: func(t *testing.T, c *Controller, p *gapPlatform, kube *fake.Clientset) {
				askForCleanup(t, kube, "")
				p.cordoned = []platform.CordonedNode{{Name: "n1", Owners: []string{fixtureIncidentID}}}
				c.store = &staleStore{Store: c.store, listErr: broken}
			},
			want: "incidents of node holds: " + broken.Error(),
		},
		"degraded-node taints": {
			prepare: func(_ *testing.T, _ *Controller, p *gapPlatform, _ *fake.Clientset) { p.taints = broken },
			want:    "degraded-node taints: " + broken.Error(),
		},
		"open incidents": {
			prepare: func(t *testing.T, c *Controller, _ *gapPlatform, kube *fake.Clientset) {
				askForCleanup(t, kube, "")
				c.mutateRuntimeConfig(func(rc *RuntimeConfig) { rc.DegradedTaint = DegradedTaintPolicy{Enabled: true} })
				c.store = &staleStore{Store: c.store, listErr: broken}
			},
			want: "open incidents: " + broken.Error(),
		},
		"workloads, feature on": {
			prepare: func(_ *testing.T, c *Controller, p *gapPlatform, _ *fake.Clientset) {
				switchCoordination(c, true)
				p.stampErr = broken
			},
			want: gapWorkloads + ": " + broken.Error(),
		},
		"workloads, clean-up": {
			prepare: func(_ *testing.T, _ *Controller, p *gapPlatform, _ *fake.Clientset) { p.stampErr = broken },
			want:    "checkpoint requests and notices to clear: " + broken.Error(),
		},
		"incidents of stamps, feature on": {
			prepare: func(_ *testing.T, c *Controller, p *gapPlatform, _ *fake.Clientset) {
				switchCoordination(c, true)
				p.stamp(stampOf("train", fixtureIncidentID))
				c.store = &staleStore{Store: c.store, listErr: broken}
			},
			want: gapStampIncidents + ": " + broken.Error(),
		},
		"incident of one stamp": {
			prepare: func(_ *testing.T, c *Controller, p *gapPlatform, _ *fake.Clientset) {
				p.stamp(stampOf("train", fixtureIncidentID))
				c.store = &staleStore{Store: c.store, getErr: broken, listed: types.StateResolved}
			},
			want: gapStampIncidents + ": " + broken.Error(),
		},
		"published configuration, notices": {
			prepare: func(_ *testing.T, c *Controller, p *gapPlatform, _ *fake.Clientset) {
				switchCoordination(c, true)
				notice := stampOf("train", fixtureIncidentID)
				notice.Round = 1
				p.stamp(notice)
				c.ConfigurePublishedConfig(fake.NewClientset().CoreV1().ConfigMaps("kube-neuron"), "fleet")
			},
			want: gapPublishedConfig + `: read ConfigMap fleet` + runtimeConfigSuffix,
		},
		"published configuration, clean-up": {
			prepare: func(_ *testing.T, c *Controller, _ *gapPlatform, _ *fake.Clientset) {
				c.ConfigurePublishedConfig(fake.NewClientset().CoreV1().ConfigMaps("kube-neuron"), "fleet")
			},
			want: gapPublishedConfig + `: read ConfigMap fleet` + runtimeConfigSuffix,
		},
		"published configuration not loaded": {
			prepare: func(_ *testing.T, c *Controller, _ *gapPlatform, _ *fake.Clientset) {
				c.ConfigurePublishedConfig(fake.NewClientset(&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "fleet" + runtimeConfigSuffix, Namespace: "kube-neuron"},
					Data:       map[string]string{"config-digest": "newer"},
				}).CoreV1().ConfigMaps("kube-neuron"), "fleet")
			},
			want: gapPublishedConfig + ": the controller has not loaded it yet",
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := &gapPlatform{checkpointPlatform: &checkpointPlatform{}}
			c, _, kube := cleanupFixture(t, p.checkpointPlatform, firstSwitchOff)
			c.platform = p
			tc.prepare(t, c, p, kube)
			ctx := c.pinRuntimeConfig(t.Context())
			cordons, taints := c.reconcileNodeHolds(ctx)
			stamps := c.clearCheckpointStamps(ctx)
			stamps = c.finishCheckpointCoordination(ctx) && stamps
			c.janitorGaps.passEnded()
			if cordons && taints && stamps {
				t.Fatal("the pass counts as complete")
			}
			if got := c.JanitorGaps(); !strings.HasPrefix(got, tc.want) || strings.Contains(got, ";") {
				t.Fatalf("gaps = %q, want only %q", got, tc.want)
			}
		})
	}
}

// A pass that coordination is switched on in has read the workloads under
// neither setting, and no read of it failed.
func TestAPassThatCoordinationIsSwitchedOnInNamesTheGap(t *testing.T) {
	c, _, _ := cleanupFixture(t, &checkpointPlatform{}, "")
	pinned := c.pinRuntimeConfig(t.Context())
	switchCoordination(c, true)
	if c.finishCheckpointCoordination(pinned) {
		t.Fatal("the pass counts as complete")
	}
	c.janitorGaps.passEnded()
	want := gapWorkloads + ": checkpoint coordination was switched on during the pass"
	if got := c.JanitorGaps(); got != want {
		t.Fatalf("gaps = %q, want %q", got, want)
	}
}

// The text is that of the last pass that missed something: all of it, each
// read once with its first error, and nothing of the passes before.
func TestJanitorGapsAreThoseOfTheLastIncompletePass(t *testing.T) {
	var g janitorGaps
	g.passEnded()
	if got := g.text(); got != noPassYet {
		t.Fatalf("after a complete pass: %q", got)
	}
	g.missed("nodes", "first")
	g.missed("open incidents", "locked")
	g.missed("nodes", "second")
	if got := g.text(); got != noPassYet {
		t.Fatalf("during the pass: %q", got)
	}
	g.passEnded()
	if got, want := g.text(), "nodes: first; open incidents: locked"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	g.missed("nodes", "third")
	g.passEnded()
	if got, want := g.text(), "nodes: third"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
