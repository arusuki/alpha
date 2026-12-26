package main

import (
	"go/ast"
	"go/types"
	"slices"
	"strings"
)

type embeddedEdge struct {
	Outer, Inner string
	Line         int
}
type shellEdge struct {
	Owner, Shell string
	Line         int
}
type methodCall struct {
	Owner, Method string
	Line          int
}

func packageName(p *types.Package) string {
	return strings.TrimPrefix(strings.TrimPrefix(p.Path(), module), "internal/")
}

func namedStruct(t types.Type) *types.TypeName {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, ok := t.(*types.Named)
	if !ok {
		return nil
	}
	if _, ok := n.Underlying().(*types.Struct); !ok {
		return nil
	}
	return n.Obj()
}

func typeName(obj *types.TypeName) string {
	if obj == nil || obj.Pkg() == nil {
		return ""
	}
	return packageName(obj.Pkg()) + "." + obj.Name()
}

// Only a private, temporary wrapper with a single owner can transfer methods.
// Index every file before deciding: a use in a sibling file may retain a value.
type ownership struct {
	owner                                  *types.TypeName
	scoped, constructed, foreign, retained bool
	maker                                  *types.TypeName
}

func (s *source) possibleShell(obj *types.TypeName) *ownership {
	if s.owners[obj] == nil {
		s.owners[obj] = &ownership{}
	}
	return s.owners[obj]
}

func (s *source) retained(t types.Type) {
	switch v := types.Unalias(t).(type) {
	case *types.Map:
		s.retained(v.Key())
		s.retained(v.Elem())
	case interface{ Elem() types.Type }:
		s.retained(v.Elem())
	case *types.Named:
		if obj := namedStruct(v); obj != nil {
			s.possibleShell(obj).retained = true
		}
	}
}

func (s *source) shellFields(spec *ast.TypeSpec) {
	st, ok := spec.Type.(*ast.StructType)
	if !ok || spec.Assign.IsValid() {
		return
	}
	obj, ok := s.info.Defs[spec.Name].(*types.TypeName)
	if !ok || obj.Exported() {
		return
	}
	sh := s.possibleShell(obj)
	for _, field := range st.Fields.List {
		if s.packageRef(field.Type, "net/http") == "ResponseWriter" || s.packageRef(field.Type, "context") == "Context" {
			sh.scoped = true
		}
		if ptr, ok := field.Type.(*ast.StarExpr); ok && s.packageRef(ptr.X, "net/http") == "Request" {
			sh.scoped = true
		}
		ptr, ok := types.Unalias(s.info.TypeOf(field.Type)).(*types.Pointer)
		if !ok || len(field.Names) == 0 {
			continue
		}
		owner := namedStruct(ptr)
		if owner == nil || owner.Pkg() != obj.Pkg() || owner == obj {
			continue
		}
		if sh.owner != nil && sh.owner != owner {
			sh.retained = true
		}
		sh.owner = owner
	}
}

func (s *source) indexDeclarations(files []*ast.File) {
	s.values = map[types.Object][]ast.Expr{}
	s.embeddedSQL = map[types.Object]string{}
	s.owners = map[*types.TypeName]*ownership{}
	s.registrations = map[types.Object][]routeKey{}
	for _, obj := range s.info.Defs {
		if v, ok := obj.(*types.Var); ok && v.Pkg() != nil && (v.IsField() || v.Parent() == v.Pkg().Scope()) {
			s.retained(v.Type())
		}
	}
	for _, file := range files {
		for _, decl := range file.Decls {
			var recv *types.TypeName
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil {
				recv = namedStruct(s.info.TypeOf(fn.Recv.List[0].Type))
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				s.indexBindings(n)
				switch v := n.(type) {
				case *ast.TypeSpec:
					s.shellFields(v)
				case *ast.FuncType:
					if v.Results != nil {
						for _, field := range v.Results.List {
							s.retained(s.info.TypeOf(field.Type))
						}
					}
				case *ast.ReturnStmt:
					for _, result := range v.Results {
						s.retained(s.info.TypeOf(result))
					}
				case *ast.CompositeLit:
					typ := s.info.TypeOf(v)
					if obj := namedStruct(typ); obj != nil {
						sh := s.possibleShell(obj)
						if sh.constructed && sh.maker != recv {
							sh.foreign = true
						}
						sh.maker = recv
						sh.constructed = true
					} else {
						s.retained(typ)
					}
				case *ast.CallExpr:
					if route := s.registration(v); len(v.Args) == 2 && route.Path != "" {
						if fn, ok := s.object(v.Args[1]).(*types.Func); ok {
							s.registrations[fn] = append(s.registrations[fn], route)
						}
					}
				}
				return true
			})
		}
	}
}

// Keyed fields, literal ranges and ordinary call arguments supply finite
// value candidates. A use site must still check provenance and scope.
func (s *source) indexBindings(n ast.Node) {
	bind := func(key types.Object, value ast.Expr) {
		if key != nil {
			s.values[key] = append(s.values[key], value)
		}
	}
	switch x := n.(type) {
	case *ast.GenDecl:
		s.embeddedSchemas(x)
	case *ast.ValueSpec:
		if len(x.Values) == len(x.Names) {
			for i, id := range x.Names {
				bind(s.info.Defs[id], x.Values[i])
			}
		}
	case *ast.KeyValueExpr:
		if id, ok := x.Key.(*ast.Ident); ok {
			bind(s.info.Uses[id], x.Value)
		}
	case *ast.AssignStmt:
		if len(x.Lhs) == len(x.Rhs) {
			for i, lhs := range x.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					bind(s.info.ObjectOf(id), x.Rhs[i])
				}
			}
		}
	case *ast.RangeStmt:
		seq, ok := x.X.(*ast.CompositeLit)
		if id, isID := x.Value.(*ast.Ident); ok && isID {
			for _, item := range seq.Elts {
				bind(s.info.ObjectOf(id), item)
			}
		}
	case *ast.CallExpr:
		sig, ok := s.info.TypeOf(x.Fun).(*types.Signature)
		if ok && sig.Params().Len() == len(x.Args) {
			for i, arg := range x.Args {
				bind(sig.Params().At(i), arg)
			}
		}
	}
}

func (s *source) shellOwner(obj *types.TypeName) *types.TypeName {
	sh := s.owners[obj]
	if sh == nil || sh.retained || !sh.constructed || (sh.foreign || sh.maker != sh.owner) && !sh.scoped {
		return nil
	}
	return sh.owner
}

func (s *source) typeRelations(out *record, spec *ast.TypeSpec) {
	if spec.Assign.IsValid() {
		return
	}
	st, ok := spec.Type.(*ast.StructType)
	outer, defined := s.info.Defs[spec.Name].(*types.TypeName)
	if !ok || !defined || outer.Parent() != outer.Pkg().Scope() {
		return
	}
	if owner := s.shellOwner(outer); owner != nil {
		out.ShellOf = append(out.ShellOf, shellEdge{typeName(owner), typeName(outer), s.line(spec)})
	}
	for _, field := range st.Fields.List {
		if len(field.Names) > 0 {
			continue
		}
		inner := namedStruct(s.info.TypeOf(field.Type))
		if inner != nil && !inner.Exported() && inner.Pkg() == outer.Pkg() {
			out.Embedded = append(out.Embedded, embeddedEdge{typeName(outer), typeName(inner), s.line(field)})
		}
	}
}

func (s *source) parameterOwner(f *function, x ast.Expr) string {
	owner := namedStruct(s.info.TypeOf(x))
	if owner == nil || owner.Pkg() == nil || !strings.HasPrefix(f.Name, packageName(owner.Pkg())+".") {
		return ""
	}
	if field, ok := ast.Unparen(x).(*ast.SelectorExpr); ok {
		shell := namedStruct(s.info.TypeOf(field.X))
		if s.shellOwner(shell) != owner {
			return ""
		}
		x = field.X
	}
	v, ok := s.object(x).(*types.Var)
	if !ok || v == nil || (!slices.Contains(f.params, v) && v != f.receiver) {
		return ""
	}
	if v == f.receiver && typeName(owner) == f.Receiver {
		return ""
	}
	return typeName(owner)
}

func (s *source) parameterMethod(f *function, x *ast.SelectorExpr) {
	sel := s.info.Selections[x]
	if sel == nil || sel.Kind() != types.MethodVal || sel.Obj().Exported() {
		return
	}
	owner := s.parameterOwner(f, x.X)
	if owner != "" {
		f.MethodCalls = append(f.MethodCalls, methodCall{owner, sel.Obj().Name(), s.line(x)})
	}
}
