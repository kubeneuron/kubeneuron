// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/sqlcore"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

// Two stores opened on one database, as two controller replicas are.
func TestCreateSafetyStateConformance(t *testing.T) {
	storetest.CreateSafetyState(t, func(t *testing.T) (*sqlcore.Core, *sqlcore.Core) {
		first, dsn := openTestStoreWithDSN(t)
		second, err := Open(context.Background(), dsn)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = second.Close() })
		return first.Core, second.Core
	})
}
