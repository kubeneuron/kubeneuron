// SPDX-License-Identifier: Apache-2.0

package auditrows_test

import (
	"go/ast"
	"go/types"
	"testing"

	"golang.org/x/tools/go/packages"
)

// The mode at admission does not tell whether the step ran.
// Review each new access to the audit field, including writes, without
// counting unrelated configuration or Incident fields of the same name.
func TestAuditModeReaders(t *testing.T) {
	cfg := &packages.Config{Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo}
	pkgs, err := packages.Load(cfg, "../controller")
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || len(pkgs[0].Errors) != 0 {
		t.Fatalf("loading controller: %v", pkgs)
	}
	pkg := pkgs[0]
	want := map[string]int{
		"admittedLive":              1, // only a start without a matching outcome
		"rebuildResolvedHistory":    1, // checked close
		"runStep":                   1, // write outcome
		"ownerFoundInstance":        1, // instance evidence
		"transitionWithAudit":       3, // write start, resolution and completion
		"verifyRecycledInventory":   1, // updated pin
		"verifiedResolution":        1, // completed replacement and resolution
		"replacedByStep":            1, // confirmed operation
		"cloudReplacementFromTrail": 1, // evidence after the start check
		"lastLiveDrainStart":        1, // earlier releases only
	}
	for _, file := range pkg.Syntax {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "DryRun" {
					return true
				}
				typ := types.Unalias(pkg.TypesInfo.TypeOf(sel.X))
				if ptr, ok := typ.(*types.Pointer); ok {
					typ = types.Unalias(ptr.Elem())
				}
				named, ok := typ.(*types.Named)
				if ok && named.Obj().Name() == "AuditEntry" {
					name := fn.Name.Name
					want[name]--
					if want[name] < 0 {
						t.Errorf("%s: check audit mode in %s", pkg.Fset.Position(sel.Pos()), name)
					}
				}
				return true
			})
		}
	}
	for name, n := range want {
		if n > 0 {
			t.Errorf("%s: %d audit mode accesses no longer present", name, n)
		}
	}
}
