// SPDX-License-Identifier: Apache-2.0

package serverlog

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// isCall says whether e calls pkg.name.
func isCall(e ast.Expr, pkg, name string) bool {
	call, ok := e.(*ast.CallExpr)
	return ok && isSelector(call.Fun, pkg, name)
}

func isSelector(e ast.Expr, pkg, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == pkg
}

// Go's HTTP server writes the peer's address to its own log. Every server our
// binaries start themselves sends that log through New, and the operator,
// whose servers are controller-runtime's, sends Go's standard logger to a
// Writer.
func TestEveryServerLogsWithoutAddresses(t *testing.T) {
	servers, operator := 0, false
	fset := token.NewFileSet()
	for _, dir := range []string{"cmd", "internal", "pkg"} {
		err := filepath.WalkDir(filepath.Join("..", "..", dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			file, err := parser.ParseFile(fset, path, src, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CompositeLit:
					if !isSelector(n.Type, "http", "Server") {
						return true
					}
					servers++
					for _, elt := range n.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "ErrorLog" && isCall(kv.Value, "serverlog", "New") {
							return true
						}
					}
					t.Errorf("%s: this http.Server does not set ErrorLog to serverlog.New", fset.Position(n.Pos()))
				case *ast.CallExpr:
					for _, name := range []string{"ListenAndServe", "ListenAndServeTLS", "Serve", "ServeTLS"} {
						if isSelector(n.Fun, "http", name) {
							t.Errorf("%s: http.%s has no ErrorLog; use an http.Server", fset.Position(n.Pos()), name)
						}
					}
					if filepath.Base(filepath.Dir(path)) == "kubeneuron-operator" && isSelector(n.Fun, "stdlog", "SetOutput") {
						writer, ok := n.Args[0].(*ast.CompositeLit)
						operator = ok && isSelector(writer.Type, "serverlog", "Writer")
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if servers == 0 {
		t.Error("found no http.Server; is the search still right?")
	}
	if !operator {
		t.Error("the operator does not send Go's standard logger to a serverlog.Writer")
	}
}
