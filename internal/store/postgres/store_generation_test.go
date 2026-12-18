// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

// twoStores opens two stores on one database, as two controller replicas
// do.
func twoStores(t *testing.T) (*sqlcore.Core, *sqlcore.Core) {
	first, dsn := openTestStoreWithDSN(t)
	second, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })
	return first.Core, second.Core
}

func TestReplaceSafetyStateConformance(t *testing.T) {
	storetest.ReplaceSafetyState(t, twoStores)
}

func TestStoreGenerationLateRaiseConformance(t *testing.T) {
	storetest.StoreGeneration(t, twoStores)
}
