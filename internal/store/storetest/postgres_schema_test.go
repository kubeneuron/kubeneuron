// SPDX-License-Identifier: Apache-2.0

package storetest

import (
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestDSNWith(t *testing.T) {
	for _, tc := range []struct {
		name, dsn                      string
		settings                       map[string]string
		user, password, db, searchPath string
	}{
		{"URL", "postgres://u:p@127.0.0.1:5432/d?sslmode=disable&search_path=old",
			map[string]string{"user": "r", "password": "s w'\\", "dbname": "e", "search_path": `"Kube Neuron", public`},
			"r", "s w'\\", "e", `"Kube Neuron", public`},
		{"URL, setting removed", "postgres://u:p@127.0.0.1:5432/d?sslmode=disable&search_path=old",
			map[string]string{"search_path": ""}, "u", "p", "d", ""},
		{"URL without user", "postgres://127.0.0.1:5432/d?sslmode=disable",
			map[string]string{"search_path": "x"}, "", "", "d", "x"},
		{"keyword/value", "host=127.0.0.1 user=u password=p dbname=d sslmode=disable search_path=old",
			map[string]string{"user": "r", "password": "s w'\\", "dbname": "e", "search_path": `"Kube Neuron", public`},
			"r", "s w'\\", "e", `"Kube Neuron", public`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := pgx.ParseConfig(tc.dsn)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := pgx.ParseConfig(DSNWith(t, tc.dsn, tc.settings))
			if err != nil {
				t.Fatal(err)
			}
			if tc.user == "" {
				tc.user = want.User
			}
			if cfg.User != tc.user || cfg.Password != tc.password || cfg.Database != tc.db ||
				cfg.RuntimeParams["search_path"] != tc.searchPath {
				t.Errorf("user %q, password %q, dbname %q, search_path %q; want %q, %q, %q, %q",
					cfg.User, cfg.Password, cfg.Database, cfg.RuntimeParams["search_path"],
					tc.user, tc.password, tc.db, tc.searchPath)
			}
			if cfg.Host != want.Host || cfg.Port != want.Port || cfg.TLSConfig != nil {
				t.Errorf("host %s:%d, TLS %v; want %s:%d without TLS", cfg.Host, cfg.Port, cfg.TLSConfig != nil, want.Host, want.Port)
			}
		})
	}
}
