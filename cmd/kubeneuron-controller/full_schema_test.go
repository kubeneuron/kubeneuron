// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/store/postgres"
	storesqlite "github.com/kubeneuron/kubeneuron/internal/store/sqlite"
	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
	"github.com/kubeneuron/kubeneuron/internal/storeschema"
)

type fullSchemaStore interface {
	AppliedFullSchema() bool
	Close() error
}

// testLogFullSchema opens the same store twice: the first open, on a store
// with no recorded schema version, logs the line once; the second, on the
// store with its tables, logs nothing.
func testLogFullSchema(t *testing.T, open func() (fullSchemaStore, error)) {
	t.Helper()
	for i, want := range []int{1, 0} {
		st, err := open()
		if err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		logFullSchema(slog.New(slog.NewJSONHandler(&logs, nil)), st)
		_ = st.Close()
		line := `"level":"INFO","msg":"` + storeschema.FullSchemaLog + `"}`
		if got := strings.Count(logs.String(), line); got != want {
			t.Fatalf("open %d logged %q %d times, want %d; log: %s", i+1, line, got, want, logs.String())
		}
	}
}

func TestLogFullSchemaSQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	testLogFullSchema(t, func() (fullSchemaStore, error) { return storesqlite.Open(path) })
}

func TestLogFullSchemaPostgres(t *testing.T) {
	dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("PostgreSQL test DSN not set")
	}
	schemaDSN := storetest.PostgresSchema(t, dsn)
	testLogFullSchema(t, func() (fullSchemaStore, error) { return postgres.Open(context.Background(), schemaDSN) })
}
