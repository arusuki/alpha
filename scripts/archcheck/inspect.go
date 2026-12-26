package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

// A site belongs to a syntax node. In particular, two calls on the same
// physical line need not have the same guard or be under the same lock.
type site struct {
	Line, Column int
	Guards       []routeKey  `json:",omitempty"`
	Cases        []caseGuard `json:",omitempty"`
}

func (s *source) at(n ast.Node) site {
	p := s.files.PositionFor(n.Pos(), false)
	v := s.sites[n]
	v.Line, v.Column = p.Line, p.Column
	return v
}

func (s *source) inspect(f *function, body *ast.BlockStmt, out *record) {
	s.flow.bodies[f.Name] = body
	f.SQL = s.sqlFacts(body, f)
	f.StateValues = s.stateValues(body)
	paths := s.localPaths(body)
	var locks lockScopes
	labels := map[string]int{}
	previous := map[ast.Node]ast.Stmt{}
	ast.PreorderStack(body, nil, func(n ast.Node, stack []ast.Node) bool {
		var parent ast.Node
		if len(stack) > 0 {
			parent = stack[len(stack)-1]
		}
		s.assignments(f.Name, n)
		s.relations(f, n)
		if stmt, ok := n.(ast.Stmt); ok {
			switch parent.(type) {
			case *ast.BlockStmt, *ast.CommClause, *ast.CaseClause:
				s.handoff(f, previous[parent], stmt, locks)
				previous[parent] = stmt
			}
		}
		switch x := n.(type) {
		case *ast.AssignStmt:
			s.receivedJob(x)
			for i, lhs := range x.Lhs {
				s.bindTransport(lhs, x.Rhs, i, len(x.Lhs))
			}
		case *ast.ValueSpec:
			for i, lhs := range x.Names {
				s.bindTransport(lhs, x.Values, i, len(x.Names))
			}
		case *ast.SendStmt:
			s.recordSend(f, x)
		case *ast.FuncLit:
			if key := s.callbackKey(x, parent); key != "" {
				labels[key]++
				s.inspectCallback(f, x, key, labels[key], out)
				return false
			}
		case *ast.BlockStmt:
			s.uncheckedResults(f, x.List)
		case *ast.IfStmt:
			f.Decisions++
			if g, ok := s.tryLock(x, stack); ok {
				locks = append(locks, g)
			}
		case *ast.CallExpr:
			locks = s.lockStatement(locks, x, stack)
			s.recordCall(f, x, stack, locks, paths)
		default:
			s.recordSyntax(f, n, parent)
		}
		return true
	})
	slices.Sort(f.ParamOwners)
	f.ParamOwners = slices.Compact(f.ParamOwners)
}

func (s *source) inspectCallback(f *function, x *ast.FuncLit, key string, num int, out *record) {
	label := f.Name + "#" + key
	if num > 1 {
		label += fmt.Sprintf("[%d]", num)
	}
	s.flow.literals[x] = label
	child := &function{Name: label, Line: s.line(x), End: s.lineEnd(x)}
	for _, field := range x.Type.Params.List {
		for _, id := range field.Names {
			param, _ := s.info.Defs[id].(*types.Var)
			child.params = append(child.params, param)
		}
	}
	if s.spawns[x] {
		f.Calls = append(f.Calls, call{site: s.at(x), Target: label, Spawn: true})
	} else {
		f.Bindings = append(f.Bindings, lexeme{label, child.Line})
	}
	var registered []routeKey
	for i, v := range f.Endpoints {
		if v.handler == x {
			f.Endpoints[i].Target = label
			registered = append(registered, v.routeKey)
		}
	}
	s.indexBranches(child, x.Type, x.Body, registered)
	out.Functions = append(out.Functions, child)
	s.inspect(child, x.Body, out)
}

func (s *source) recordSyntax(f *function, n, parent ast.Node) {
	switch x := n.(type) {
	case *ast.BasicLit:
		if value := literal(x); strings.HasPrefix(value, "/api/") {
			f.Routes = append(f.Routes, lexeme{value, s.line(x)})
		}
	case *ast.CaseClause:
		f.Decisions++
		for _, v := range x.List {
			if value := s.sqlConstant(v); strings.HasPrefix(value, "/") {
				f.Actions = append(f.Actions, lexeme{value, s.line(v)})
			}
		}
	case *ast.ForStmt, *ast.RangeStmt, *ast.CommClause:
		f.Decisions++
	case *ast.BinaryExpr:
		if x.Op == token.LAND || x.Op == token.LOR {
			f.Decisions++
		}
	case *ast.TypeAssertExpr:
		a, ok := parent.(*ast.AssignStmt)
		if x.Type != nil && (!ok || len(a.Lhs) != 2 || len(a.Rhs) != 1) {
			f.Assertions = append(f.Assertions, lexeme{types.ExprString(x.Type), s.line(x)})
		}
	case *ast.ReturnStmt:
		if len(x.Results) == 3 && types.ExprString(x.Results[0]) == "0" && expr(x.Results[1]) == "nil" && expr(x.Results[2]) == "nil" {
			f.Zeros = append(f.Zeros, lexeme{"0,nil,nil", s.line(x)})
		}
	}
}

func (s *source) recordCall(f *function, x *ast.CallExpr, stack []ast.Node, locks lockScopes, paths map[pathKey][]string) {
	_, spawn := stack[len(stack)-1].(*ast.GoStmt)
	c := call{site: s.at(x), Spawn: spawn, Locks: locks.at(x.Pos())}
	if arg := s.timerCallback(x); arg != nil {
		if _, literal := arg.(*ast.FuncLit); !literal {
			c.Spawn = true
			c.Locks = nil
			s.resolveCall(f, &ast.CallExpr{Fun: arg}, c, stack)
		}
		return
	}
	s.networkEffect(f, x, c)
	s.fileEffect(f, x, c)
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
		param, _ := s.object(arg).(*types.Var)
		c.ArgParams = append(c.ArgParams, slices.Index(f.params, param))
	}
	s.resolveCall(f, x, c, stack)
}

func (s *source) resolveCall(f *function, x *ast.CallExpr, c call, stack []ast.Node) {
	if s.dynamicCall(f, x, c, stack) {
		return
	}
	c.Target = s.target(ast.Unparen(x.Fun))
	if c.Target != "" {
		f.Calls = append(f.Calls, c)
	} else if _, ok := x.Fun.(*ast.SelectorExpr); ok {
		f.Unresolved++
	}
}

func (s *source) timerCallback(x *ast.CallExpr) ast.Expr {
	if len(x.Args) == 2 && s.packageRef(x.Fun, "time") == "AfterFunc" {
		return ast.Unparen(x.Args[1])
	}
	return nil
}
