// SPDX-License-Identifier: Apache-2.0

package sqlite

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestIncidentGPUIndex(t *testing.T) {
	storetest.IncidentGPUIndex(t, func(t *testing.T) *sqlcore.Core { return openTestStore(t).Core })
}
