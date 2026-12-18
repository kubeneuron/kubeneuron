// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"context"
	"crypto/rand"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// PostgresSchema gives every connection opened by a test the same private
// search path, including connections opened again to exercise a migration.
func PostgresSchema(t testing.TB, dsn string) string {
	t.Helper()
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	schema := "kn_test_" + strings.ToLower(rand.Text())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	return DSNWith(t, dsn, map[string]string{"search_path": schema})
}

// DSNWith is dsn with settings added or replaced, such as "user",
// "password", "dbname" or "search_path". dsn is a postgres:// URL or
// keyword/value pairs. An empty value removes the setting from a URL; a
// keyword/value DSN cannot drop one.
func DSNWith(t testing.TB, dsn string, settings map[string]string) string {
	t.Helper()
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://") {
		// A later setting of the same key wins.
		for _, k := range keys {
			v := settings[k]
			if v == "" {
				t.Fatalf("cannot remove %s from a keyword/value DSN", k)
			}
			dsn += " " + k + "='" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
		}
		return dsn
	}
	u, err := url.Parse(dsn)
	if err != nil {
		// The error would repeat the DSN, password included.
		t.Fatal("the DSN is not a valid URL")
	}
	user := u.User.Username()
	password, hasPassword := u.User.Password()
	q := u.Query()
	for _, k := range keys {
		switch v := settings[k]; k {
		case "user":
			user = v
		case "password":
			password, hasPassword = v, v != ""
		case "dbname":
			u.Path = "/" + v
		default:
			if v == "" {
				q.Del(k)
			} else {
				q.Set(k, v)
			}
		}
	}
	switch {
	case hasPassword:
		u.User = url.UserPassword(user, password)
	case user != "":
		u.User = url.User(user)
	default:
		u.User = nil
	}
	// pgx reads a "+" in the query as itself, not as a space.
	u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
	return u.String()
}
