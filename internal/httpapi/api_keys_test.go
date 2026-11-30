// SPDX-License-Identifier: Apache-2.0

package httpapi

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

var snakeCase = regexp.MustCompile(`^[a-z0-9]+(_[a-z0-9]+)*$`)

// externalSchemas are request bodies whose format another program defines:
// the webhooks of Alertmanager and vmalert.
var externalSchemas = map[string]bool{
	"github.com/kubeneuron/kubeneuron/internal/detect.AlertmanagerWebhook": true,
	"github.com/kubeneuron/kubeneuron/internal/detect.Alert":               true,
}

// keylessDecodes are the functions that decode a value of type any only to
// see whether more input follows; the value has no keys to check.
var keylessDecodes = map[string]bool{"ensureJSONEOF": true}

// TestAPIKeysAreSnakeCase finds every value this package hands to
// encoding/json, the responses it writes and the requests it reads, and
// fails on each key of them that is not snake_case, the Go name of a field
// that has no JSON key among them. A value of type any or of a type
// parameter is followed back to the callers that pass it, and a map or slice
// literal, a variable or a call to the values they are built from, so a new
// handler is checked without a change here. Map keys are data, and a type
// with its own JSON or text marshaler chooses its keys.
func TestAPIKeysAreSnakeCase(t *testing.T) {
	cfg := &packages.Config{Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 {
		t.Fatalf("loaded %d packages, want this one", len(pkgs))
	}
	if len(pkgs[0].Errors) > 0 {
		t.Fatalf("load the package: %v", pkgs[0].Errors)
	}
	c := newKeyCheck(pkgs[0])
	c.findRoots()
	if len(c.roots) < 50 {
		t.Fatalf("found %d values handed to encoding/json, fewer than the handlers have", len(c.roots))
	}
	for _, r := range c.roots {
		c.walk(r, r.typ, r.path, "", map[types.Type]bool{})
	}
	problems := make([]string, 0, len(c.problems))
	for problem, example := range c.problems {
		problems = append(problems, problem+", e.g. "+example)
	}
	sort.Strings(problems)
	for _, problem := range problems {
		t.Error(problem)
	}
}

type keyRoot struct {
	where, mode, path string
	typ               types.Type
	sub               map[*types.TypeParam]types.Type
}

type keyCheck struct {
	pkg      *packages.Package
	decls    map[*types.Func]*ast.FuncDecl
	calls    map[*types.Func][]*ast.CallExpr
	callers  map[*ast.CallExpr]*ast.FuncDecl
	roots    []keyRoot
	problems map[string]string
}

func newKeyCheck(pkg *packages.Package) *keyCheck {
	c := &keyCheck{pkg: pkg, decls: map[*types.Func]*ast.FuncDecl{}, calls: map[*types.Func][]*ast.CallExpr{},
		callers: map[*ast.CallExpr]*ast.FuncDecl{}, problems: map[string]string{}}
	for _, file := range pkg.Syntax {
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			if fn, ok := pkg.TypesInfo.Defs[fd.Name].(*types.Func); ok {
				c.decls[fn] = fd
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if callee, _ := c.callee(call); callee != nil {
						c.calls[callee] = append(c.calls[callee], call)
						c.callers[call] = fd
					}
				}
				return true
			})
		}
	}
	return c
}

func (c *keyCheck) findRoots() {
	for fn, calls := range c.calls {
		mode, arg := jsonArgument(fn)
		for _, call := range calls {
			if mode != "" && arg < len(call.Args) {
				c.addRoot(c.callers[call], call.Args[arg], mode, "", nil, 0)
			}
		}
	}
}

// callee returns the function a call calls, uninstantiated, and the
// identifier that names it.
func (c *keyCheck) callee(call *ast.CallExpr) (*types.Func, *ast.Ident) {
	fun := ast.Unparen(call.Fun)
	switch x := fun.(type) {
	case *ast.IndexExpr:
		fun = x.X
	case *ast.IndexListExpr:
		fun = x.X
	}
	var id *ast.Ident
	switch x := fun.(type) {
	case *ast.Ident:
		id = x
	case *ast.SelectorExpr:
		id = x.Sel
	}
	if id == nil {
		return nil, nil
	}
	fn, _ := c.pkg.TypesInfo.Uses[id].(*types.Func)
	if fn == nil {
		return nil, nil
	}
	return fn.Origin(), id
}

// jsonArgument says whether fn encodes (a response) or decodes (a request)
// JSON, and which of its arguments is the value.
func jsonArgument(fn *types.Func) (string, int) {
	if fn.Pkg() == nil || fn.Pkg().Path() != "encoding/json" {
		return "", 0
	}
	recv := ""
	if r := fn.Type().(*types.Signature).Recv(); r != nil {
		recv = types.TypeString(r.Type(), nil)
	}
	switch {
	case recv == "" && (fn.Name() == "Marshal" || fn.Name() == "MarshalIndent"):
		return "response", 0
	case recv == "" && fn.Name() == "Unmarshal":
		return "request", 1
	case strings.HasSuffix(recv, ".Encoder") && fn.Name() == "Encode":
		return "response", 0
	case strings.HasSuffix(recv, ".Decoder") && fn.Name() == "Decode":
		return "request", 0
	}
	return "", 0
}

// addRoot records the value arg, which decl hands to encoding/json, or
// follows it to the values it is built from.
func (c *keyCheck) addRoot(decl *ast.FuncDecl, arg ast.Expr, mode, path string, sub map[*types.TypeParam]types.Type, depth int) {
	where := c.pos(arg) + " " + decl.Name.Name
	if depth > 8 {
		c.problem(where, "the value of "+exprString(arg)+" is passed on too deep to follow", path)
		return
	}
	info := c.pkg.TypesInfo
	typ := info.TypeOf(arg)
	fn, _ := info.Defs[decl.Name].(*types.Func)
	if typ == nil || fn == nil {
		c.problem(where, "the type of "+exprString(arg)+" is not known", path)
		return
	}
	expr := ast.Unparen(arg)
	if mode == "request" {
		if p, ok := types.Unalias(typ).(*types.Pointer); ok {
			typ = p.Elem()
		}
		if u, ok := expr.(*ast.UnaryExpr); ok && u.Op == token.AND {
			expr = ast.Unparen(u.X)
		}
	}
	if isInterface(typ) || hasInterfaceElements(typ) {
		switch e := expr.(type) {
		case *ast.CompositeLit:
			for _, elt := range e.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					c.addRoot(decl, kv.Value, mode, path+"."+keyString(kv.Key), sub, depth)
				} else {
					c.addRoot(decl, elt, mode, path+"[]", sub, depth)
				}
			}
			return
		case *ast.Ident:
			v, _ := info.ObjectOf(e).(*types.Var)
			if v == nil {
				break
			}
			if params := fn.Type().(*types.Signature).Params(); isInterface(typ) {
				for i := range params.Len() {
					if params.At(i) != v {
						continue
					}
					if len(c.calls[fn]) == 0 {
						c.problem(where, "no call in this package passes "+v.Name()+" to "+fn.Name(), path)
					}
					for _, call := range c.calls[fn] {
						if i < len(call.Args) {
							c.addRoot(c.callers[call], call.Args[i], mode, path, sub, depth+1)
						}
					}
					return
				}
			}
			if values := c.assignments(decl, v); len(values) > 0 {
				for _, value := range values {
					c.addRoot(decl, value.expr, mode, path+value.key, sub, depth)
				}
				return
			}
		case *ast.CallExpr:
			callee, _ := c.callee(e)
			if body := c.decls[callee]; body != nil && isInterface(typ) {
				found := false
				ast.Inspect(body.Body, func(n ast.Node) bool {
					if _, ok := n.(*ast.FuncLit); ok {
						return false
					}
					if ret, ok := n.(*ast.ReturnStmt); ok && len(ret.Results) == 1 {
						found = true
						c.addRoot(body, ret.Results[0], mode, path, sub, depth+1)
					}
					return true
				})
				if found {
					return
				}
			}
		}
		if isInterface(typ) {
			if !keylessDecodes[decl.Name.Name] {
				c.problem(where, "the value of "+exprString(arg)+" has static type "+typ.String()+", which this test cannot follow", path)
			}
			return
		}
	}
	if hasFreeTypeParam(typ, sub) && fn.Type().(*types.Signature).TypeParams().Len() > 0 {
		params := fn.Type().(*types.Signature).TypeParams()
		if len(c.calls[fn]) == 0 {
			c.problem(where, "no call in this package instantiates "+fn.Name(), path)
		}
		for _, call := range c.calls[fn] {
			_, id := c.callee(call)
			instance, ok := info.Instances[id]
			if !ok || hasFreeTypeParams(instance.TypeArgs) {
				c.problem(c.pos(call)+" "+c.callers[call].Name.Name, "a call of "+fn.Name()+" with a type that is not known", path)
				continue
			}
			bound := map[*types.TypeParam]types.Type{}
			for k, v := range sub {
				bound[k] = v
			}
			for i := range min(params.Len(), instance.TypeArgs.Len()) {
				bound[params.At(i)] = instance.TypeArgs.At(i)
			}
			c.roots = append(c.roots, keyRoot{where: c.pos(call) + " " + c.callers[call].Name.Name + " via " + fn.Name(), mode: mode, path: path, typ: typ, sub: bound})
		}
		return
	}
	c.roots = append(c.roots, keyRoot{where: where, mode: mode, path: path, typ: typ, sub: sub})
}

type assignedValue struct {
	key  string
	expr ast.Expr
}

// assignments finds what decl stores in v: v := x, v = x, var v = x, and
// v["k"] = x for a map.
func (c *keyCheck) assignments(decl *ast.FuncDecl, v *types.Var) []assignedValue {
	is := func(e ast.Expr) bool {
		id, ok := ast.Unparen(e).(*ast.Ident)
		return ok && c.pkg.TypesInfo.ObjectOf(id) == v
	}
	var out []assignedValue
	ast.Inspect(decl.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			if len(s.Lhs) != len(s.Rhs) {
				return true
			}
			for i, lhs := range s.Lhs {
				if is(lhs) {
					out = append(out, assignedValue{expr: s.Rhs[i]})
				}
				if index, ok := lhs.(*ast.IndexExpr); ok && is(index.X) {
					out = append(out, assignedValue{key: "." + keyString(index.Index), expr: s.Rhs[i]})
				}
			}
		case *ast.ValueSpec:
			for i, name := range s.Names {
				if c.pkg.TypesInfo.ObjectOf(name) == v && i < len(s.Values) {
					out = append(out, assignedValue{expr: s.Values[i]})
				}
			}
		}
		return true
	})
	return out
}

// walk checks the keys of every struct that typ holds, as encoding/json
// writes or reads them.
func (c *keyCheck) walk(r keyRoot, typ types.Type, path, owner string, seen map[types.Type]bool) {
	switch t := types.Unalias(typ).(type) {
	case *types.Named:
		if seen[t] || hasOwnMarshaler(t, r.mode) {
			return
		}
		seen[t] = true
		c.walk(r, t.Underlying(), path, types.TypeString(t, nil), seen)
	case *types.Pointer:
		c.walk(r, t.Elem(), path, owner, seen)
	case *types.Slice:
		if b, ok := types.Unalias(t.Elem()).(*types.Basic); ok && b.Kind() == types.Byte {
			return
		}
		c.walk(r, t.Elem(), path+"[]", owner, seen)
	case *types.Array:
		c.walk(r, t.Elem(), path+"[]", owner, seen)
	case *types.Map:
		c.walk(r, t.Elem(), path+"{}", owner, seen)
	case *types.Interface:
		c.problem(r.where, owner+" at "+path+" holds "+t.String()+", whose keys this test cannot see", path)
	case *types.TypeParam:
		if bound, ok := r.sub[t]; ok {
			c.walk(r, bound, path, owner, seen)
			return
		}
		c.problem(r.where, owner+" at "+path+" holds a type parameter that is not known", path)
	case *types.Struct:
		external := r.mode == "request" && externalSchemas[owner]
		for i := range t.NumFields() {
			field := t.Field(i)
			tag, hasTag := reflect.StructTag(t.Tag(i)).Lookup("json")
			if tag == "-" {
				continue
			}
			name, _, _ := strings.Cut(tag, ",")
			fieldType := types.Unalias(field.Type())
			if p, ok := fieldType.(*types.Pointer); ok {
				fieldType = types.Unalias(p.Elem())
			}
			if _, isStruct := fieldType.Underlying().(*types.Struct); field.Embedded() && name == "" && isStruct {
				// encoding/json promotes the fields of an embedded struct
				// without a JSON key, exported or not.
				c.walk(r, field.Type(), path, owner, seen)
				continue
			}
			if !field.Exported() {
				continue
			}
			key := name
			switch {
			case name == "" && hasTag:
				key = field.Name()
				c.problem(r.where, fmt.Sprintf("%s.%s has a json tag without a key, so its key is its Go name %s", owner, field.Name(), key), path+"."+key)
			case name == "":
				key = field.Name()
				c.problem(r.where, fmt.Sprintf("%s.%s has no json tag, so its key is its Go name %s", owner, field.Name(), key), path+"."+key)
			case !snakeCase.MatchString(name) && !external:
				c.problem(r.where, fmt.Sprintf("%s.%s has the key %s, which is not snake_case", owner, field.Name(), name), path+"."+key)
			}
			c.walk(r, field.Type(), path+"."+key, owner, seen)
		}
	}
}

// problem records one finding once, with the first place that shows it.
func (c *keyCheck) problem(where, what, path string) {
	if _, ok := c.problems[what]; !ok {
		c.problems[what] = where + " at " + path
	}
}

func (c *keyCheck) pos(n ast.Node) string {
	p := c.pkg.Fset.Position(n.Pos())
	return p.Filename[strings.LastIndex(p.Filename, "/")+1:] + ":" + strconv.Itoa(p.Line)
}

func hasOwnMarshaler(t *types.Named, mode string) bool {
	names := []string{"MarshalJSON", "MarshalText"}
	if mode == "request" {
		names = []string{"UnmarshalJSON", "UnmarshalText"}
	}
	methods := types.NewMethodSet(types.NewPointer(t))
	for _, name := range names {
		if methods.Lookup(t.Obj().Pkg(), name) != nil {
			return true
		}
	}
	return false
}

func isInterface(t types.Type) bool {
	if _, ok := types.Unalias(t).(*types.TypeParam); ok {
		return false
	}
	_, ok := types.Unalias(t).Underlying().(*types.Interface)
	return ok
}

func hasInterfaceElements(t types.Type) bool {
	switch u := types.Unalias(t).Underlying().(type) {
	case *types.Map:
		return isInterface(u.Elem())
	case *types.Slice:
		return isInterface(u.Elem())
	}
	return false
}

// hasFreeTypeParam reports whether t mentions a type parameter that sub does
// not bind.
func hasFreeTypeParam(t types.Type, sub map[*types.TypeParam]types.Type) bool {
	seen := map[types.Type]bool{}
	var visit func(types.Type) bool
	visit = func(t types.Type) bool {
		t = types.Unalias(t)
		if seen[t] {
			return false
		}
		seen[t] = true
		switch tt := t.(type) {
		case *types.TypeParam:
			_, bound := sub[tt]
			return !bound
		case *types.Pointer:
			return visit(tt.Elem())
		case *types.Slice:
			return visit(tt.Elem())
		case *types.Array:
			return visit(tt.Elem())
		case *types.Map:
			return visit(tt.Key()) || visit(tt.Elem())
		case *types.Named:
			for i := range tt.TypeArgs().Len() {
				if visit(tt.TypeArgs().At(i)) {
					return true
				}
			}
		case *types.Struct:
			for i := range tt.NumFields() {
				if visit(tt.Field(i).Type()) {
					return true
				}
			}
		}
		return false
	}
	return visit(t)
}

func hasFreeTypeParams(list *types.TypeList) bool {
	for i := range list.Len() {
		if hasFreeTypeParam(list.At(i), nil) {
			return true
		}
	}
	return false
}

func keyString(e ast.Expr) string {
	if b, ok := e.(*ast.BasicLit); ok && b.Kind == token.STRING {
		if s, err := strconv.Unquote(b.Value); err == nil {
			return s
		}
	}
	return "<" + exprString(e) + ">"
}

func exprString(e ast.Expr) string {
	var names []string
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			names = append(names, id.Name)
		}
		return true
	})
	return strings.Join(names, ".")
}
