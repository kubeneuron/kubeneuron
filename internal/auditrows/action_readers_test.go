// SPDX-License-Identifier: Apache-2.0

package auditrows_test

import (
	"go/ast"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// A playbook step can have the name of any control row, so the action alone
// does not tell which of the two a row is. Row.Control and the other methods
// of this package tell them apart. Every other use of the field is counted
// below with the reason the name is enough there, so a new one is reviewed.
//
// The test sees the field Action of types.AuditEntry and Row in the module's
// packages as this platform builds them, without tests and without this
// package and storetest. It does not see SQL text, the panel, or where the
// name goes after it was read into a variable or a parameter.
func TestAuditActionReaders(t *testing.T) {
	const module = "github.com/kubeneuron/kubeneuron/"
	cfg := &packages.Config{Dir: "../..", Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{
		// Copies the row for this package.
		"cmd/kubeneuronctl.auditRow":      1,
		"internal/controller.auditRow":    1,
		"internal/evidence.auditRow":      1,
		"internal/httpapi.auditRow":       1,
		"internal/store/sqlcore.auditRow": 1,
		"pkg/types.auditRow":              1,

		// Compares with the name of a step.
		"internal/controller.firstStepStart":        2,
		"internal/controller.lastLiveDrainStart":    2,
		"internal/controller.replacedByThisStep":    1,
		"internal/controller.startedBeforeRestart":  1,
		"internal/controller.startedStepName":       1,
		"internal/controller.stepOutcomeAfterStart": 2,

		// Asks this package about the same row as well.
		"internal/controller.notifyAddFirstHold":  3,
		"internal/controller.held":                1, // set from a control row
		"internal/httpapi.latestNodeConditions":   1,
		"pkg/types.CurrentHold":                   6, // the preview hold is told by its params
		"pkg/types.RecoveryAvailabilityFromAudit": 1,

		// The change of state is not one a step makes.
		"internal/controller.rebuildResolvedHistory": 2,
		"internal/controller.releasedAfterClose":     1,
		"pkg/types.Replacement":                      1,
		"pkg/types.VerifiedInfrastructureTime":       1,

		// Withholds the text of a step's row too.
		"pkg/types.resultMayBeRaw": 7,

		// Writes or shows the row.
		"cmd/kubeneuronctl.authorisations":             2,
		"cmd/kubeneuronctl.cmdIncidents":               1,
		"internal/controller.holdForProvider":          1,
		"internal/store/sqlcore.auditArgs":             1,
		"internal/store/sqlcore.auditRows":             1,
		"internal/store/sqlcore.LastNodeAuditIncident": 1, // reads the column
	}
	seen := 0
	for _, pkg := range pkgs {
		if len(pkg.Errors) != 0 {
			t.Fatalf("loading %s: %v", pkg.PkgPath, pkg.Errors)
		}
		path := strings.TrimPrefix(pkg.PkgPath, module)
		if path == "internal/auditrows" || path == "internal/store/storetest" {
			continue
		}
		seen++
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				name := path + " outside a function"
				if fn, ok := decl.(*ast.FuncDecl); ok {
					name = path + "." + fn.Name.Name
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "Action" || !auditField(pkg.TypesInfo.TypeOf(sel.X)) {
						return true
					}
					want[name]--
					if want[name] < 0 {
						t.Errorf("%s: %s reads the action of an audit row; a step can have that name, so use Row.Control", pkg.Fset.Position(sel.Pos()), name)
					}
					return true
				})
			}
		}
	}
	if seen < 10 {
		t.Errorf("loaded %d packages, want the whole module", seen)
	}
	for name, n := range want {
		if n > 0 {
			t.Errorf("%s: %d reads of an action no longer present", name, n)
		}
	}
}

func auditField(typ types.Type) bool {
	if typ == nil {
		return false
	}
	typ = types.Unalias(typ)
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = types.Unalias(ptr.Elem())
	}
	named, ok := typ.(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	switch named.Obj().Pkg().Name() + "." + named.Obj().Name() {
	case "types.AuditEntry", "auditrows.Row":
		return true
	}
	return false
}
