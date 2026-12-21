// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/kubeneuron/kubeneuron/internal/cloud/addfirst"
	"github.com/kubeneuron/kubeneuron/internal/cloud/poolmarker"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/recoverymode"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

var (
	_ platform.SuccessorNodeRecycler   = (*Platform)(nil)
	_ platform.SuccessorDeleteRecorder = (*Platform)(nil)
	_ platform.SuccessorDeleteIntents  = (*Platform)(nil)
	_ platform.PinnedInstanceReader    = (*Platform)(nil)
	_ platform.PoolNodeLister          = (*Platform)(nil)
	_ platform.PoolSizeRecorder        = (*Platform)(nil)
)

func (p *Platform) successorProvider() (cloud.SuccessorProvider, error) {
	provider, ok := p.recycler.(cloud.SuccessorProvider)
	declared, hasCaps := p.recycler.(interface{ Capabilities() cloud.Capabilities })
	if !ok || !hasCaps || !declared.Capabilities().AddFirst {
		return nil, fmt.Errorf("%w: the cloud provider cannot prepare a successor", cloud.ErrAddFirstUnavailable)
	}
	return provider, nil
}

type addFirstChecker interface {
	CheckAddFirst(context.Context, string) error
}

func checkAddFirstInZone(ctx context.Context, checker addFirstChecker, instance string, zone recoverymode.SuccessorZone, zones *[]string) error {
	if aware, ok := checker.(interface {
		CheckAddFirstInZone(context.Context, string, recoverymode.SuccessorZone, *[]string) error
	}); ok {
		return aware.CheckAddFirstInZone(ctx, instance, zone, zones)
	}
	return checker.CheckAddFirst(ctx, instance)
}

func (p *Platform) AddFirstAvailable(ctx context.Context, pin cloud.NodeIdentity) error {
	return p.AddFirstAvailableInZone(ctx, pin, recoverymode.SameZone, nil)
}

func (p *Platform) AddFirstAvailableInZone(ctx context.Context, pin cloud.NodeIdentity, zone recoverymode.SuccessorZone, zones *[]string) error {
	if p.recycler == nil {
		return fmt.Errorf("%w: no cloud provider is configured", cloud.ErrAddFirstUnavailable)
	}
	provider, err := p.successorProvider()
	if err != nil {
		return err
	}
	if err := pin.Validate(); err != nil {
		return err
	}
	return checkAddFirstInZone(ctx, provider, pin.InstanceID, zone, zones)
}

// ReplacePermission asks the provider whether the controller holds what a
// replacement needs on the pinned node's pool, as the incident path does
// before it acts; a provider without that check is not asked.
func (p *Platform) ReplacePermission(ctx context.Context, pin cloud.NodeIdentity) error {
	provider, ok := p.recycler.(cloud.RepairAwareProvider)
	if !ok || !provider.Capabilities().Replace {
		return nil
	}
	return provider.CheckReplacePermission(ctx, pin.InstanceID)
}

// AssessAddFirstPool performs only the provider's read-only checks: the pool's
// configuration, then whether the cloud's own repair would hold a replacement
// (a *cloud.RecoveryHold). An EKS group can be assessed while successor
// execution is release-gated.
func (p *Platform) AssessAddFirstPool(ctx context.Context, pin cloud.NodeIdentity) error {
	return p.AssessAddFirstPoolInZone(ctx, pin, recoverymode.SameZone, nil)
}

func (p *Platform) AssessAddFirstPoolInZone(ctx context.Context, pin cloud.NodeIdentity, zone recoverymode.SuccessorZone, zones *[]string) error {
	if err := pin.Validate(); err != nil {
		return err
	}
	checker, ok := p.recycler.(addFirstChecker)
	if !ok {
		return fmt.Errorf("no pool configuration reader")
	}
	if err := checkAddFirstInZone(ctx, checker, pin.InstanceID, zone, zones); err != nil {
		return err
	}
	provider, ok := p.recycler.(cloud.RepairAwareProvider)
	if !ok {
		return nil
	}
	ref, err := p.CloudNode(ctx, pin.Node)
	if err != nil {
		return err
	}
	policy, err := provider.RepairPolicy(ctx, ref)
	switch {
	case err != nil:
		return err
	case policy.Mode == cloud.RepairOn && policy.Pool != nil:
		return policy.Pool
	case policy.Mode == cloud.RepairOn:
		return &cloud.RecoveryHold{Code: cloud.HoldNativeRepair, Reason: policy.Reason, Action: policy.Action}
	case policy.Mode != cloud.RepairOff:
		return nil
	}
	_, err = provider.OpenRepair(ctx, ref)
	// A transient hold clears on its own; the incident shows it while it lasts.
	var hold *cloud.RecoveryHold
	if errors.As(err, &hold) && hold.Transient() {
		return nil
	}
	return err
}

var _ platform.RemoveFirstChecker = (*Platform)(nil)

// RemoveFirstAvailable asks a provider that implements
// cloud.RemoveFirstChecker; any other provider allows remove-first wherever
// it allows Replace.
func (p *Platform) RemoveFirstAvailable(ctx context.Context, pin cloud.NodeIdentity) error {
	checker, ok := p.recycler.(cloud.RemoveFirstChecker)
	if !ok {
		return nil
	}
	if err := pin.Validate(); err != nil {
		return err
	}
	return checker.CheckRemoveFirst(ctx, pin.InstanceID)
}

var _ platform.PoolMarkerReader = (*Platform)(nil)

// MarksPools reports whether the provider implements poolmarker.Reader.
func (p *Platform) MarksPools() bool {
	_, ok := p.recycler.(poolmarker.Reader)
	return ok
}

// PoolMarkers asks a provider that implements poolmarker.Reader; any other
// marks no pool.
func (p *Platform) PoolMarkers(ctx context.Context, pin cloud.NodeIdentity) ([]poolmarker.Marker, error) {
	reader, ok := p.recycler.(poolmarker.Reader)
	if !ok {
		return nil, nil
	}
	if err := pin.Validate(); err != nil {
		return nil, err
	}
	return reader.PoolMarkers(ctx, pin.InstanceID)
}

func (p *Platform) PrepareSuccessor(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor) (cloud.Successor, error) {
	if p.recycler == nil {
		return s, fmt.Errorf("%w: no cloud provider is configured", cloud.ErrAddFirstUnavailable)
	}
	provider, err := p.successorProvider()
	if err != nil {
		return s, err
	}
	if s.Instance != pin.InstanceID {
		return s, fmt.Errorf("successor operation %s replaces %s, not the pinned %s", s.Operation, s.Instance, pin.InstanceID)
	}
	if s.Phase == cloud.SuccessorPlanned {
		// The request is the step that costs money and changes the pool.
		v, err := p.RecoveryEligibility(ctx, pin)
		if err != nil {
			return s, err
		}
		if !v.ReplaceAllowed {
			return s, fmt.Errorf("cloud replacement unavailable: %s", v.Reason)
		}
	}
	return provider.PrepareSuccessor(ctx, s)
}

func (p *Platform) SuccessorNode(ctx context.Context, providerID string) (platform.SuccessorNode, error) {
	if providerID == "" {
		return platform.SuccessorNode{}, nil
	}
	nodes, err := p.cachedNodes(ctx)
	if err != nil {
		return platform.SuccessorNode{}, err
	}
	var found *corev1.Node
	for _, n := range nodes {
		// Clouds differ from Kubernetes in case: Azure resource groups, for
		// one, are case-insensitive and spelled differently in each.
		if !strings.EqualFold(n.Spec.ProviderID, providerID) {
			continue
		}
		if found != nil {
			return platform.SuccessorNode{}, fmt.Errorf("two nodes carry providerID %s", providerID)
		}
		found = n
	}
	if found == nil {
		return platform.SuccessorNode{}, nil
	}
	return successorNodeOf(found), nil
}

func (p *Platform) PoolNodes(ctx context.Context, label, pool string) ([]platform.SuccessorNode, error) {
	if label == "" || pool == "" {
		return nil, nil
	}
	nodes, err := p.cachedNodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []platform.SuccessorNode
	for _, n := range nodes {
		if n.Labels[label] == pool {
			out = append(out, successorNodeOf(n))
		}
	}
	return out, nil
}

// cachedNodes lists the nodes from the watch cache, or from the API server
// before the cache has started.
func (p *Platform) cachedNodes(ctx context.Context) ([]*corev1.Node, error) {
	if lp := p.nodeLister.Load(); lp != nil {
		if cached, err := (*lp).List(labels.Everything()); err == nil {
			return cached, nil
		}
	}
	list, err := p.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	nodes := make([]*corev1.Node, 0, len(list.Items))
	for i := range list.Items {
		nodes = append(nodes, &list.Items[i])
	}
	return nodes, nil
}

func successorNodeOf(n *corev1.Node) platform.SuccessorNode {
	out := platform.SuccessorNode{
		Zone: n.Labels[corev1.LabelTopologyZone], Found: true, Name: n.Name, UID: string(n.UID), CreatedAt: n.CreationTimestamp.Time,
		Unschedulable: n.Spec.Unschedulable, Allocatable: extendedResourceValues(n.Status.Allocatable),
	}
	for _, condition := range n.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			out.Ready = condition.Status == corev1.ConditionTrue
		}
	}
	return out
}

func (p *Platform) ReleaseSuccessor(ctx context.Context, s cloud.Successor) error {
	if p.recycler == nil {
		return fmt.Errorf("no cloud provider is configured")
	}
	provider, err := p.successorProvider()
	if err != nil {
		return err
	}
	return provider.ReleaseSuccessor(ctx, s)
}

func (p *Platform) ReplacePinnedNodeWithSuccessor(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor) error {
	return p.ReplacePinnedNodeWithSuccessorIntent(ctx, pin, s, nil)
}

// ReplacePinnedNodeWithSuccessorIntent calls record once the pinned node has
// passed the identity and eligibility checks, right before the provider is
// asked to delete its instance.
func (p *Platform) ReplacePinnedNodeWithSuccessorIntent(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor, record func() error) error {
	return p.ReplacePinnedNodeWithSuccessorIntents(ctx, pin, s, record, addfirst.Intents{})
}

// ReplacePinnedNodeWithSuccessorIntents is
// ReplacePinnedNodeWithSuccessorIntent with the intents passed to a provider
// that runs them.
func (p *Platform) ReplacePinnedNodeWithSuccessorIntents(ctx context.Context, pin cloud.NodeIdentity, s cloud.Successor, record func() error, intents addfirst.Intents) error {
	if p.recycler == nil {
		return fmt.Errorf("no cloud provider is configured")
	}
	provider, err := p.successorProvider()
	if err != nil {
		return err
	}
	if s.Instance != pin.InstanceID || s.Phase != cloud.SuccessorCreated {
		return fmt.Errorf("successor operation %s has not created the successor of %s", s.Operation, pin.InstanceID)
	}
	v, err := p.RecoveryEligibility(ctx, pin)
	if err != nil {
		return err
	}
	if !v.ReplaceAllowed {
		return fmt.Errorf("cloud replacement unavailable: %s", v.Reason)
	}
	if record != nil {
		if err := record(); err != nil {
			return err
		}
	}
	if replacer, ok := provider.(addfirst.IntentsReplacer); ok {
		return replacer.ReplaceWithSuccessorIntents(ctx, s, intents)
	}
	return provider.ReplaceWithSuccessor(ctx, s)
}

// ObserveSuccessorReplacement asks a provider that can read how far the
// delete got; any other cannot tell.
func (p *Platform) ObserveSuccessorReplacement(ctx context.Context, s cloud.Successor) (addfirst.Observation, error) {
	observer, ok := p.recycler.(addfirst.Observer)
	if !ok {
		return addfirst.Unknown, nil
	}
	return observer.ObserveSuccessorReplacement(ctx, s)
}

// PinnedInstanceState asks a provider that reads the pinned instance apart
// from its pool.
func (p *Platform) PinnedInstanceState(ctx context.Context, s cloud.Successor) (addfirst.InstanceState, error) {
	reader, ok := p.recycler.(addfirst.InstanceReader)
	if !ok {
		return addfirst.NotRead, nil
	}
	return reader.PinnedInstanceState(ctx, s)
}

// FinishSuccessorReplacement reads the pool again and lets the provider
// close the operation only while the pool shows the pinned instance gone:
// continued from there, the replacement deletes nothing.
func (p *Platform) FinishSuccessorReplacement(ctx context.Context, s cloud.Successor) (bool, error) {
	provider, err := p.successorProvider()
	if err != nil {
		return false, err
	}
	observed, err := p.ObserveSuccessorReplacement(ctx, s)
	if err != nil {
		return false, err
	}
	if observed != addfirst.Settled {
		return false, fmt.Errorf("successor operation %s: the pool does not show instance %s gone", s.Operation, s.Instance)
	}
	// A provider that clears a marker must preserve the close-only
	// request across its final read even if membership changes.
	if finisher, ok := provider.(interface {
		FinishSuccessorReplacement(context.Context, cloud.Successor) (bool, error)
	}); ok {
		return finisher.FinishSuccessorReplacement(ctx, s)
	}
	return false, nil
}

// RecordsPoolSize reports whether the provider implements
// addfirst.SizeRecorder.
func (p *Platform) RecordsPoolSize() bool {
	_, ok := p.recycler.(addfirst.SizeRecorder)
	return ok
}

var errNoRecordedSize = errors.New("the cloud provider keeps no pool size of its own")

func (p *Platform) ObserveRecordedSize(ctx context.Context, s cloud.Successor) (addfirst.RecordedSize, error) {
	recorder, ok := p.recycler.(addfirst.SizeRecorder)
	if !ok {
		return addfirst.RecordedSize{}, errNoRecordedSize
	}
	return recorder.ObserveRecordedSize(ctx, s)
}

func (p *Platform) SetRecordedSize(ctx context.Context, s cloud.Successor) (addfirst.RecordedSize, error) {
	recorder, ok := p.recycler.(addfirst.SizeRecorder)
	if !ok {
		return addfirst.RecordedSize{}, errNoRecordedSize
	}
	return recorder.SetRecordedSize(ctx, s)
}
