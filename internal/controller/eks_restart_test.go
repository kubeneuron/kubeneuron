// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/cloud/mutation"
	"github.com/kubeneuron/kubeneuron/pkg/cloud"
)

func TestCancelledReplacementEKSUpdateRetryAcrossRestart(t *testing.T) {
	checkUpdateRetryAcrossRestart(t, false, func(cloud.Successor) error {
		return &mutation.Failure{Reason: "aws: could not confirm that no EKS update is running", Cause: &cloud.RecoveryHold{Code: cloud.HoldUpdateRunning, Reason: "EKS update i-0secret in progress"}}
	})
}
