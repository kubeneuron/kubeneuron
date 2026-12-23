// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"encoding/json"
	"errors"

	"sigs.k8s.io/controller-runtime/pkg/client"

	kubeneuronv1alpha1 "github.com/kubeneuron/kubeneuron/api/v1alpha1"
)

// Status hides the status writer of the embedded client, so that every status
// write of the reconciler goes through passStatusWriter.
func (r *KubeNeuronReconciler) Status() client.SubResourceWriter {
	return passStatusWriter{r.Client.Status()}
}

// passStatusWriter leaves the object it writes the status of as it is. The
// client decodes the API server's answer, spec included, into the object it
// is given. A pass renders the KubeNeuron it read with changes that are only
// in memory, such as node-level actions the operator does not allow taken
// out of the spec, and writes conditions in between: the answer would put the
// stored spec back for the rest of the pass, or a newer one that the pass did
// not compile.
//
// The status of the KubeNeuron is patched only as the pass knows it. A patch
// replaces the whole list of conditions, and a pass can begin with an object
// that the cache has not caught up with, so without this it would remove a
// condition that an earlier pass stored. CheckpointCleanupPending is one that
// must not get lost: it holds the time at which the operator takes a right
// away. A write that is based on an older object fails with a conflict, and
// Reconcile starts again with a new read. For the next write of the pass, the
// object takes over the resourceVersion of the answer, and nothing else. Its
// spec can still differ from the stored one, so a pass never writes the
// KubeNeuron itself without reading it again.
//
// Only Patch does this. Update, Create and Apply are the client's own: they
// decode the answer into the object. This reconciler uses none of them, as
// config/rbac grants it no update of these statuses, and
// TestOnlyThePlanReconcilerUpdatesAStatus fails when one is added. An Update on
// a copy would lose the new resourceVersion that the next Update needs.
type passStatusWriter struct {
	client.SubResourceWriter
}

func (w passStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	written := obj.DeepCopyObject().(client.Object)
	installation, guarded := obj.(*kubeneuronv1alpha1.KubeNeuron)
	if guarded {
		patch = unchangedSince{patch, installation.ResourceVersion}
	}
	if err := w.SubResourceWriter.Patch(ctx, written, patch, opts...); err != nil {
		return err
	}
	if guarded {
		installation.ResourceVersion = written.GetResourceVersion()
	}
	return nil
}

// unchangedSince is a merge patch that the API server refuses with a conflict
// once the object is no longer at resourceVersion.
type unchangedSince struct {
	client.Patch
	resourceVersion string
}

func (p unchangedSince) Data(obj client.Object) ([]byte, error) {
	if p.resourceVersion == "" {
		return nil, errors.New("the KubeNeuron has no resourceVersion to compare with the stored one")
	}
	data, err := p.Patch.Data(obj)
	if err != nil {
		return nil, err
	}
	fields, metadata := map[string]json.RawMessage{}, map[string]any{}
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	if len(fields["metadata"]) > 0 {
		if err := json.Unmarshal(fields["metadata"], &metadata); err != nil {
			return nil, err
		}
	}
	metadata["resourceVersion"] = p.resourceVersion
	if fields["metadata"], err = json.Marshal(metadata); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}
