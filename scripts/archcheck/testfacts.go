package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
)

func (s *source) productionUses() map[token.Pos]bool {
	used := map[token.Pos]bool{}
	for _, obj := range s.info.Uses {
		if fn, ok := obj.(*types.Func); ok {
			used[fn.Pos()] = true
		}
	}
	// A method implementing an interface need not have any direct callers.
	interfaces := map[string][]*types.Interface{}
	var methods []*types.Func
	for _, obj := range s.info.Defs {
		fn, ok := obj.(*types.Func)
		if !ok || !fn.Exported() || fn.Signature().Recv() == nil {
			continue
		}
		if i, ok := fn.Signature().Recv().Type().Underlying().(*types.Interface); ok {
			interfaces[fn.Name()] = append(interfaces[fn.Name()], i)
		} else if !used[fn.Pos()] {
			methods = append(methods, fn)
		}
	}
	for _, fn := range methods {
		for _, i := range interfaces[fn.Name()] {
			recv := fn.Signature().Recv().Type()
			if types.Implements(recv, i) || types.Implements(types.NewPointer(recv), i) {
				used[fn.Pos()] = true
				break
			}
		}
	}
	return used
}

// Type-check tests separately. Their callbacks, imports and SQL must never
// change the production graph. The shared file set preserves declaration identity.
func (s *source) testEvidence(tests map[string][]*ast.File) []record {
	if len(tests) == 0 {
		return nil
	}
	used := s.productionUses()
	var out []record
	cfg := types.Config{Importer: s, Error: func(error) {}}
	for _, pkg := range sortedPackages(tests) {
		t := source{files: s.files, info: types.Info{
			Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{},
		}}
		units := append([]*ast.File(nil), s.units[pkg]...)
		_, _ = cfg.Check(pkg, s.files, append(units, tests[pkg]...), &t.info)
		for _, file := range tests[pkg] {
			r := record{File: s.files.PositionFor(file.Pos(), false).Filename}
			ast.PreorderStack(file, nil, func(n ast.Node, parents []ast.Node) bool {
				switch x := n.(type) {
				case *ast.Ident:
					fn, ok := t.info.Uses[x].(*types.Func)
					if !ok || !fn.Exported() || used[fn.Pos()] {
						break
					}
					if name, _ := symbol(fn); name != "" {
						r.TestRefs = append(r.TestRefs, lexeme{name, t.line(x)})
					}
				case *ast.CallExpr:
					t.testRequest(&r, x, parents)
				}
				return true
			})
			out = append(out, r)
		}
	}
	return out
}

type testRequest struct {
	Method, Path string
	Status, Line int
}

func (s *source) testPath(x ast.Expr) string {
	if path := s.sqlConstant(x); path != "" {
		return path
	}
	if add, ok := ast.Unparen(x).(*ast.BinaryExpr); ok && add.Op == token.ADD {
		return s.testPath(add.X) + s.testPath(add.Y)
	}
	return "{}"
}

// Recognize both expect(status, method, path, ...) and
// assertStatus(t, request(t, method, path, ...), status) without helper names.
func (s *source) testRequest(r *record, call *ast.CallExpr, parents []ast.Node) {
	for i := 0; i+1 < len(call.Args); i++ {
		method := s.httpValue(call.Args[i])
		switch method {
		case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
		default:
			continue
		}
		path := strings.SplitN(s.testPath(call.Args[i+1]), "?", 2)[0]
		start := strings.LastIndex(path, "/api/")
		if start < 0 || strings.Contains(path[start:], "{}") {
			continue
		}
		status := 0
		if i > 0 {
			status = s.status(call.Args[i-1])
		}
		if outer, ok := parents[len(parents)-1].(*ast.CallExpr); ok && status == 0 {
			for _, arg := range outer.Args {
				if status = s.status(arg); status != 0 {
					break
				}
			}
		}
		if status != 0 {
			r.TestRequests = append(r.TestRequests, testRequest{method, path[start:], status, s.line(call)})
		}
	}
}
