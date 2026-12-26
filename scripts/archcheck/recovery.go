package main

import (
	"go/ast"
	"go/types"
	"strconv"
)

// Capture only effects visible outside the enclosing function. A local
// result map can safely be discarded by the caller on a failed commit.
type publication struct {
	Target, Loc string
	Transaction int
}

func (s *source) transactionEffects(f *function, body *ast.BlockStmt, line int) {
	outer := s.flow.bodies[f.Name]
	local := func(block *ast.BlockStmt, v *types.Var) bool {
		return block.Pos() <= v.Pos() && v.Pos() < block.End()
	}
	publish := func(x ast.Expr) {
		root, ok := s.pathKey(x).root.(*types.Var)
		if !ok || local(outer, root) || local(body, root) {
			return
		}
		pos := s.files.PositionFor(x.Pos(), false)
		loc := pos.Filename + ":" + strconv.Itoa(pos.Line)
		f.Published = append(f.Published, publication{types.ExprString(x), loc, line})
	}
	write := func(lhs ast.Expr) {
		switch l := ast.Unparen(lhs).(type) {
		case *ast.IndexExpr:
			publish(l.X)
		case *ast.SelectorExpr:
			if _, ptr := s.info.TypeOf(l.X).(*types.Pointer); ptr {
				publish(l)
			}
		case *ast.Ident:
			if v, ok := s.object(l).(*types.Var); ok && v.Pkg() != nil && v.Parent() == v.Pkg().Scope() {
				publish(l)
			}
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.SendStmt:
			publish(x.Chan)
		case *ast.CallExpr:
			if builtin, ok := s.object(x.Fun).(*types.Builtin); ok && len(x.Args) > 0 {
				switch builtin.Name() {
				case "delete", "clear", "close":
					publish(x.Args[0])
				}
			}
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				write(lhs)
			}
		case *ast.IncDecStmt:
			write(x.X)
		}
		return true
	})
}

type resultCall struct {
	Target    string
	Line, End int
}

type uncheckedCalls struct {
	First, Second resultCall
}

// Only form pairs in the same block. Stop at a use of the error,
// including a guard, reassignment or passing it into a writer.
func (s *source) uncheckedResults(f *function, stmts []ast.Stmt) {
	for i, stmt := range stmts {
		call := statementCall(stmt)
		if call == nil {
			continue
		}
		if s.packageRef(call.Fun, "errors") == "Join" {
			calls := eagerCalls(call.Args)
			for j, c := range calls {
				s.recordUnchecked(f, c, nil, calls[j+1:])
			}
			continue
		}
		a, ok := stmt.(*ast.AssignStmt)
		if !ok || s.target(call.Fun) == "" {
			continue
		}
		id, ok := a.Lhs[len(a.Lhs)-1].(*ast.Ident)
		if !ok || id.Name == "_" || !types.Identical(s.info.TypeOf(id), types.Universe.Lookup("error").Type()) {
			continue
		}
		result := s.object(id)
		for _, later := range stmts[i+1:] {
			if next := statementCall(later); next != nil {
				if s.packageRef(next.Fun, "errors") == "Join" {
					s.recordUnchecked(f, call, result, eagerCalls(next.Args))
				} else {
					s.recordUnchecked(f, call, result, []*ast.CallExpr{next})
				}
			}
			if s.usesResult(later, result) {
				break
			}
		}
	}
}

func (s *source) recordUnchecked(f *function, first *ast.CallExpr, result types.Object, later []*ast.CallExpr) {
	work := s.target(first.Fun)
	if work == "" {
		return
	}
	for _, c := range later {
		if result != nil && s.usesResult(c, result) {
			continue
		}
		writer := s.target(c.Fun)
		if writer == "" {
			sel, ok := c.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Exec" && sel.Sel.Name != "ExecContext" {
				continue
			}
		}
		f.Unchecked = append(f.Unchecked, uncheckedCalls{
			resultCall{work, s.line(first), s.lineEnd(first)},
			resultCall{writer, s.line(c), s.lineEnd(c)},
		})
	}
}

func statementCall(stmt ast.Stmt) *ast.CallExpr {
	var values []ast.Expr
	switch v := stmt.(type) {
	case *ast.AssignStmt:
		values = v.Rhs
	case *ast.ReturnStmt:
		values = v.Results
	case *ast.ExprStmt:
		values = []ast.Expr{v.X}
	}
	if len(values) != 1 {
		return nil
	}
	c, _ := ast.Unparen(values[0]).(*ast.CallExpr)
	return c
}

func eagerCalls(args []ast.Expr) []*ast.CallExpr {
	var calls []*ast.CallExpr
	for _, arg := range args {
		if c, ok := ast.Unparen(arg).(*ast.CallExpr); ok {
			calls = append(calls, c)
		}
	}
	return calls
}

func (s *source) usesResult(stmt ast.Node, obj types.Object) bool {
	var checked bool
	ast.Inspect(stmt, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.ReturnStmt, *ast.FuncLit:
			return false
		case *ast.Ident:
			checked = checked || s.info.Uses[v] == obj
		}
		return !checked
	})
	return checked
}
