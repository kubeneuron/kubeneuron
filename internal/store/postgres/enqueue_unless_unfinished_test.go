// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestEnqueueUnlessUnfinished(t *testing.T) {
	storetest.EnqueueUnlessUnfinished(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
}

func TestEnqueueUnlessUnfinishedTogether(t *testing.T) {
	storetest.EnqueueUnlessUnfinishedTogether(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
}
