// SPDX-License-Identifier: Apache-2.0

package types

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestClassValidate(t *testing.T) {
	for _, c := range []ProblemClass{"ecc-dbe", "a", "0", "x.y_z-1", "XID-79", "Xid79", ProblemClass(strings.Repeat("a", MaxClassLength))} {
		if err := c.Validate(); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", c, err)
		}
	}
	for _, c := range []ProblemClass{"", "-a", ".a", "_a", "ecc dbe", "ecc'dbe", "ecc\x1bdbe", "ecc/dbe", "eccé", ProblemClass(strings.Repeat("a", MaxClassLength+1))} {
		err := c.Validate()
		if err == nil {
			t.Errorf("Validate(%q) = nil, want an error", c)
			continue
		}
		if strings.ContainsRune(err.Error(), 0x1b) {
			t.Errorf("Validate(%q) error carries the escape: %q", c, err)
		}
	}
}

// TestBuiltInClassesFollowTheRule reads every ProblemClass constant of the
// package, so a class added later is checked too.
func TestBuiltInClassesFollowTheRule(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			if id, ok := spec.Type.(*ast.Ident); !ok || id.Name != "ProblemClass" {
				return true
			}
			for i, v := range spec.Values {
				lit, ok := v.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				value, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				found++
				if err := ProblemClass(value).Validate(); err != nil {
					t.Errorf("%s: %s: %v", file, spec.Names[i].Name, err)
				}
			}
			return true
		})
	}
	if found < 20 {
		t.Fatalf("found %d ProblemClass constants, want the built-in set", found)
	}
}
