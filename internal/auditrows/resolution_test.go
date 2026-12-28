// SPDX-License-Identifier: Apache-2.0

package auditrows_test

import (
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A new reader has to decide which closures count. Keep the
// production references here, including strings in queries and uses of the
// same word for a different operation. Ignore comments and test fixtures.
func TestResolutionReaders(t *testing.T) {
	want := map[string]int{
		"internal/auditrows/rows.go":                  16, // checked, unchecked and vanished node actions
		"internal/controller/admission.go":            4,  // flap history, cooldown checked only
		"internal/controller/cordonjanitor.go":        2,  // recorded UID or unknown
		"internal/controller/closed_repair_claims.go": 1,  // verified infrastructure only
		"internal/controller/replacement_follower.go": 1,  // verified replacement only
		"internal/controller/reconcile.go":            5,  // both writes, audit flag, recovery counter
		"internal/controller/report.go":               1,  // recovery credit
		"internal/store/store.go":                     3,  // display, counter and report queries
		"internal/store/sqlcore/core.go":              6,  // queries and their action predicates
		"internal/controller/step_mode.go":            1,  // list
		"internal/controller/operator_api.go":         3,  // detail and two manual request keys
		"internal/controller/cloud_settlement.go":     1,  // manual request key
		"internal/notify/pagerduty/pagerduty.go":      1,  // external event action
		"pkg/types/training.go":                       1,  // verified infrastructure only
		"pkg/types/replacement.go":                    1,  // verified replacement only
	}
	root := os.DirFS("../..")
	for _, dir := range []string{"internal", "pkg", "cmd"} {
		err := fs.WalkDir(root, dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") || strings.HasPrefix(path, "internal/store/storetest/") {
				return nil
			}
			src, err := fs.ReadFile(root, path)
			if err != nil {
				return err
			}
			var s scanner.Scanner
			s.Init(token.NewFileSet().AddFile(path, -1, len(src)), src, nil, 0)
			n := 0
			for {
				_, tok, lit := s.Scan()
				if tok == token.EOF {
					break
				}
				switch tok {
				case token.STRING:
					value, _ := strconv.Unquote(lit)
					if value == "resolve" || value == "resolve-unchecked" || strings.Contains(value, "'resolve'") || strings.Contains(value, "'resolve-unchecked'") ||
						strings.Contains(value, "node-replaced") || strings.Contains(value, "node-gone") || strings.Contains(value, "node-unknown") {
						n++
					}
				case token.IDENT:
					switch lit {
					case "ResolveAction", "ResolveUncheckedAction", "UncheckedResolution", "VerificationResolution", "VerifiedStepResults", "ReportStepResults", "DisplayStepResults",
						"NodeGoneAction", "NodeUnknownAction", "IsVanishedNodeAction":
						n++
					}
				}
			}
			if n != want[path] {
				t.Errorf("%s: %d resolution references, want %d. Check the treatment of unchecked and vanished node resolutions.", path, n, want[path])
			}
			delete(want, path)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(want) > 0 {
		t.Errorf("missing resolution readers: %v", want)
	}
}
