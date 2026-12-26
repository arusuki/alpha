package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
)

type externalHint struct {
	Text     string
	Line     int
	Function string `json:",omitempty"`
}

func (s *source) externalHints(file *ast.File) []externalHint {
	var hints []externalHint
	for _, group := range file.Comments {
		for _, c := range group.List {
			hint := strings.Fields(strings.TrimPrefix(c.Text, "//"))
			if len(hint) == 0 || hint[0] != "archcheck:external" {
				continue
			}
			h := externalHint{Text: strings.Join(hint[1:], " "), Line: s.line(c)}
			for _, d := range file.Decls {
				if fn, ok := d.(*ast.FuncDecl); ok && (fn.Doc == group || fn.Pos() < c.Pos() && c.Pos() < fn.End()) {
					obj, _ := s.info.Defs[fn.Name].(*types.Func)
					h.Function, _ = symbol(obj)
					break
				}
			}
			hints = append(hints, h)
		}
	}
	return hints
}

func (s *source) predicate(t *ast.FuncType) bool {
	if t.Results == nil || t.Results.NumFields() != 1 {
		return false
	}
	for _, arg := range t.Params.List {
		if s.packageRef(arg.Type, "net/http") == "ResponseWriter" {
			return false
		}
	}
	obj := s.object(t.Results.List[0].Type)
	return obj == types.Universe.Lookup("bool") || obj == types.Universe.Lookup("string") || obj == types.Universe.Lookup("error")
}

func (s *source) indexBranches(f *function, t *ast.FuncType, body *ast.BlockStmt, registered []routeKey) {
	for _, arg := range t.Params.List {
		ptr, ok := arg.Type.(*ast.StarExpr)
		if !ok || s.packageRef(ptr.X, "net/http") != "Request" {
			continue
		}
		f.HTTP = true
		if len(arg.Names) != 1 {
			continue
		}
		f.request = s.object(arg.Names[0])
		endpoints := s.endpoints(body, f.request)
		for _, e := range endpoints {
			if !s.predicate(t) || e.Target != "" {
				f.Endpoints = append(f.Endpoints, e)
			}
		}
	}
	if f.receiver != nil {
		s.indexCases(f.receiver, body)
	}
	if f.request == nil && len(registered) == 0 {
		return
	}
	r := requestFields{source: s, request: f.request, aliases: map[types.Object]string{}}
	if len(registered) == 0 {
		registered = []routeKey{{}}
	}
	r.guardBlock(body.List, registered)
}

var httpMethods = []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE"}

func anyRoute(keys []routeKey) bool {
	return slices.Contains(keys, routeKey{})
}

func unionRoutes(a, b []routeKey) []routeKey {
	if anyRoute(a) || anyRoute(b) {
		return []routeKey{{}}
	}
	out := slices.Clone(a)
	for _, key := range b {
		if !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	return out
}

func (r *requestFields) narrow(keys []routeKey, field string, value ast.Expr, positive bool) []routeKey {
	var out []routeKey
	switch field {
	case "method":
		method := r.httpValue(value)
		if !slices.Contains(httpMethods, method) {
			return keys
		}
		for _, key := range keys {
			for _, m := range httpMethods {
				if (key.Method == "" || key.Method == m) && (m == method) == positive {
					out = append(out, routeKey{Path: key.Path, Method: m})
				}
			}
		}
	case "path":
		path := r.sqlConstant(value)
		if !strings.HasPrefix(path, "/api/") {
			return keys
		}
		for _, key := range keys {
			if positive && (key.Path == "" || key.Path == path) {
				key.Path = path
				out = append(out, key)
			}
			if !positive && key.Path != path {
				out = append(out, key)
			}
		}
	default:
		return keys
	}
	return out
}

// Alternatives are disjunctive. Unknown expressions never imply a specific
// method. Returning branches constrain the remainder of their block.
func (r *requestFields) filter(keys []routeKey, x ast.Expr, positive bool) []routeKey {
	switch b := ast.Unparen(x).(type) {
	case *ast.UnaryExpr:
		if b.Op == token.NOT {
			return r.filter(keys, b.X, !positive)
		}
	case *ast.BinaryExpr:
		switch b.Op {
		case token.LAND, token.LOR:
			left := r.filter(keys, b.X, positive)
			if (b.Op == token.LAND) == positive {
				return r.filter(left, b.Y, positive)
			}
			return unionRoutes(left, r.filter(keys, b.Y, positive))
		case token.EQL, token.NEQ:
			left, right := b.X, b.Y
			if r.field(left) == "" {
				left, right = right, left
			}
			return r.narrow(keys, r.field(left), right, (b.Op == token.EQL) == positive)
		}
	}
	return keys
}

func (r *requestFields) mark(n ast.Node, keys []routeKey) {
	if n == nil {
		return
	}
	ast.PreorderStack(n, nil, func(node ast.Node, parents []ast.Node) bool {
		switch x := node.(type) {
		case *ast.BinaryExpr:
			if x.Op == token.LAND || x.Op == token.LOR {
				r.mark(x.X, keys)
				r.mark(x.Y, r.filter(keys, x.X, x.Op == token.LAND))
				return false
			}
		case *ast.BlockStmt:
			r.guardBlock(x.List, keys)
			return false
		case *ast.CommClause:
			r.mark(x.Comm, keys)
			r.guardBlock(x.Body, keys)
			return false
		case *ast.CaseClause:
			r.guardBlock(x.Body, keys)
			return false
		case *ast.CallExpr, *ast.SendStmt, *ast.FuncLit:
			v := r.sites[node]
			v.Guards = keys
			if anyRoute(keys) {
				v.Guards = nil
			}
			if len(keys) == 0 {
				v.Guards = []routeKey{{Method: "!"}}
			}
			r.sites[node] = v
			if lit, ok := node.(*ast.FuncLit); ok && len(parents) > 0 {
				return r.callbackKey(lit, parents[len(parents)-1]) == ""
			}
		}
		return true
	})
}

func (r requestFields) guardBlock(list []ast.Stmt, keys []routeKey) []routeKey {
	r.aliases = maps.Clone(r.aliases)
	for _, stmt := range list {
		switch x := stmt.(type) {
		case *ast.IfStmt:
			keys = r.guardIf(x, keys)
		case *ast.SwitchStmt:
			keys = r.guardSwitch(x, keys)
		case *ast.BlockStmt:
			keys = r.guardBlock(x.List, keys)
		case *ast.ReturnStmt:
			r.mark(x, keys)
			return nil
		case *ast.AssignStmt:
			r.mark(x, keys)
			r.alias(x.Lhs, x.Rhs)
		case *ast.DeclStmt:
			r.mark(x, keys)
			r.aliasDeclaration(x)
		default:
			r.mark(stmt, keys)
		}
	}
	return keys
}

func (r *requestFields) aliasDeclaration(x *ast.DeclStmt) {
	decl, ok := x.Decl.(*ast.GenDecl)
	if !ok {
		return
	}
	for _, spec := range decl.Specs {
		v, ok := spec.(*ast.ValueSpec)
		if !ok || len(v.Values) != len(v.Names) {
			continue
		}
		for i, id := range v.Names {
			r.aliases[r.object(id)] = r.field(v.Values[i])
		}
	}
}

func (r requestFields) initGuard(init ast.Stmt, keys []routeKey) requestFields {
	if init != nil {
		r.mark(init, keys)
		if a, ok := init.(*ast.AssignStmt); ok {
			r.aliases = maps.Clone(r.aliases)
			r.alias(a.Lhs, a.Rhs)
		}
	}
	return r
}

func (r requestFields) guardIf(x *ast.IfStmt, keys []routeKey) []routeKey {
	r = r.initGuard(x.Init, keys)
	r.mark(x.Cond, keys)
	yes := r.guardBlock(x.Body.List, r.filter(keys, x.Cond, true))
	no := r.filter(keys, x.Cond, false)
	if x.Else != nil {
		no = r.guardBlock([]ast.Stmt{x.Else}, no)
	}
	return unionRoutes(yes, no)
}

func (r requestFields) guardSwitch(x *ast.SwitchStmt, keys []routeKey) []routeKey {
	r = r.initGuard(x.Init, keys)
	r.mark(x.Tag, keys)
	rest := keys
	var fallback *ast.CaseClause
	var out []routeKey
	for _, item := range x.Body.List {
		branch := item.(*ast.CaseClause)
		if branch.List == nil {
			fallback = branch
			continue
		}
		var matched []routeKey
		for _, value := range branch.List {
			r.mark(value, rest)
			if x.Tag != nil {
				matched = unionRoutes(matched, r.narrow(rest, r.field(x.Tag), value, true))
				rest = r.narrow(rest, r.field(x.Tag), value, false)
			} else {
				matched = unionRoutes(matched, r.filter(rest, value, true))
				rest = r.filter(rest, value, false)
			}
		}
		out = unionRoutes(out, r.guardBlock(branch.Body, matched))
	}
	if fallback != nil {
		rest = r.guardBlock(fallback.Body, rest)
	}
	return unionRoutes(out, rest)
}
