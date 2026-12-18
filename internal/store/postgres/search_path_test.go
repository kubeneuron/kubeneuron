// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/kubeneuron/kubeneuron/internal/store/storetest"
)

// ownDatabase is a database owned by its own login role, so that ALTER ROLE
// and ALTER DATABASE defaults reach the store's connections: a search_path
// in the DSN, as storetest.PostgresSchema sets, would override them.
type ownDatabase struct {
	t       *testing.T
	name    string // of the role and of the database
	user    *pgx.ConnConfig
	userDSN string    // the DSN of user
	admin   *pgx.Conn // superuser, connected to the database
}

func newOwnDatabase(t *testing.T) *ownDatabase {
	t.Helper()
	dsn := os.Getenv("KUBENEURON_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("KUBENEURON_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	server, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close(ctx) })
	name := "kn_test_" + strings.ToLower(rand.Text()[:12])
	password := rand.Text()
	for _, stmt := range []string{
		fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s'`, name, password),
		fmt.Sprintf(`CREATE DATABASE %s OWNER %s`, name, name),
	} {
		if _, err := server.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, stmt := range []string{
			`DROP DATABASE ` + name + ` WITH (FORCE)`,
			`DROP ROLE ` + name,
		} {
			if _, err := server.Exec(ctx, stmt); err != nil {
				t.Error(err)
			}
		}
	})
	adminCfg := cfg.Copy()
	adminCfg.Database = name
	admin, err := pgx.ConnectConfig(ctx, adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(ctx) })
	user := cfg.Copy()
	user.User, user.Password, user.Database = name, password, name
	delete(user.RuntimeParams, "search_path")
	settings := map[string]string{"user": name, "password": password, "dbname": name}
	if _, ok := cfg.RuntimeParams["search_path"]; ok {
		settings["search_path"] = ""
	}
	return &ownDatabase{t: t, name: name, user: user, userDSN: storetest.DSNWith(t, dsn, settings), admin: admin}
}

func (d *ownDatabase) exec(stmt string) {
	d.t.Helper()
	if _, err := d.admin.Exec(context.Background(), stmt); err != nil {
		d.t.Fatalf("%s: %v", stmt, err)
	}
}

// dsn is the role's DSN, with searchPath as the connection's own
// search_path when it is not "".
func (d *ownDatabase) dsn(searchPath string) string {
	if searchPath == "" {
		return d.userDSN
	}
	return storetest.DSNWith(d.t, d.userDSN, map[string]string{"search_path": searchPath})
}

func (d *ownDatabase) open(dsn string) *Store {
	d.t.Helper()
	s, err := Open(context.Background(), dsn)
	if err != nil {
		d.t.Fatalf("Open: %v", err)
	}
	d.t.Cleanup(func() { _ = s.Close() })
	return s
}

// tables counts the tables in schema.
func (d *ownDatabase) tables(schema string) int {
	d.t.Helper()
	var n int
	if err := d.admin.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_schema = $1`, schema).Scan(&n); err != nil {
		d.t.Fatal(err)
	}
	return n
}

// safetyKinds lists the safety_state kinds stored in schema.
func (d *ownDatabase) safetyKinds(schema string) []string {
	d.t.Helper()
	rows, err := d.admin.Query(context.Background(),
		`SELECT kind FROM `+pgx.Identifier{schema, "safety_state"}.Sanitize()+` ORDER BY kind`)
	if err != nil {
		d.t.Fatal(err)
	}
	kinds, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		d.t.Fatal(err)
	}
	return kinds
}

// connSchema is the schema a pooled connection resolves tables to.
func connSchema(t *testing.T, c *sql.Conn) string {
	t.Helper()
	var schema sql.NullString
	if err := c.QueryRowContext(context.Background(), `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	return schema.String
}

// A search_path given to the role or the database, or a schema named like
// the role, after the store opened: connections the pool had and connections
// it opens later all keep reading and writing the schema the store opened.
func TestOpenedSchemaKeptWhenSearchPathChangesLater(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(d *ownDatabase)
		moved  string // the schema new sessions resolve to after the change
	}{
		{"ALTER ROLE SET search_path", func(d *ownDatabase) {
			d.exec(`CREATE SCHEMA other AUTHORIZATION ` + d.name)
			d.exec(`ALTER ROLE ` + d.name + ` SET search_path = other`)
		}, "other"},
		{"ALTER DATABASE SET search_path", func(d *ownDatabase) {
			d.exec(`CREATE SCHEMA other AUTHORIZATION ` + d.name)
			d.exec(`ALTER DATABASE ` + d.name + ` SET search_path = other`)
		}, "other"},
		{"schema named like the role", func(d *ownDatabase) {
			d.exec(`CREATE SCHEMA ` + d.name + ` AUTHORIZATION ` + d.name)
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			d := newOwnDatabase(t)
			dsn := d.dsn("")
			s := d.open(dsn)
			opened := d.tables("public")
			if opened == 0 {
				t.Fatal("Open created no tables in public")
			}
			old, err := s.sqlDB.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()

			tc.change(d)
			moved := tc.moved
			if moved == "" {
				moved = d.name
			}
			// A second Open after the change migrates the schema new sessions
			// resolve to, as a restarted replica does.
			second := d.open(dsn)
			if got := d.tables(moved); got != opened {
				t.Fatalf("tables in %s after the second Open = %d, want %d", moved, got, opened)
			}

			// old is held, so the pool opens a new connection for this one.
			fresh, err := s.sqlDB.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = fresh.Close() }()
			for label, c := range map[string]*sql.Conn{"old": old, "new": fresh} {
				if got := connSchema(t, c); got != "public" {
					t.Errorf("%s connection of the first store resolves to %q, want public", label, got)
				}
				if _, err := c.ExecContext(ctx,
					`INSERT INTO safety_state (kind, payload, updated_at) VALUES ($1, 'x', 'x')`, "probe_"+label); err != nil {
					t.Fatalf("write through the %s connection: %v", label, err)
				}
			}
			// Both are held: these go through yet another new connection.
			if err := s.CheckSchema(ctx); err != nil {
				t.Errorf("CheckSchema of the first store = %v, want nil", err)
			}
			if err := s.SaveSafetyState(ctx, "probe_store", []byte("x")); err != nil {
				t.Fatal(err)
			}
			if err := second.SaveSafetyState(ctx, "probe_second", []byte("x")); err != nil {
				t.Fatal(err)
			}

			if got, want := strings.Join(d.safetyKinds("public"), ","), "probe_new,probe_old,probe_store"; !strings.Contains(got, want) {
				t.Errorf("first store's rows in public = %q, want %q", got, want)
			}
			if got := strings.Join(d.safetyKinds(moved), ","); strings.Contains(got, "probe_new") ||
				strings.Contains(got, "probe_old") || strings.Contains(got, "probe_store") ||
				!strings.Contains(got, "probe_second") {
				t.Errorf("rows in %s = %q, want only the second store's", moved, got)
			}
		})
	}
}

// A connection whose search_path names no schema it can use: Open says so
// and creates nothing.
func TestOpenWithoutUsableSchemaFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(d *ownDatabase)
	}{
		{"no such schema", func(d *ownDatabase) {
			d.exec(`ALTER ROLE ` + d.name + ` SET search_path = missing`)
		}},
		{"schema the role may not use", func(d *ownDatabase) {
			d.exec(`CREATE SCHEMA other`)
			d.exec(`ALTER ROLE ` + d.name + ` SET search_path = other`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newOwnDatabase(t)
			tc.change(d)
			_, err := Open(context.Background(), d.dsn(""))
			if !errors.Is(err, ErrNoSchema) {
				t.Fatalf("Open = %v, want ErrNoSchema", err)
			}
			if strings.Contains(err.Error(), d.name) {
				t.Errorf("Open error %q names the role or the database", err)
			}
			if got := d.tables("public") + d.tables("other"); got != 0 {
				t.Errorf("tables created = %d, want 0", got)
			}
		})
	}
}

// A search_path in the DSN keeps working: the store uses its first schema
// that exists, also on connections opened after the role's default changed.
// A schema name that needs quoting is quoted.
func TestOpenUsesFirstExistingSchemaOfDSNSearchPath(t *testing.T) {
	ctx := context.Background()
	d := newOwnDatabase(t)
	const quoted = `Kube "Neuron" Store`
	d.exec(`CREATE SCHEMA ` + pgx.Identifier{quoted}.Sanitize() + ` AUTHORIZATION ` + d.name)
	s := d.open(d.dsn(`missing, ` + pgx.Identifier{quoted}.Sanitize() + `, public`))
	if d.tables(quoted) == 0 || d.tables("public") != 0 {
		t.Fatalf("tables: %d in %q, %d in public; want all in %q", d.tables(quoted), quoted, d.tables("public"), quoted)
	}
	d.exec(`ALTER ROLE ` + d.name + ` SET search_path = public`)
	conns := make([]*sql.Conn, 6)
	for i := range conns {
		c, err := s.sqlDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		conns[i] = c
	}
	for i, c := range conns {
		if got := connSchema(t, c); got != quoted {
			t.Errorf("connection %d resolves to %q, want %q", i, got, quoted)
		}
	}
	if err := s.CheckSchema(ctx); err != nil {
		t.Errorf("CheckSchema = %v, want nil", err)
	}
}

// searchPathSource is where a connection's search_path comes from:
// "session" for a SET, "client" for a startup parameter.
func searchPathSource(t *testing.T, c *sql.Conn) string {
	t.Helper()
	var source string
	if err := c.QueryRowContext(context.Background(),
		`SELECT source FROM pg_settings WHERE name = 'search_path'`).Scan(&source); err != nil {
		t.Fatal(err)
	}
	return source
}

// The pool connects without a search_path startup parameter, also when the
// DSN carries one, and sets the opened schema after it connects.
func TestPoolConnectsWithoutSearchPathStartupParameter(t *testing.T) {
	ctx := context.Background()
	d := newOwnDatabase(t)
	for _, tc := range []struct{ name, searchPath string }{
		{"no search_path in the DSN", ""},
		{"search_path in the DSN", "missing, public"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := d.dsn(tc.searchPath)
			config, schema, err := pinnedConfig(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			if schema != "public" {
				t.Errorf("schema = %q, want public", schema)
			}
			if v, ok := config.RuntimeParams["search_path"]; ok {
				t.Errorf("startup parameter search_path = %q, want none", v)
			}
			s := d.open(dsn)
			c, err := s.sqlDB.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			if got := searchPathSource(t, c); got != "session" {
				t.Errorf("search_path source = %q, want session", got)
			}
			if got := connSchema(t, c); got != "public" {
				t.Errorf("connection resolves to %q, want public", got)
			}
		})
	}
}

// Connections the pool opens after a search_path was given to the role, none
// of them open before the change, all resolve to the schema the store opened.
func TestNewConnectionsAfterRoleChangeKeepOpenedSchema(t *testing.T) {
	ctx := context.Background()
	d := newOwnDatabase(t)
	s := d.open(d.dsn(""))
	d.exec(`CREATE SCHEMA other AUTHORIZATION ` + d.name)

	before := map[uint32]bool{}
	rows, err := d.admin.Query(ctx,
		`SELECT pid FROM pg_stat_activity WHERE usename = $1`, d.name)
	if err != nil {
		t.Fatal(err)
	}
	pids, err := pgx.CollectRows(rows, pgx.RowTo[uint32])
	if err != nil {
		t.Fatal(err)
	}
	for _, pid := range pids {
		before[pid] = true
	}
	// Closes the idle connections, so every connection below is new.
	s.sqlDB.SetMaxIdleConns(0)
	s.sqlDB.SetMaxIdleConns(4)
	d.exec(`ALTER ROLE ` + d.name + ` SET search_path = other`)

	for i := range 8 {
		c, err := s.sqlDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		var pid uint32
		if err := c.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		if before[pid] {
			t.Fatalf("connection %d (backend %d) was open before the change", i, pid)
		}
		if got := connSchema(t, c); got != "public" {
			t.Errorf("connection %d resolves to %q, want public", i, got)
		}
	}
	if err := s.CheckSchema(ctx); err != nil {
		t.Errorf("CheckSchema = %v, want nil", err)
	}
	if got := d.tables("other"); got != 0 {
		t.Errorf("tables in other = %d, want 0", got)
	}
}

// A connection whose SET fails is closed and the error says what failed.
func TestSetSearchPathFailureClosesConnection(t *testing.T) {
	d := newOwnDatabase(t)
	c, err := pgx.ConnectConfig(context.Background(), d.user)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = setSearchPath("public")(ctx, c)
	if err == nil || !strings.Contains(err.Error(), "setting the connection's schema") {
		t.Fatalf("setSearchPath = %v, want an error naming the step", err)
	}
	if !c.IsClosed() {
		t.Error("connection not closed after the failed SET")
	}
}

// The first connection, which reads the schema, does not send a search_path
// of the DSN as a startup parameter either.
func TestProbeSendsNoSearchPathStartupParameter(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	startup := make(chan map[string]string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			startup <- nil
			return
		}
		defer func() { _ = c.Close() }()
		msg, err := pgproto3.NewBackend(c, c).ReceiveStartupMessage()
		if m, ok := msg.(*pgproto3.StartupMessage); ok && err == nil {
			startup <- m.Parameters
			return
		}
		startup <- nil
	}()
	dsn := "postgres://kubeneuron@" + ln.Addr().String() + "/kubeneuron?sslmode=disable&connect_timeout=5&search_path=" +
		url.QueryEscape("missing, public")
	if _, _, err := pinnedConfig(context.Background(), dsn); err == nil {
		t.Fatal("pinnedConfig succeeded against a server that closed the connection")
	}
	params := <-startup
	if params["user"] != "kubeneuron" || params["database"] != "kubeneuron" {
		t.Fatalf("startup parameters = %v, want the DSN's user and database", params)
	}
	if v, ok := params["search_path"]; ok {
		t.Errorf("startup parameter search_path = %q, want none", v)
	}
}
