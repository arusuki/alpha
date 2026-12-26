package main

import (
	"go/ast"
	"go/token"
	"go/types"
)

type guard struct {
	lock       lexeme
	key        pathKey
	start, end token.Pos
}

type lockScopes []guard

func (locks lockScopes) at(pos token.Pos) []lexeme {
	var held []lexeme
	for _, g := range locks {
		if g.start <= pos && pos < g.end {
			held = append(held, g.lock)
		}
	}
	return held
}

func blockEnd(stack []ast.Node) token.Pos {
	for i := len(stack) - 1; i >= 0; i-- {
		switch b := stack[i].(type) {
		case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
			return b.End()
		}
	}
	return token.NoPos
}

// A failed TryLock never protects the failure branch. Only extend the
// successful path past the if when failure exits the function.
func (s *source) tryLock(stmt *ast.IfStmt, stack []ast.Node) (guard, bool) {
	cond := ast.Unparen(stmt.Cond)
	start, end := stmt.Body.Pos(), stmt.Body.End()
	if neg, ok := cond.(*ast.UnaryExpr); ok && neg.Op == token.NOT {
		cond = ast.Unparen(neg.X)
		if stmt.Else != nil {
			start, end = stmt.Else.Pos(), stmt.Else.End()
		} else {
			if !endsInReturn(stmt.Body) {
				return guard{}, false
			}
			start, end = stmt.End(), blockEnd(stack)
		}
	}
	call, ok := cond.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return guard{}, false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "TryLock" && sel.Sel.Name != "TryRLock" {
		return guard{}, false
	}
	return guard{lexeme{expr(sel.X), s.line(call)}, s.pathKey(sel.X), start, end}, true
}

func endsInReturn(block *ast.BlockStmt) bool {
	if len(block.List) == 0 {
		return false
	}
	_, ok := block.List[len(block.List)-1].(*ast.ReturnStmt)
	return ok
}

// An explicit unlock on a returning branch doesn't affect the other path.
// A deferred unlock on a continuing branch still protects code after the if.
func (s *source) unlock(locks lockScopes, key pathKey, pos token.Pos, stack []ast.Node, deferred bool) lockScopes {
	for i := len(locks) - 1; i >= 0; i-- {
		g := locks[i]
		if g.key != key || pos < g.start || pos >= g.end {
			continue
		}
		if !deferred {
			locks[i].end = pos
		}
		if len(stack) < 3 {
			break
		}
		block, ok := stack[len(stack)-2].(*ast.BlockStmt)
		branch, conditional := stack[len(stack)-3].(*ast.IfStmt)
		if !ok || !conditional {
			break
		}
		if deferred && g.end == block.End() && !endsInReturn(block) {
			g.start, g.end = branch.End(), blockEnd(stack[:len(stack)-3])
			return append(locks, g)
		}
		if !deferred && block.End() < g.end && endsInReturn(block) {
			g.start = block.End()
			return append(locks, g)
		}
		break
	}
	return locks
}

func (s *source) lockStatement(locks lockScopes, x *ast.CallExpr, stack []ast.Node) lockScopes {
	sel, ok := x.Fun.(*ast.SelectorExpr)
	if !ok || len(x.Args) != 0 {
		return locks
	}
	_, direct := stack[len(stack)-1].(*ast.ExprStmt)
	_, deferred := stack[len(stack)-1].(*ast.DeferStmt)
	switch sel.Sel.Name {
	case "Lock", "RLock":
		if direct {
			return append(locks, guard{lexeme{expr(sel.X), s.line(x)}, s.pathKey(sel.X), x.End(), blockEnd(stack)})
		}
	case "Unlock", "RUnlock":
		if direct || deferred {
			return s.unlock(locks, s.pathKey(sel.X), x.Pos(), stack, deferred)
		}
	}
	return locks
}

// Only immutable local function variables can carry a nil check into the
// guarded expression. Field values and aliased storage may change underneath it.
func (s *source) guardedCallback(x *ast.CallExpr, stack []ast.Node) bool {
	id, ok := ast.Unparen(x.Fun).(*ast.Ident)
	if !ok {
		return false
	}
	v, ok := s.object(id).(*types.Var)
	if !ok || v.Pkg() == nil || v.Parent() == v.Pkg().Scope() {
		return false
	}
	for i := len(stack) - 1; i >= 0; i-- {
		var cond ast.Expr
		switch n := stack[i].(type) {
		case *ast.IfStmt:
			if x.Pos() < n.Body.Pos() || x.Pos() >= n.Body.End() {
				continue
			}
			cond = n.Cond
		case *ast.BinaryExpr:
			if n.Op != token.LAND || x.Pos() < n.Y.Pos() {
				continue
			}
			cond = n.X
		case *ast.FuncLit:
			return false
		default:
			continue
		}
		test, ok := ast.Unparen(cond).(*ast.BinaryExpr)
		if !ok || test.Op != token.NEQ {
			continue
		}
		a, b := s.object(test.X), s.object(test.Y)
		nilObj := types.Universe.Lookup("nil")
		if a == v && b == nilObj || a == nilObj && b == v {
			return !s.mutable[v]
		}
	}
	return false
}
