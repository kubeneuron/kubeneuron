// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestRecordedReasonIsOurOwn reads the package: a reason that an ended
// replacement keeps is marked as KubeNeuron's own text (OwnReason), and the
// webhook, the message and an ordinary reader get it because of the mark. The
// mark is as true as the callers are, so a reason that one of them builds from
// an error's text fails here, also through a variable, a function of this
// package or a parameter.
func TestRecordedReasonIsOurOwn(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	r := newReasonReader(fset, files)
	for _, problem := range r.problems() {
		t.Error(problem)
	}
	if r.checked < 25 {
		t.Fatalf("checked only %d reasons; the test no longer finds them", r.checked)
	}
	if want := []string{"endRemoveFirstNoticed", "endSuccessorWithFallback"}; !slices.Equal(r.markers(), want) {
		t.Fatalf("%v mark a reason as KubeNeuron's own, want only %v, whose callers this test reads", r.markers(), want)
	}
}

// The reader finds an error's text on each way it can take to a reason, and
// accepts the ways that KubeNeuron's own text takes.
func TestReasonReaderFindsErrorText(t *testing.T) {
	const ends = `package p
func (c *C) endSuccessorWithFallback(ctx X, inc *I, outcome string, reason failure) error { return nil }
func (c *C) endSuccessor(ctx X, inc *I, outcome, reason string) error { return c.endSuccessorWithFallback(ctx, inc, outcome, ownFailure(reason)) }
func (c *C) endRemoveFirstNoticed(ctx X, inc *I, outcome, reason string, notice *N) error { return nil }
func (c *C) endRemoveFirst(ctx X, inc *I, outcome, reason string) error { return c.endRemoveFirstNoticed(ctx, inc, outcome, reason, nil) }
func (h handover) message() string { return h.What + h.Check }
func ownFailure(text string) failure { return failure{said: text} }
func errorFailure(what string, err error) failure { f := failure{said: what, auditDetail: err.Error()}; return f }
func kind(err error) string { if err == ErrGone { return ErrGone.Error() }; return "of no known kind" }
func leak(err error) string { return "it failed: " + err.Error() }
`
	for name, tc := range map[string]struct {
		body string
		bad  bool
	}{
		"own text":                    {`func (c *C) f(err error) { c.endSuccessor(ctx, inc, o, "looked") }`, false},
		"the kind of an error":        {`func (c *C) f(err error) { c.endSuccessor(ctx, inc, o, "looked: "+kind(err)) }`, false},
		"a fixed error":               {`func (c *C) f(err error) { c.endRemoveFirst(ctx, inc, o, cloud.ErrGone.Error()) }`, false},
		"a failure of an error":       {`func (c *C) f(err error) { r := errorFailure("w", err); r.said += "."; c.endSuccessorWithFallback(ctx, inc, o, r) }`, false},
		"an error's text":             {`func (c *C) f(err error) { c.endRemoveFirst(ctx, inc, o, err.Error()) }`, true},
		"an error formatted":          {`func (c *C) f(failure error) { c.endSuccessor(ctx, inc, o, fmt.Sprintf("x: %v", failure)) }`, true},
		"through a variable":          {`func (c *C) f(e error) { why := "x"; if e != nil { why = e.Error() }; c.endSuccessor(ctx, inc, o, why) }`, true},
		"through an error's variable": {`func (c *C) f() { _, rerr := g(); why := fmt.Sprint(rerr); c.endSuccessor(ctx, inc, o, why) }`, true},
		"through a function":          {`func (c *C) f(err error) { c.endSuccessor(ctx, inc, o, leak(err)) }`, true},
		"through a parameter":         {`func (c *C) g(why string) { c.endSuccessor(ctx, inc, o, why) }; func (c *C) f(err error) { c.g(err.Error()) }`, true},
		"added to a failure":          {`func (c *C) f(err error) { r := ownFailure("w"); r.said += err.Error(); c.endSuccessorWithFallback(ctx, inc, o, r) }`, true},
		"a context's error":           {`func (c *C) f() { c.endSuccessor(ctx, inc, o, "x: "+fmt.Sprint(ctx.Err())) }`, true},
		"in a method's receiver":      {`func (c *C) f(err error) { h := handover{What: "w"}; h.What += " " + err.Error(); c.endSuccessorWithFallback(ctx, inc, o, ownFailure(h.message())) }`, true},
		"own text in a receiver":      {`func (c *C) f(err error) { h := handover{What: "w"}; h.What += " looked"; c.endSuccessorWithFallback(ctx, inc, o, ownFailure(h.message())) }`, false},
		"with a notice":               {`func (c *C) f(err error) { c.endRemoveFirstNoticed(ctx, inc, o, err.Error(), n) }`, true},
		"the audit detail":            {`func (c *C) f(err error) { r := errorFailure("w", err); c.endRemoveFirst(ctx, inc, o, r.auditDetail) }`, true},
	} {
		t.Run(name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "sample.go", ends+tc.body, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := newReasonReader(fset, []*ast.File{file}).problems(); (len(got) > 0) != tc.bad {
				t.Fatalf("problems %v, want some: %v", got, tc.bad)
			}
		})
	}
}

// reasonReader follows the reasons given to the functions that end a
// replacement back to where their text comes from. It reads names, not types.
type reasonReader struct {
	fset    *token.FileSet
	funcs   map[string][]*ast.FuncDecl
	seen    map[ast.Node]bool
	checked int
}

func newReasonReader(fset *token.FileSet, files []*ast.File) *reasonReader {
	r := &reasonReader{fset: fset, funcs: map[string][]*ast.FuncDecl{}, seen: map[ast.Node]bool{}}
	for _, file := range files {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				r.funcs[fn.Name.Name] = append(r.funcs[fn.Name.Name], fn)
			}
		}
	}
	return r
}

// markers names the functions that set OwnReason, sorted.
func (r *reasonReader) markers() []string {
	var out []string
	for name, fns := range r.funcs {
		for _, fn := range fns {
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.AssignStmt:
					for _, lhs := range n.Lhs {
						if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "OwnReason" {
							out = append(out, name)
						}
					}
				case *ast.CompositeLit:
					if len(keyed(n, "OwnReason")) > 0 {
						out = append(out, name)
					}
				}
				return true
			})
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// problems is every reason that reads an error's text, by its position.
func (r *reasonReader) problems() []string {
	type sink struct {
		name string
		arg  int
	}
	var out []string
	queue := []sink{{"endSuccessorWithFallback", 3}, {"endRemoveFirstNoticed", 3}}
	for i := 0; i < len(queue); i++ {
		for _, fns := range r.funcs {
			for _, fn := range fns {
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok || typeName(call.Fun) != queue[i].name || len(call.Args) <= queue[i].arg {
						return true
					}
					r.checked++
					clear(r.seen)
					why, params := r.read(fn, call.Args[queue[i].arg])
					if why != "" {
						out = append(out, r.fset.Position(call.Pos()).String()+": the reason given to "+queue[i].name+" is built from "+why)
					}
					// The caller's own parameter is a reason too.
					for _, p := range params {
						if next := (sink{fn.Name.Name, p}); !slices.Contains(queue, next) {
							queue = append(queue, next)
						}
					}
					return true
				})
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// classifiers are the functions of other packages that take an error and
// answer with a text of KubeNeuron's own for its kind.
var classifiers = []string{"capacityreason.FromError", "capacityreason.GuidanceOf", "stepfailure.FromProvider"}

// fixedError is the name of an error whose text is fixed in the source.
var fixedError = regexp.MustCompile(`^[eE]rr[A-Z]`)

// read says how expr, in fn, reads an error's text, or "", and which of fn's
// parameters it takes.
func (r *reasonReader) read(fn *ast.FuncDecl, expr ast.Expr) (why string, params []int) {
	if r.seen[expr] {
		return "", nil
	}
	r.seen[expr] = true
	follow := func(e ast.Expr) {
		w, p := r.read(fn, e)
		if why == "" {
			why = w
		}
		params = append(params, p...)
	}
	switch e := expr.(type) {
	case *ast.ParenExpr:
		follow(e.X)
	case *ast.StarExpr:
		follow(e.X)
	case *ast.UnaryExpr:
		follow(e.X)
	case *ast.BinaryExpr:
		follow(e.X)
		follow(e.Y)
	case *ast.IndexExpr:
		follow(e.X)
	case *ast.SliceExpr:
		follow(e.X)
	case *ast.TypeAssertExpr:
		follow(e.X)
	case *ast.SelectorExpr:
		switch e.Sel.Name {
		case "auditDetail", "Output", "Error", "Cause":
			return "a field " + e.Sel.Name, nil
		}
		follow(e.X)
	case *ast.CompositeLit:
		said := keyed(e, "said", "What", "Check", "Command")
		for _, value := range said {
			follow(value)
		}
	case *ast.Ident:
		return r.readName(fn, e)
	case *ast.CallExpr:
		name := typeName(e.Fun)
		sel, method := e.Fun.(*ast.SelectorExpr)
		if method && name == "Error" && len(e.Args) == 0 {
			if fixedError.MatchString(typeName(sel.X)) {
				return "", nil
			}
			return "Error()", nil
		}
		if method && (name == "Err" || name == "Cause") {
			return name + "()", nil
		}
		if own := r.funcs[name]; len(own) > 0 {
			if method {
				follow(sel.X)
			}
			for _, callee := range own {
				if w := r.readResults(callee); w != "" && why == "" {
					why = name + ", which returns " + w
				}
				// What the callee does with an error is read there.
				for i, arg := range e.Args {
					if !isErrorParam(callee, i) {
						follow(arg)
					}
				}
			}
			return why, params
		}
		if method {
			if slices.Contains(classifiers, typeName(sel.X)+"."+name) {
				return "", nil
			}
			follow(sel.X)
		}
		for _, arg := range e.Args {
			follow(arg)
		}
	}
	return why, params
}

// readResults says how what fn returns reads an error's text, or "".
func (r *reasonReader) readResults(fn *ast.FuncDecl) string {
	why := ""
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		ret, ok := n.(*ast.ReturnStmt)
		if !ok || len(ret.Results) == 0 {
			return true
		}
		// The text comes first; an error beside it is not part of it.
		if w, _ := r.read(fn, ret.Results[0]); w != "" && why == "" {
			why = w
		}
		return true
	})
	return why
}

// readName reads every value fn gives the name, and to its text fields.
func (r *reasonReader) readName(fn *ast.FuncDecl, id *ast.Ident) (why string, params []int) {
	if id.Name == "err" || strings.HasSuffix(id.Name, "err") || (strings.HasSuffix(id.Name, "Err") && len(id.Name) > 3) {
		return "the error " + id.Name, nil
	}
	i := 0
	for _, field := range fn.Type.Params.List {
		for _, name := range field.Names {
			if name.Name == id.Name {
				if typeName(field.Type) == "error" {
					return "the error " + id.Name, nil
				}
				params = append(params, i)
			}
			i++
		}
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		var names []ast.Expr
		var values []ast.Expr
		switch n := n.(type) {
		case *ast.AssignStmt:
			names, values = n.Lhs, n.Rhs
		case *ast.ValueSpec:
			if typeName(n.Type) == "error" && slices.ContainsFunc(n.Names, func(name *ast.Ident) bool { return name.Name == id.Name }) {
				why = "the error " + id.Name
			}
			for _, name := range n.Names {
				names = append(names, name)
			}
			values = n.Values
		default:
			return true
		}
		for i, name := range names {
			if sel, ok := name.(*ast.SelectorExpr); ok && slices.Contains([]string{"said", "What", "Check"}, sel.Sel.Name) {
				name = sel.X
			}
			if ident, ok := name.(*ast.Ident); !ok || ident.Name != id.Name || len(values) == 0 {
				continue
			}
			value := values[0]
			if len(values) == len(names) {
				value = values[i]
			}
			w, p := r.read(fn, value)
			if why == "" {
				why = w
			}
			params = append(params, p...)
		}
		return true
	})
	return why, params
}

func isErrorParam(fn *ast.FuncDecl, arg int) bool {
	i := 0
	for _, field := range fn.Type.Params.List {
		for range field.Names {
			if i == arg {
				return typeName(field.Type) == "error"
			}
			i++
		}
	}
	return false
}
