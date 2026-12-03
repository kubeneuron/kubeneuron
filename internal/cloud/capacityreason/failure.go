// SPDX-License-Identifier: Apache-2.0

package capacityreason

import (
	"errors"

	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

// Failure retains provider diagnostics for logging. Its rendered error is safe
// for step results and the capacity sentinel remains usable with errors.Is.
// Quota is the quota the cloud named in a refusal for quota, when it named one.
type Failure struct {
	Reason Reason
	Quota  *NamedQuota
	Cause  error
}

func (f *Failure) Error() string {
	return cloud.ErrReplacementCapacity.Error() + ": " + string(Known(string(f.Reason)))
}
func (f *Failure) Is(target error) bool { return target == cloud.ErrReplacementCapacity }
func (f *Failure) Unwrap() error        { return f.Cause }

// KubeNeuronText marks the failure's text as KubeNeuron's own
// (owntext.Own); the provider's error is Cause.
func (f *Failure) KubeNeuronText() {}

func FromError(err error) Reason {
	var failure *Failure
	if errors.As(err, &failure) {
		return Known(string(failure.Reason))
	}
	return Unspecified
}

// GuidanceOf is the operator's next action after err: Guidance of its
// reason, or, for a refusal for quota that named a valid quota, the request
// to raise that quota.
func GuidanceOf(err error) string {
	if q := QuotaOf(err); q != nil {
		return q.Guidance()
	}
	return FromError(err).Guidance()
}

// QuotaOf is the valid quota that err's refusal for quota named, or nil.
func QuotaOf(err error) *NamedQuota {
	var failure *Failure
	if errors.As(err, &failure) && Known(string(failure.Reason)) == Quota && failure.Quota.Valid() {
		return failure.Quota
	}
	return nil
}

// Known admits only documented reasons, including when reading a stored record.
func Known(value string) Reason {
	switch r := Reason(value); r {
	case Unavailable, Quota, NetworkAddresses, NotAvailableToSubscription:
		return r
	default:
		return Unspecified
	}
}
