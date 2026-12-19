// Command archcheck extracts source facts. Rules and presentation live in check.py.
// Only project packages participate in name resolution, so a Linux build host
// and a populated module cache are unnecessary.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const module = "project-alpha/"

type source struct {
	transactions      map[*types.Func]*types.Var
	transactionParams map[*types.Var]bool
	requests          map[types.Object]*ast.CallExpr
	proxies           map[types.Object]bool
	files             *token.FileSet
	units             map[string][]*ast.File
	packages          map[string]*types.Package
	info              types.Info
	flow              callbackFlow
	spawns            map[*ast.FuncLit]bool
	sqlValues         map[types.Object][]ast.Expr
	embeddedSQL       map[types.Object]bool
}

func (s *source) Import(path string) (*types.Package, error) {
	if p := s.packages[path]; p != nil {
		return p, nil
	}
	name := path[strings.LastIndex(path, "/")+1:]
	if files := s.units[path]; len(files) != 0 {
		name = files[0].Name.Name
	}
	p := types.NewPackage(path, name)
	s.packages[path] = p
	if files := s.units[path]; len(files) != 0 {
		// Preserve valid bindings even when platform-specific or external
		// symbols are unresolved. Never match a method by spelling alone.
		cfg := types.Config{Importer: s, Error: func(error) {}}
		if err := types.NewChecker(&cfg, s.files, p, &s.info).Files(files); err != nil && !p.Complete() {
			return nil, err
		}
	} else {
		p.MarkComplete()
	}
	return p, nil
}

type lexeme struct {
	Text string
	Line int
}

type record struct {
	Quality      []metric
	File         string
	TestRefs     []lexeme      `json:",omitempty"`
	TestRequests []testRequest `json:",omitempty"`
	External     []lexeme      `json:",omitempty"`
	Imports      []lexeme
	ImportUses   map[string][]lexeme
	Functions    []*function
	Types        []shape
	Strings      []lexeme
	Patterns     []routePattern
}

type shape struct {
	Name   string
	Line   int
	Fields []string
}

type function struct {
	request                             types.Object
	params                              []*types.Var
	Network                             []requestEffect
	Name, Receiver                      string
	HTTP                                bool
	Line, End, Decisions, Unresolved    int
	Calls                               []call
	Actions, Fields                     []lexeme
	Matchers                            []string
	Endpoints                           []endpoint `json:",omitempty"`
	Objects                             []shape
	Bindings, Routes, Assertions, Zeros []lexeme
	SQL                                 []sqlFact
	StateValues                         []stateValue
	Dynamic                             []*dynamic
}

type call struct {
	Paths     map[int][]string `json:",omitempty"`
	ArgParams []int
	Target    string
	Spawn     bool
	Line      int
	Args      []string
	Locks     []lexeme
}

func symbol(fn *types.Func) (string, string) {
	if fn == nil || fn.Pkg() == nil || !strings.HasPrefix(fn.Pkg().Path(), module) {
		return "", ""
	}
	pkg := strings.TrimPrefix(strings.TrimPrefix(fn.Pkg().Path(), module), "internal/")
	receiver := ""
	if r := fn.Signature().Recv(); r != nil {
		t := r.Type()
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		if n, ok := t.(*types.Named); ok {
			receiver = pkg + "." + n.Obj().Name()
		} else {
			return "", ""
		}
	}
	if receiver != "" {
		pkg = receiver
	}
	return pkg + "." + fn.Name(), receiver
}

func (s *source) target(x ast.Expr) string {
	var id *ast.Ident
	switch e := x.(type) {
	case *ast.Ident:
		id = e
	case *ast.SelectorExpr:
		id = e.Sel
	default:
		return ""
	}
	fn, _ := s.info.Uses[id].(*types.Func)
	name, _ := symbol(fn)
	return name
}

func (s *source) line(n ast.Node) int { return s.files.PositionFor(n.Pos(), false).Line }

var sqlStart = regexp.MustCompile(`(?is)^(?:\s|--[^\n]*\n|/\*.*?\*/)*(select|with|update|insert|replace|delete|create|alter)\s+`)

func literal(x *ast.BasicLit) string {
	if x.Kind == token.STRING {
		v, _ := strconv.Unquote(x.Value)
		return v
	}
	return ""
}

func expr(x ast.Expr) string {
	switch v := x.(type) {
	case *ast.BasicLit:
		return literal(v)
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return expr(v.X) + "." + v.Sel.Name
	case *ast.BinaryExpr:
		if v.Op == token.ADD {
			return expr(v.X) + expr(v.Y)
		}
	}
	return "?"
}

type guard struct {
	lock lexeme
	end  token.Pos
}

// Only model statements in the same lexical block. A deferred unlock lasts
// through the block. Nested calls inherit the evidence at the call site.
func (s *source) inspect(f *function, body *ast.BlockStmt, out *record) {
	f.SQL = s.sqlFacts(body)
	f.StateValues = s.stateValues(body)
	paths := s.localPaths(body)
	var guards []guard
	var stack []ast.Node
	labels := map[string]int{}
	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		line := s.line(n)
		// Bind requests in source order so a later reuse of the same variable
		// cannot overwrite an earlier send.
		switch value := n.(type) {
		case *ast.AssignStmt:
			if len(value.Rhs) > 0 && len(value.Lhs) > 0 {
				s.indexHTTP(value.Lhs[0], value.Rhs[0])
			}
		case *ast.ValueSpec:
			if len(value.Values) > 0 && len(value.Names) > 0 {
				s.indexHTTP(value.Names[0], value.Values[0])
			}
		}
		s.assignments(f.Name, n)
		s.relations(f, n)
		switch x := n.(type) {
		case *ast.FuncLit:
			key := s.callbackKey(x, stack[len(stack)-1])
			if key != "" {
				labels[key]++
				label := f.Name + "#" + key
				if labels[key] > 1 {
					label += fmt.Sprintf("[%d]", labels[key])
				}
				s.flow.literals[x] = label
				child := &function{Name: label, Line: line, End: s.lineEnd(x)}
				for _, field := range x.Type.Params.List {
					for _, id := range field.Names {
						param, _ := s.info.Defs[id].(*types.Var)
						child.params = append(child.params, param)
					}
				}
				if s.spawns[x] {
					f.Calls = append(f.Calls, call{Target: label, Spawn: true, Line: line})
				} else {
					f.Bindings = append(f.Bindings, lexeme{child.Name, line})
				}
				out.Functions = append(out.Functions, child)
				s.inspect(child, x.Body, out)
				return false
			}
		case *ast.BasicLit:
			value := literal(x)
			if strings.HasPrefix(value, "/api/") {
				f.Routes = append(f.Routes, lexeme{value, line})
			}
		case *ast.CaseClause:
			f.Decisions++
			for _, v := range x.List {
				if value := s.sqlConstant(v); strings.HasPrefix(value, "/") {
					f.Actions = append(f.Actions, lexeme{value, s.line(v)})
				}
			}
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.CommClause:
			f.Decisions++
		case *ast.BinaryExpr:
			if x.Op == token.LAND || x.Op == token.LOR {
				f.Decisions++
			}
		case *ast.TypeAssertExpr:
			if x.Type != nil {
				a, ok := stack[len(stack)-1].(*ast.AssignStmt)
				if !ok || len(a.Lhs) != 2 || len(a.Rhs) != 1 {
					f.Assertions = append(f.Assertions, lexeme{types.ExprString(x.Type), line})
				}
			}
		case *ast.ReturnStmt:
			if len(x.Results) == 3 && types.ExprString(x.Results[0]) == "0" && expr(x.Results[1]) == "nil" && expr(x.Results[2]) == "nil" {
				f.Zeros = append(f.Zeros, lexeme{"0,nil,nil", line})
			}
		case *ast.CallExpr:
			if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
				name := expr(sel.X)
				switch sel.Sel.Name {
				case "Lock", "RLock":
					if _, ok := stack[len(stack)-1].(*ast.ExprStmt); ok {
						for i := len(stack) - 2; i >= 0; i-- {
							if b, ok := stack[i].(*ast.BlockStmt); ok {
								guards = append(guards, guard{lexeme{name, line}, b.End()})
								break
							}
						}
					}
				case "Unlock", "RUnlock":
					if _, ok := stack[len(stack)-1].(*ast.ExprStmt); ok {
						for i := len(guards) - 1; i >= 0; i-- {
							if guards[i].lock.Text == name && guards[i].end > x.Pos() {
								guards[i].end = x.Pos()
								break
							}
						}
					}
				}
			}
			_, spawn := stack[len(stack)-1].(*ast.GoStmt)
			c := call{Line: line, Spawn: spawn}
			for _, g := range guards {
				if g.end > x.Pos() {
					c.Locks = append(c.Locks, g.lock)
				}
			}
			s.httpEffect(f, x, c)
			for i, arg := range x.Args {
				arg = s.withoutQuery(arg)
				if candidates := paths[s.pathKey(arg)]; len(candidates) > 0 {
					if c.Paths == nil {
						c.Paths = map[int][]string{}
					}
					c.Paths[i] = candidates
				}
				value := s.httpValue(arg)
				if sel, ok := arg.(*ast.SelectorExpr); ok && sel.Sel.Name == "Method" && f.request != nil && s.object(sel.X) == f.request {
					value = "*"
				}
				c.Args = append(c.Args, value)
				index := -1
				for i, param := range f.params {
					if s.object(arg) == param {
						index = i
					}
				}
				c.ArgParams = append(c.ArgParams, index)
			}
			if s.dynamicCall(f, x, c) {
				break
			}
			c.Target = s.target(x.Fun)
			if c.Target == "" {
				if _, ok := x.Fun.(*ast.SelectorExpr); ok {
					f.Unresolved++
				}
				break
			}
			f.Calls = append(f.Calls, c)
		}
		stack = append(stack, n)
		return true
	})
}

func (s *source) lineEnd(n ast.Node) int { return s.files.PositionFor(n.End(), false).Line }

func (s *source) extract(path string, file *ast.File) record {
	out := record{File: path, Quality: quality(file, s.files, &s.info), ImportUses: map[string][]lexeme{}}
	for _, group := range file.Comments {
		for _, c := range group.List {
			hint := strings.Fields(strings.TrimPrefix(c.Text, "//"))
			if len(hint) > 0 && hint[0] == "archcheck:external" {
				out.External = append(out.External, lexeme{strings.Join(hint[1:], " "), s.line(c)})
			}
		}
	}
	for _, imp := range file.Imports {
		p := literal(imp.Path)
		if strings.HasPrefix(p, module) {
			out.Imports = append(out.Imports, lexeme{strings.TrimPrefix(p, module), s.line(imp)})
		}
	}
	// Index before SQL, state and call extraction so the three agree about the owner.
	s.spawns = map[*ast.FuncLit]bool{}
	s.requests = map[types.Object]*ast.CallExpr{}
	s.proxies = map[types.Object]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if stmt, ok := n.(*ast.GoStmt); ok {
			if lit, ok := ast.Unparen(stmt.Call.Fun).(*ast.FuncLit); ok {
				s.spawns[lit] = true
			}
		}
		switch v := n.(type) {
		case *ast.ValueSpec:
			if len(v.Names) == len(v.Values) {
				for i, x := range v.Values {
					s.pattern(&out, v.Names[i], x)
				}
			}
		case *ast.AssignStmt:
			if len(v.Lhs) == len(v.Rhs) {
				for i, x := range v.Rhs {
					s.pattern(&out, v.Lhs[i], x)
				}
			}
		}
		return true
	})
	names := map[ast.Expr]string{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch t := n.(type) {
		case *ast.BasicLit:
			if value := literal(t); sqlStart.MatchString(value) {
				out.Strings = append(out.Strings, lexeme{value, s.line(t)})
			}
		case *ast.SelectorExpr:
			if id, ok := t.X.(*ast.Ident); ok {
				if pkg, ok := s.info.Uses[id].(*types.PkgName); ok && strings.HasPrefix(pkg.Imported().Path(), module) {
					path := strings.TrimPrefix(pkg.Imported().Path(), module)
					out.ImportUses[path] = append(out.ImportUses[path], lexeme{t.Sel.Name, s.line(t)})
				}
			}
		case *ast.FuncDecl:
			obj, _ := s.info.Defs[t.Name].(*types.Func)
			name, recv := symbol(obj)
			if name == "" || t.Body == nil {
				break
			}
			fn := &function{Name: name, Receiver: recv, Line: s.line(t), End: s.lineEnd(t)}
			params := obj.Signature().Params()
			for i := 0; i < params.Len(); i++ {
				fn.params = append(fn.params, params.At(i))
			}
			for _, param := range t.Type.Params.List {
				if ptr, ok := param.Type.(*ast.StarExpr); ok && s.packageRef(ptr.X, "net/http") == "Request" {
					fn.HTTP = true
					if len(param.Names) == 1 {
						fn.request = s.object(param.Names[0])
						fn.Endpoints = append(fn.Endpoints, s.endpoints(t, fn.request)...)
					}
				}
			}
			out.Functions = append(out.Functions, fn)
			s.flow.results[name] = obj.Signature().Results()
			s.inspect(fn, t.Body, &out)
		case *ast.TypeSpec:
			names[t.Type] = t.Name.Name
		case *ast.StructType:
			st := shape{Name: names[t], Line: s.line(t)}
			for _, field := range t.Fields.List {
				if field.Tag == nil {
					continue
				}
				key := strings.Split(reflect.StructTag(literal(field.Tag)).Get("json"), ",")[0]
				if key != "" && key != "-" {
					st.Fields = append(st.Fields, key+" "+types.ExprString(field.Type))
				}
			}
			if len(st.Fields) > 0 {
				out.Types = append(out.Types, st)
			}
		}
		return true
	})
	return out
}

func run(paths []string) error {
	sort.Strings(paths)
	s := source{
		files: token.NewFileSet(), units: map[string][]*ast.File{}, packages: map[string]*types.Package{},
		info: types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}},
	}
	var files []*ast.File
	var names []string
	tests := map[string][]*ast.File{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(s.files, path, data, parser.ParseComments)
		if err != nil {
			return err
		}
		if ast.IsGenerated(f) {
			continue
		}
		pkg := module + path[:strings.LastIndex(path, "/")]
		if strings.HasSuffix(path, "_test.go") {
			if strings.HasSuffix(f.Name.Name, "_test") {
				pkg += "_test"
			}
			tests[pkg] = append(tests[pkg], f)
			continue
		}
		s.units[pkg] = append(s.units[pkg], f)
		files = append(files, f)
		names = append(names, path)
	}
	for _, pkg := range sortedPackages(s.units) {
		if _, err := s.Import(pkg); err != nil {
			return err
		}
	}
	s.indexTransactions(files)
	s.flow = newFlow()
	for _, file := range files {
		for _, decl := range file.Decls {
			if block, ok := decl.(*ast.GenDecl); ok {
				for _, spec := range block.Specs {
					s.assignments(file.Name.Name+".init", spec)
				}
			}
		}
	}
	records := make([]record, len(files))
	for i, f := range files {
		records[i] = s.extract(names[i], f)
	}
	s.resolveCallbacks()
	records = append(records, s.testEvidence(tests)...)
	enc := json.NewEncoder(os.Stdout)
	for _, rec := range records {
		if err := enc.Encode(rec); err != nil {
			return err
		}
	}
	return nil
}

func sortedPackages(units map[string][]*ast.File) []string {
	keys := make([]string, 0, len(units))
	for k := range units {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
