// SPDX-License-Identifier: Apache-2.0

package owntext

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/types"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// formattedErrorsAllowed are the places in the scanned packages that format
// an error's text with %v, %s or %q into an error, by file and format, each
// with why its text is KubeNeuron's own. There are none.
var formattedErrorsAllowed = map[string]string{}

// TestNoErrorTextFormattedIntoErrors reads the operator API, the operations
// package, and what their errors come from: the controller, the approval
// package and the stores. An error value formatted with %v, %s or %q into the
// format of an error loses its origin. Keep the cause with %w instead, or
// allow it above with the reason. An explicitly marked message must have
// a constant format so its origin can be reviewed here.
func TestNoErrorTextFormattedIntoErrors(t *testing.T) {
	cfg := &packages.Config{Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo}
	pkgs, err := packages.Load(cfg, "../operations", "../httpapi", "../controller", "../store/...", "../approval", "../config")
	if err != nil {
		t.Fatal(err)
	}
	errorType := types.Universe.Lookup("error").Type().Underlying().(*types.Interface)
	isError := func(info *types.Info, e ast.Expr) bool {
		tv, ok := info.Types[e]
		return ok && tv.Type != nil && types.Implements(tv.Type, errorType)
	}
	errorCall := func(info *types.Info, e ast.Expr) bool {
		found := false
		ast.Inspect(e, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 0 {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Error" && isError(info, sel.X) {
				found = true
			}
			return !found
		})
		return found
	}
	var found []string
	calls := 0
	for _, pkg := range pkgs {
		if len(pkg.Errors) > 0 {
			t.Fatalf("%s: %v", pkg.PkgPath, pkg.Errors)
		}
		for _, file := range pkg.Syntax {
			name := filepath.Base(pkg.Fset.Position(file.Pos()).Filename)
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				fn := funcName(pkg.TypesInfo, call)
				report := func(format string) {
					key := name + ": " + format
					if _, ok := formattedErrorsAllowed[key]; !ok {
						found = append(found, fmt.Sprintf("%s (%s)", key, pkg.Fset.Position(call.Pos())))
					}
				}
				switch fn {
				case "fmt.Errorf", "github.com/kubeneuron/kubeneuron/internal/owntext.Errorf":
					calls++
					tv := pkg.TypesInfo.Types[call.Args[0]]
					if tv.Value == nil {
						report("<non-constant format>")
						return true
					}
					format := constant.StringVal(tv.Value)
					for i, verb := range verbs(format) {
						if i+1 >= len(call.Args) {
							break
						}
						arg := call.Args[i+1]
						if verb != 'w' && (isError(pkg.TypesInfo, arg) || errorCall(pkg.TypesInfo, arg)) {
							report(format)
						}
					}
				case "errors.New", "github.com/kubeneuron/kubeneuron/internal/owntext.New":
					calls++
					if fn != "errors.New" && pkg.TypesInfo.Types[call.Args[0]].Value == nil {
						report("owntext.New of a non-constant message")
					}
					if errorCall(pkg.TypesInfo, call.Args[0]) {
						report("errors.New of an error's text")
					}
				}
				return true
			})
		}
	}
	if calls < 20 {
		t.Fatalf("checked only %d calls; the test no longer finds them", calls)
	}
	sort.Strings(found)
	for _, f := range found {
		t.Errorf("an error's text formatted into an error: %s", f)
	}
}

func funcName(info *types.Info, call *ast.CallExpr) string {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	fn, ok := info.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil {
		return ""
	}
	return fn.Pkg().Path() + "." + fn.Name()
}

// verbs are the verbs of format, one per argument, in order.
func verbs(format string) []rune {
	var out []rune
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		i++
		for i < len(format) && strings.ContainsRune("+-# 0123456789.[]", rune(format[i])) {
			i++
		}
		if i < len(format) && format[i] != '%' {
			out = append(out, rune(format[i]))
		}
	}
	return out
}
