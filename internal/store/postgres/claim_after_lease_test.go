// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestClaimFollowsTheIncidentState(t *testing.T) {
	storetest.ClaimAfterLease(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
}

func TestClaimWithdrawsTheActionOfAnEarlierStep(t *testing.T) {
	storetest.ClaimAfterStepEnded(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
}

func TestCancelUnclaimedActionsForIncident(t *testing.T) {
	storetest.CancelUnclaimed(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
}
