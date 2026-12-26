package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"strings"
)

func (s *source) packageRef(x ast.Expr, path string) string {
	sel, ok := ast.Unparen(x).(*ast.SelectorExpr)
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
	site
	Exec               string `json:",omitempty"`
	Method, Path       string
	SSH                bool `json:",omitempty"`
	MethodArg, PathArg int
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

func (s *source) networkEffect(f *function, x *ast.CallExpr, c call) {
	if c.Spawn {
		return
	}
	sel, ok := x.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	effect := requestEffect{site: c.site, Locks: c.Locks, MethodArg: -1, PathArg: -1}
	if prog := s.executed(sel, x); prog != "" {
		if prog == "ssh" {
			effect.SSH = true
		} else {
			effect.Exec = prog
		}
		f.Network = append(f.Network, effect)
		return
	}
	verb, url := s.httpRequest(sel, x, &effect)
	if url == nil && effect.Path == "" {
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

func (s *source) httpRequest(sel *ast.SelectorExpr, x *ast.CallExpr, effect *requestEffect) (ast.Expr, ast.Expr) {
	switch {
	case (sel.Sel.Name == "Do" || sel.Sel.Name == "RoundTrip") && len(x.Args) == 1:
		req := s.requests[s.object(x.Args[0])]
		if req == nil {
			return nil, nil
		}
		i := 0
		if s.packageRef(req.Fun, "net/http") == "NewRequestWithContext" {
			i = 1
		}
		if len(req.Args) < i+2 {
			return nil, nil
		}
		effect.Method = s.httpValue(req.Args[i])
		return req.Args[i], req.Args[i+1]
	case sel.Sel.Name == "ServeHTTP" && s.proxies[s.object(sel.X)]:
		effect.Method, effect.Path = "PROXY", "*"
	case len(x.Args) > 0:
		switch s.packageRef(x.Fun, "net/http") {
		case "Get", "Head", "Post":
			effect.Method = strings.ToUpper(sel.Sel.Name)
		case "PostForm":
			effect.Method = "POST"
		default:
			return nil, nil
		}
		return nil, x.Args[0]
	}
	return nil, nil
}

func (s *source) executed(sel *ast.SelectorExpr, x *ast.CallExpr) string {
	if len(x.Args) != 0 {
		return ""
	}
	switch sel.Sel.Name {
	case "Run", "Output", "CombinedOutput", "Start", "Wait":
		return s.command(sel.X)
	}
	return ""
}

func (s *source) command(x ast.Expr) string {
	x = ast.Unparen(x)
	if id, ok := x.(*ast.Ident); ok {
		return s.commands[s.object(id)]
	}
	c, ok := x.(*ast.CallExpr)
	if !ok {
		return ""
	}
	index := 0
	switch s.packageRef(c.Fun, "os/exec") {
	case "CommandContext":
		index = 1
	case "Command":
	default:
		return ""
	}
	if index >= len(c.Args) {
		return ""
	}
	if name := s.sqlConstant(c.Args[index]); name != "" {
		return path.Base(name)
	}
	return "*"
}

func (s *source) bindTransport(lhs ast.Expr, values []ast.Expr, i, count int) {
	if len(values) == count || i == 0 && len(values) == 1 {
		s.indexTransport(lhs, ast.Unparen(values[i]))
	}
}

func (s *source) indexTransport(lhs, rhs ast.Expr) {
	obj := s.object(lhs)
	if obj == nil {
		return
	}
	if _, ok := lhs.(*ast.Ident); ok && !s.mutable[obj] {
		if prog := s.command(rhs); prog != "" {
			s.commands[obj] = prog
		}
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
			s.indexTransport(lhs, v.X)
		}
	case *ast.CompositeLit:
		if s.packageRef(v.Type, "net/http/httputil") == "ReverseProxy" {
			s.proxies[obj] = true
		}
	}
}

// Keep a path parameter traceable when the caller adds a query string.
func (s *source) withoutQuery(original ast.Expr) ast.Expr {
	x := original
	for {
		add, ok := x.(*ast.BinaryExpr)
		if !ok || add.Op != token.ADD {
			return original
		}
		if strings.HasPrefix(s.sqlConstant(add.Y), "?") {
			return add.X
		}
		x = add.X
	}
}

type pathKey struct {
	root types.Object
	expr string
}

func (s *source) pathKey(x ast.Expr) pathKey {
	root := x
	for {
		switch v := root.(type) {
		case *ast.SelectorExpr:
			root = v.X
		case *ast.IndexExpr:
			root = v.X
		default:
			return pathKey{s.object(root), types.ExprString(x)}
		}
	}
}

// Resolve local alternatives such as a node-specific endpoint or a rewritten
// proxy path whose final segment is compared against a finite set of literals.
func (s *source) localPaths(body *ast.BlockStmt) map[pathKey][]string {
	values := map[pathKey][]string{}
	options := map[pathKey][]string{}
	var assignments []*ast.AssignStmt
	ast.Inspect(body, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.BinaryExpr:
			if v.Op == token.NEQ || v.Op == token.EQL {
				if name := s.sqlConstant(v.Y); name != "" && !strings.Contains(name, "/") {
					key := s.pathKey(v.X)
					options[key] = append(options[key], name)
				}
			}
		case *ast.AssignStmt:
			if len(v.Lhs) == len(v.Rhs) {
				assignments = append(assignments, v)
			}
		}
		return true
	})
	for _, a := range assignments {
		for i, x := range a.Rhs {
			key := s.pathKey(a.Lhs[i])
			if path := s.sqlConstant(x); strings.HasPrefix(path, "/api/") {
				values[key] = append(values[key], path)
				continue
			}
			add, ok := x.(*ast.BinaryExpr)
			if !ok || add.Op != token.ADD {
				continue
			}
			prefix := s.sqlConstant(add.X)
			if !strings.HasPrefix(prefix, "/api/") || !strings.HasSuffix(prefix, "/") {
				continue
			}
			for _, name := range options[s.pathKey(add.Y)] {
				values[key] = append(values[key], prefix+name)
			}
		}
	}
	return values
}

type fileWrite struct {
	site
	Text string
}

func (s *source) fileEffect(f *function, x *ast.CallExpr, c call) {
	if c.Spawn {
		return
	}
	op := s.packageRef(x.Fun, "os")
	switch op {
	case "WriteFile", "Create", "Rename", "Link", "Remove", "RemoveAll", "Truncate", "Symlink":
	case "OpenFile":
		if len(x.Args) < 2 || !s.writeFlag(x.Args[1]) {
			return
		}
	default:
		return
	}
	f.FSWrites = append(f.FSWrites, fileWrite{c.site, "os." + op})
}

func (s *source) writeFlag(x ast.Expr) bool {
	if b, ok := ast.Unparen(x).(*ast.BinaryExpr); ok && b.Op == token.OR {
		return s.writeFlag(b.X) || s.writeFlag(b.Y)
	}
	switch s.packageRef(x, "os") {
	case "O_WRONLY", "O_APPEND", "O_TRUNC":
		return true
	}
	return false
}
