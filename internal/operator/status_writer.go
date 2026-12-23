// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"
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
type passStatusWriter struct {
	client.SubResourceWriter
}

func (w passStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	return w.SubResourceWriter.Patch(ctx, obj.DeepCopyObject().(client.Object), patch, opts...)
}
