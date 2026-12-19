package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
)

// Track the declaration, not just the regexp's spelling. Consumers often
// import a route from another package and delegate the action switch.
func (s *source) routeBinding(x ast.Expr) string {
	obj := s.object(x)
	if obj == nil || obj.Pkg() == nil {
		return ""
	}
	return obj.Pkg().Path() + "." + obj.Name() + "@" + s.files.PositionFor(obj.Pos(), false).String()
}

type routePattern struct {
	Binding, Text string
	Line          int
}

func (s *source) pattern(r *record, lhs ast.Expr, rhs ast.Expr) {
	c, ok := rhs.(*ast.CallExpr)
	if !ok || len(c.Args) != 1 || expr(c.Fun) != "regexp.MustCompile" {
		return
	}
	if value := s.sqlConstant(c.Args[0]); strings.HasPrefix(value, "^/api/") {
		r.Patterns = append(r.Patterns, routePattern{s.routeBinding(lhs), value, s.line(c)})
	}
}

func (s *source) relations(f *function, n ast.Node) {
	switch x := n.(type) {
	case *ast.CallExpr:
		sel, ok := x.Fun.(*ast.SelectorExpr)
		if !ok {
			return
		}
		switch sel.Sel.Name {
		case "FindStringSubmatch", "FindSubmatch":
			if b := s.routeBinding(sel.X); b != "" {
				f.Matchers = append(f.Matchers, b)
			}
		case "HandleFunc", "Handle":
			if len(x.Args) > 0 {
				method, path, ok := strings.Cut(s.sqlConstant(x.Args[0]), " ")
				if !ok {
					path, method = method, ""
				}
				if strings.HasPrefix(path, "/api/") {
					f.Actions = append(f.Actions, lexeme{path, s.line(x)})
					site := endpoint{routeKey: routeKey{Method: method, Path: path}, Line: s.line(x)}
					if len(x.Args) == 2 {
						site.Target = s.target(x.Args[1])
						site.Registration = true
						f.Endpoints = append(f.Endpoints, site)
					}
				}
			}
		}
	case *ast.BinaryExpr:
		if x.Op == token.EQL || x.Op == token.NEQ {
			for _, v := range []ast.Expr{x.X, x.Y} {
				if value := s.sqlConstant(v); strings.HasPrefix(value, "/") {
					f.Actions = append(f.Actions, lexeme{value, s.line(x)})
				}
			}
		}
	case *ast.CompositeLit:
		var keys []string
		for _, entry := range x.Elts {
			if kv, ok := entry.(*ast.KeyValueExpr); ok {
				if key := s.sqlConstant(kv.Key); key != "" {
					keys = append(keys, key)
				}
			}
		}
		if len(keys) > 1 {
			f.Objects = append(f.Objects, shape{Line: s.line(x), Fields: keys})
		}
	case *ast.SelectorExpr:
		// Match direct field use by both methods and helpers with a typed
		// parameter. A package selector or method call isn't a state field.
		id, ok := x.X.(*ast.Ident)
		if !ok {
			return
		}
		v, ok := s.info.Uses[id].(*types.Var)
		if !ok || !v.Pos().IsValid() {
			return
		}
		field, ok := s.info.Uses[x.Sel].(*types.Var)
		if !ok || !field.IsField() {
			return
		}
		t := v.Type()
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
		}
		typ, ok := t.(*types.Named)
		if !ok || typ.Obj().Pkg() == nil || !strings.HasPrefix(typ.Obj().Pkg().Path(), module) {
			return
		}
		owner := strings.TrimPrefix(strings.TrimPrefix(typ.Obj().Pkg().Path(), module), "internal/") + "." + typ.Obj().Name()
		f.Fields = append(f.Fields, lexeme{owner + "." + field.Name(), s.line(x)})
	}
}
