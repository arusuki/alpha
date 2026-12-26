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
	mutable           map[types.Object]bool
	changedFields     map[types.Object]bool
	jobs              handoffs
	transactions      map[*types.Func]*types.Var
	transactionParams map[*types.Var]bool
	commands          map[types.Object]string
	sites             map[ast.Node]site
	owners            map[*types.TypeName]*ownership
	registrations     map[types.Object][]routeKey
	requests          map[types.Object]*ast.CallExpr
	proxies           map[types.Object]bool
	files             *token.FileSet
	units             map[string][]*ast.File
	packages          map[string]*types.Package
	info              types.Info
	flow              callbackFlow
	spawns            map[*ast.FuncLit]bool
	values            map[types.Object][]ast.Expr
	embeddedSQL       map[types.Object]string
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
	Embedded     []embeddedEdge `json:",omitempty"`
	ShellOf      []shellEdge    `json:",omitempty"`
	Quality      []metric
	File         string
	TestRefs     []lexeme       `json:",omitempty"`
	TestRequests []testRequest  `json:",omitempty"`
	External     []externalHint `json:",omitempty"`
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
	ParamOwners                         []string     `json:",omitempty"`
	MethodCalls                         []methodCall `json:",omitempty"`
	FSWrites                            []fileWrite  `json:",omitempty"`
	EmbeddedFiles                       []lexeme     `json:",omitempty"`
	Migration                           bool
	AsyncSends                          []asyncSend `json:",omitempty"`
	receiver                            *types.Var
	Published                           []publication    `json:",omitempty"`
	Unchecked                           []uncheckedCalls `json:",omitempty"`
	Waits                               []waitEdge       `json:",omitempty"`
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
	site
	Paths     map[int][]string `json:",omitempty"`
	ArgParams []int
	Target    string
	Spawn     bool
	Args      []string
	Locks     []lexeme
}

func symbol(fn *types.Func) (string, string) {
	if fn == nil || fn.Pkg() == nil || !strings.HasPrefix(fn.Pkg().Path(), module) {
		return "", ""
	}
	pkg := packageName(fn.Pkg())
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

func (s *source) lineEnd(n ast.Node) int { return s.files.PositionFor(n.End(), false).Line }

func (s *source) extract(path string, file *ast.File) record {
	out := record{File: path, Quality: quality(file, s.files, &s.info), ImportUses: map[string][]lexeme{}}
	out.External = s.externalHints(file)
	for _, imp := range file.Imports {
		p := literal(imp.Path)
		if strings.HasPrefix(p, module) {
			out.Imports = append(out.Imports, lexeme{strings.TrimPrefix(p, module), s.line(imp)})
		}
	}
	// Index before SQL, state and call extraction so the three agree about the owner.
	s.mutable = map[types.Object]bool{}
	s.changedFields = map[types.Object]bool{}
	s.spawns = map[*ast.FuncLit]bool{}
	s.commands = map[types.Object]string{}
	s.requests = map[types.Object]*ast.CallExpr{}
	s.proxies = map[types.Object]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if stmt, ok := n.(*ast.GoStmt); ok {
			if lit, ok := ast.Unparen(stmt.Call.Fun).(*ast.FuncLit); ok {
				s.spawns[lit] = true
			}
		}
		switch v := n.(type) {
		case *ast.CallExpr:
			if lit, ok := s.timerCallback(v).(*ast.FuncLit); ok {
				s.spawns[lit] = true
			}
		case *ast.UnaryExpr:
			if v.Op == token.AND {
				obj := s.object(v.X)
				s.mutable[obj] = true
				if slot, ok := obj.(*types.Var); ok && callbackType(slot.Type()) {
					s.flow.escaped[slot] = true
				}
			}
		case *ast.RangeStmt:
			if v.Tok == token.ASSIGN {
				s.mutable[s.object(v.Key)] = true
				s.mutable[s.object(v.Value)] = true
			}
		case *ast.ValueSpec:
			if len(v.Names) == len(v.Values) {
				for i, x := range v.Values {
					s.pattern(&out, v.Names[i], x)
				}
			}
		case *ast.AssignStmt:
			for _, lhs := range v.Lhs {
				if field, ok := lhs.(*ast.SelectorExpr); ok {
					s.changedFields[s.object(field.X)] = true
				}
				if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && s.info.Uses[id] != nil {
					s.mutable[s.info.Uses[id]] = true
				}
			}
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
			fn := &function{Name: name, Receiver: recv, receiver: obj.Signature().Recv(), Line: s.line(t), End: s.lineEnd(t)}
			params := obj.Signature().Params()
			for i := 0; i < params.Len(); i++ {
				fn.params = append(fn.params, params.At(i))
			}
			s.indexBranches(fn, t.Type, t.Body, s.registrations[obj])
			out.Functions = append(out.Functions, fn)
			s.flow.results[name] = obj.Signature().Results()
			s.inspect(fn, t.Body, &out)
		case *ast.TypeSpec:
			names[t.Type] = t.Name.Name
			s.typeRelations(&out, t)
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
	records, err := scan(paths)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	for _, rec := range records {
		if err := enc.Encode(rec); err != nil {
			return err
		}
	}
	return nil
}

func scan(paths []string) ([]record, error) {
	sort.Strings(paths)
	s := source{
		files: token.NewFileSet(), units: map[string][]*ast.File{}, packages: map[string]*types.Package{},
		sites: map[ast.Node]site{},
		info:  types.Info{Selections: map[*ast.SelectorExpr]*types.Selection{}, Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}},
	}
	var files []*ast.File
	var names []string
	tests := map[string][]*ast.File{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		f, err := parser.ParseFile(s.files, path, data, parser.ParseComments)
		if err != nil {
			return nil, err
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
			return nil, err
		}
	}
	s.indexTransactions(files)
	s.indexDeclarations(files)
	s.flow = newFlow()
	s.jobs.received = map[types.Object]types.Object{}
	s.jobs.workers = map[exchange][]waitEdge{}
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
	s.resolveHandoffs()
	s.resolveCallbacks()
	records = append(records, s.testEvidence(tests)...)
	return records, nil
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
