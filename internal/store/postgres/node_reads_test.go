// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

func TestNodeReadsConformance(t *testing.T) {
	storetest.NodeReads(t, openTestStore(t).Core)
}
