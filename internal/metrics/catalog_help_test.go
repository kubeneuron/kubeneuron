// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/kubeneuron/kubeneuron/internal/gpucatalog"
)

// The GPU metrics catalog lists some controller and agent series of this
// package with a help line, and its reference page is generated from that
// line. When the catalog said one thing and /metrics another, an operator
// reading both could not tell which was right. One text per series keeps
// them from drifting apart.

// declaredHelp reads this package's source and returns the help text of
// every metric it declares, in both declaration shapes: an Opts literal with
// Name and Help fields, and prometheus.NewDesc(name, help, ...).
func declaredHelp(t *testing.T) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package directory: %v", err)
	}
	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, file)
	}
	help := map[string]string{}
	record := func(nameExpr, helpExpr ast.Expr) {
		name, ok := stringConstant(nameExpr)
		if !ok || !strings.HasPrefix(name, "kubeneuron_") {
			return
		}
		text, ok := stringConstant(helpExpr)
		if !ok {
			t.Errorf("%s: help text is not a string constant, so this test cannot read it", name)
			return
		}
		help[name] = text
	}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.CompositeLit:
				var nameExpr, helpExpr ast.Expr
				for _, el := range v.Elts {
					kv, ok := el.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					key, ok := kv.Key.(*ast.Ident)
					if !ok {
						continue
					}
					switch key.Name {
					case "Name":
						nameExpr = kv.Value
					case "Help":
						helpExpr = kv.Value
					}
				}
				if nameExpr != nil && helpExpr != nil {
					record(nameExpr, helpExpr)
				}
			case *ast.CallExpr:
				if sel, ok := v.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "NewDesc" && len(v.Args) >= 2 {
					record(v.Args[0], v.Args[1])
				}
			}
			return true
		})
	}
	return help
}

// stringConstant evaluates a string literal or a concatenation of them.
func stringConstant(e ast.Expr) (string, bool) {
	switch v := e.(type) {
	case *ast.BasicLit:
		if v.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(v.Value)
		return s, err == nil
	case *ast.BinaryExpr:
		if v.Op != token.ADD {
			return "", false
		}
		left, ok := stringConstant(v.X)
		if !ok {
			return "", false
		}
		right, ok := stringConstant(v.Y)
		return left + right, ok
	case *ast.ParenExpr:
		return stringConstant(v.X)
	}
	return "", false
}

func TestCatalogHelpMatchesServedHelp(t *testing.T) {
	help := declaredHelp(t)
	checked := 0
	for _, f := range gpucatalog.Fields {
		if f.Source != gpucatalog.SourceController && f.Source != gpucatalog.SourceAgent {
			continue
		}
		checked++
		served, ok := help[f.Series]
		if !ok {
			t.Errorf("%s: in the catalog, but this package declares no such metric", f.Series)
			continue
		}
		if served != f.Help {
			t.Errorf("%s: catalog help and served help differ\ncatalog: %s\nserved:  %s", f.Series, f.Help, served)
		}
	}
	if checked == 0 {
		t.Fatal("no controller or agent series in the catalog; the test checked nothing")
	}
}
