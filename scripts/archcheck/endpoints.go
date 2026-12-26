package main

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"strings"
)

// A path-only branch may delegate the method switch to another handler.
type routeKey struct{ Path, Method string }

type endpoint struct {
	handler ast.Expr
	routeKey
	Target              string
	Reply, Registration bool
	Line                int
	Fields              []string
}

type requestFields struct {
	*source
	request types.Object
	aliases map[types.Object]string
	found   []endpoint
}

func (r *requestFields) field(x ast.Expr) string {
	if r.request == nil {
		return ""
	}
	if id, ok := ast.Unparen(x).(*ast.Ident); ok {
		return r.aliases[r.object(id)]
	}
	if sel, ok := ast.Unparen(x).(*ast.SelectorExpr); ok {
		if sel.Sel.Name == "Method" && r.object(sel.X) == r.request {
			return "method"
		}
		if u, ok := sel.X.(*ast.SelectorExpr); ok && u.Sel.Name == "URL" &&
			sel.Sel.Name == "Path" && r.object(u.X) == r.request {
			return "path"
		}
	}
	return ""
}

func (r *requestFields) match(e routeKey, key, value ast.Expr) routeKey {
	switch r.field(key) {
	case "path":
		if v := r.sqlConstant(value); strings.HasPrefix(v, "/api/") {
			e.Path = v
		}
	case "method":
		e.Method = r.httpValue(value)
	}
	return e
}

func (r *requestFields) conditions(e routeKey, x ast.Expr, negative bool) []routeKey {
	b, ok := ast.Unparen(x).(*ast.BinaryExpr)
	if !ok {
		return []routeKey{e}
	}
	switch {
	case !negative && b.Op == token.LAND, negative && b.Op == token.LOR:
		var out []routeKey
		for _, left := range r.conditions(e, b.X, negative) {
			out = append(out, r.conditions(left, b.Y, negative)...)
		}
		return out
	case !negative && b.Op == token.LOR, negative && b.Op == token.LAND:
		left, right := r.conditions(e, b.X, negative), r.conditions(e, b.Y, negative)
		if len(left) == 1 && len(right) == 1 && left[0] == right[0] {
			return left
		}
		return append(left, right...)
	case !negative && b.Op == token.EQL, negative && b.Op == token.NEQ:
		e = r.match(r.match(e, b.X, b.Y), b.Y, b.X)
	}
	return []routeKey{e}
}

func (r *requestFields) forwarded(x ast.Expr) bool {
	if c, ok := x.(*ast.CallExpr); ok {
		if sel, ok := c.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "WithContext" || sel.Sel.Name == "Clone") {
			x = sel.X
		}
	}
	return r.object(x) == r.request
}

func (r *requestFields) alias(lhs, rhs []ast.Expr) {
	if len(lhs) != len(rhs) {
		return
	}
	for i, x := range lhs {
		if id, ok := x.(*ast.Ident); ok {
			if obj := r.object(id); obj != nil {
				r.aliases[obj] = r.field(rhs[i])
			}
		}
	}
}

func (s *source) endpoints(body *ast.BlockStmt, request types.Object) []endpoint {
	r := requestFields{source: s, request: request, aliases: map[types.Object]string{}}
	r.visit(body.List, routeKey{})
	return r.found
}

func (r *requestFields) branch(current, next routeKey, at ast.Node, body []ast.Stmt) {
	if next != current && next.Method != "" {
		r.found = append(r.found, endpoint{routeKey: next, Line: r.line(at)})
	}
	r.visit(body, next)
}

func (r *requestFields) visit(list []ast.Stmt, current routeKey) {
	saved := r.aliases
	r.aliases = maps.Clone(saved)
	defer func() { r.aliases = saved }()
	for _, stmt := range list {
		switch v := stmt.(type) {
		case *ast.AssignStmt:
			r.alias(v.Lhs, v.Rhs)
		case *ast.IfStmt:
			if v.Else == nil && r.rejection(v.Body) {
				for _, next := range r.conditions(current, v.Cond, true) {
					r.branch(current, next, v, nil)
				}
				continue
			}
			for _, next := range r.conditions(current, v.Cond, false) {
				r.branch(current, next, v, v.Body.List)
			}
			if v.Else != nil {
				r.visit([]ast.Stmt{v.Else}, current)
			}
		case *ast.BlockStmt:
			r.visit(v.List, current)
		case *ast.SwitchStmt:
			r.cases(v, current)
		case *ast.ReturnStmt:
			r.result(v, current)
		}
	}
}

func (r *requestFields) cases(v *ast.SwitchStmt, current routeKey) {
	for _, item := range v.Body.List {
		c := item.(*ast.CaseClause)
		for _, value := range c.List {
			if v.Tag != nil {
				r.branch(current, r.match(current, v.Tag, value), value, c.Body)
				continue
			}
			for _, next := range r.conditions(current, value, false) {
				r.branch(current, next, value, c.Body)
			}
		}
	}
}

func (r *requestFields) result(v *ast.ReturnStmt, current routeKey) {
	site := endpoint{routeKey: current, Line: r.line(v)}
	switch {
	case len(v.Results) == 1 && current.Path != "":
		c, ok := v.Results[0].(*ast.CallExpr)
		if !ok || !slices.ContainsFunc(c.Args, r.forwarded) {
			return
		}
		site.Target = r.target(c.Fun)
	case len(v.Results) == 3 && r.status(v.Results[0])/100 == 2:
		site.Reply = true
		site.Fields = r.objectKeys(v.Results[1])
	default:
		return
	}
	r.found = append(r.found, site)
}

func (r *requestFields) rejection(body *ast.BlockStmt) bool {
	if len(body.List) != 1 {
		return false
	}
	ret, ok := body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) == 0 {
		return false
	}
	code := r.status(ret.Results[0])
	if call, ok := ret.Results[len(ret.Results)-1].(*ast.CallExpr); ok && len(call.Args) > 0 && code == 0 {
		code = r.status(call.Args[0])
	}
	return code == 404 || code == 405
}

func (s *source) objectKeys(x ast.Expr) []string {
	obj, ok := x.(*ast.CompositeLit)
	if !ok {
		return nil
	}
	var keys []string
	for _, item := range obj.Elts {
		kv, ok := item.(*ast.KeyValueExpr)
		if !ok || s.sqlConstant(kv.Key) == "" {
			return nil
		}
		keys = append(keys, s.sqlConstant(kv.Key))
	}
	return keys
}

func (s *source) status(x ast.Expr) int {
	switch s.packageRef(x, "net/http") {
	case "StatusOK":
		return 200
	case "StatusCreated":
		return 201
	case "StatusAccepted":
		return 202
	case "StatusNoContent":
		return 204
	case "StatusUnauthorized":
		return 401
	case "StatusForbidden":
		return 403
	case "StatusNotFound":
		return 404
	case "StatusMethodNotAllowed":
		return 405
	}
	if v := s.info.Types[x].Value; v != nil && v.Kind() == constant.Int {
		i, _ := constant.Int64Val(v)
		if i >= 100 && i < 600 {
			return int(i)
		}
	}
	return 0
}
