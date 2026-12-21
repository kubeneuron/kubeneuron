// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"io/fs"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/internal/cloud/stepfailure"
	"github.com/kubeneuron/kubeneuron/internal/platform"
	"github.com/kubeneuron/kubeneuron/internal/store"
)

// Keep the adapter's description of what changed even when the cause is known.
func mutationReason(f *mutation.Failure) string {
	if why := dependencyErrorKind(f.Cause); why != "" && (!f.DeadlineReported || why != stepfailure.Timeout) {
		return f.Reason + ": " + why
	}
	return f.Reason
}

// dependencyErrorKind uses only typed codes. Neither an SDK message nor a
// returned status string is a source of words for a channel or audit row.
func dependencyErrorKind(err error) string {
	var timeout interface{ Timeout() bool }
	switch {
	case apierrors.IsUnauthorized(err), apierrors.IsForbidden(err), errors.Is(err, fs.ErrPermission):
		return stepfailure.Permission
	case apierrors.IsNotFound(err), errors.Is(err, platform.ErrNodeNotFound),
		errors.Is(err, store.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return stepfailure.NotFound
	case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), errors.As(err, &timeout) && timeout.Timeout():
		return stepfailure.Timeout
	case apierrors.IsServiceUnavailable(err):
		return stepfailure.Unavailable
	}
	return stepfailure.FromProvider(err)
}
