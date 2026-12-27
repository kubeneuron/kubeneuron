// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestOperationalWorkConformance(t *testing.T) {
	storetest.OperationalWork(t, openTestStore(t).Core)
}
