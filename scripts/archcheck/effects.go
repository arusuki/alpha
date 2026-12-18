package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
)

func (s *source) packageRef(x ast.Expr, path string) string {
	sel, ok := x.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	pkg, ok := s.object(sel.X).(*types.PkgName)
	if !ok || pkg.Imported().Path() != path {
		return ""
	}
	return sel.Sel.Name
}

// Specialize synchronous transaction callbacks by their actual SQL type.
// Aliased imports, receiver names and formal parameter names are immaterial.
func (s *source) indexTransactions(files []*ast.File) {
	s.transactions = map[*types.Func]*types.Var{}
	s.transactionParams = map[*types.Var]bool{}
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || len(fn.Type.Params.List) != 1 {
				continue
			}
			cb, ok := fn.Type.Params.List[0].Type.(*ast.FuncType)
			if !ok || len(cb.Params.List) != 1 {
				continue
			}
			ptr, ok := cb.Params.List[0].Type.(*ast.StarExpr)
			if !ok || s.packageRef(ptr.X, "database/sql") != "Tx" {
				continue
			}
			obj, ok := s.info.Defs[fn.Name].(*types.Func)
			if !ok || obj.Signature().Params().Len() != 1 {
				continue
			}
			param := obj.Signature().Params().At(0)
			direct, uses := 0, 0
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.Ident:
					if s.info.Uses[x] == param {
						uses++
					}
				case *ast.CallExpr:
					if s.object(x.Fun) == param {
						direct++
					}
				case *ast.GoStmt:
					if s.object(x.Call.Fun) == param {
						direct--
					}
				case *ast.FuncLit:
					ast.Inspect(x.Body, func(v ast.Node) bool {
						if id, ok := v.(*ast.Ident); ok && s.info.Uses[id] == param {
							uses++
						}
						return true
					})
					return false
				}
				return true
			})
			if direct > 0 && direct == uses {
				s.transactions[obj] = param
				s.transactionParams[param] = true
			}
		}
	}
}

// A request constructor alone is not I/O. Connect its result to the actual
// synchronous send, preserving the argument positions of forwarding wrappers.
type requestEffect struct {
	Method, Path       string
	MethodArg, PathArg int
	Line               int
	Locks              []lexeme
}

func (s *source) httpValue(x ast.Expr) string {
	if value := s.sqlConstant(x); value != "" {
		return value
	}
	if method := s.packageRef(x, "net/http"); strings.HasPrefix(method, "Method") {
		return strings.ToUpper(strings.TrimPrefix(method, "Method"))
	}
	return expr(x)
}

func (s *source) httpEffect(f *function, x *ast.CallExpr, c call) {
	if c.Spawn {
		return
	}
	sel, ok := x.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	effect := requestEffect{Line: c.Line, Locks: c.Locks, MethodArg: -1, PathArg: -1}
	var url, verb ast.Expr
	switch {
	case (sel.Sel.Name == "Do" || sel.Sel.Name == "RoundTrip") && len(x.Args) == 1:
		req := s.requests[s.object(x.Args[0])]
		if req == nil {
			return
		}
		i := 0
		if s.packageRef(req.Fun, "net/http") == "NewRequestWithContext" {
			i = 1
		}
		if len(req.Args) < i+2 {
			return
		}
		verb, url = req.Args[i], req.Args[i+1]
		effect.Method = s.httpValue(verb)
	case sel.Sel.Name == "ServeHTTP" && s.proxies[s.object(sel.X)]:
		effect.Method, effect.Path = "PROXY", "*"
	case len(x.Args) > 0:
		switch s.packageRef(x.Fun, "net/http") {
		case "Get", "Head", "Post":
			effect.Method = strings.ToUpper(sel.Sel.Name)
		case "PostForm":
			effect.Method = "POST"
		default:
			return
		}
		url = x.Args[0]
	default:
		return
	}
	if url != nil {
		effect.Path = s.httpValue(url)
		if add, ok := url.(*ast.BinaryExpr); ok && add.Op == token.ADD && s.sqlConstant(url) == "" {
			url = add.Y
		}
	}
	for i, param := range f.params {
		if verb != nil && s.object(verb) == param {
			effect.MethodArg = i
		}
		if url != nil && s.object(url) == param {
			effect.PathArg = i
		}
	}
	f.Network = append(f.Network, effect)
}

func (s *source) indexHTTP(lhs, rhs ast.Expr) {
	obj := s.object(lhs)
	if obj == nil {
		return
	}
	switch v := rhs.(type) {
	case *ast.CallExpr:
		switch s.packageRef(v.Fun, "net/http") {
		case "NewRequest", "NewRequestWithContext":
			s.requests[obj] = v
		}
		if s.packageRef(v.Fun, "net/http/httputil") == "NewSingleHostReverseProxy" {
			s.proxies[obj] = true
		}
	case *ast.UnaryExpr:
		if v.Op == token.AND {
			s.indexHTTP(lhs, v.X)
		}
	case *ast.CompositeLit:
		if s.packageRef(v.Type, "net/http/httputil") == "ReverseProxy" {
			s.proxies[obj] = true
		}
	}
}
