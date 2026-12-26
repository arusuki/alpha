package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"strconv"
)

// Match both channel declarations. A wake-up, a fire-and-forget send or
// waiting on a different job must not turn a worker into a synchronous call.
type exchange struct {
	queue, reply types.Object
}

type waitEdge struct {
	Target, Handler string
	Line            int
	Locks           []lexeme
}

type waiter struct {
	caller *function
	key    exchange
	line   int
	locks  []lexeme
}

type handoffs struct {
	received map[types.Object]types.Object
	workers  map[exchange][]waitEdge
	waiters  []waiter
}

// A queue field identifies a distinct queue. For methods promoted through
// embedding, the named receiver identifies the owner of Submit and Next.
func (s *source) queue(call *ast.CallExpr, method string) types.Object {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != method || s.target(sel) == "" {
		return nil
	}
	if field, ok := sel.X.(*ast.SelectorExpr); ok {
		return s.object(field)
	}
	t := s.info.TypeOf(sel.X)
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	if n, ok := t.(*types.Named); ok {
		return n.Obj()
	}
	return nil
}

func (s *source) receivedJob(a *ast.AssignStmt) {
	if a.Tok != token.DEFINE || len(a.Rhs) != 1 {
		return
	}
	job := s.object(a.Lhs[0])
	if job == nil || s.mutable[job] {
		return
	}
	switch r := a.Rhs[0].(type) {
	case *ast.UnaryExpr:
		if r.Op == token.ARROW {
			s.jobs.received[job] = s.object(r.X)
		}
	case *ast.CallExpr:
		if len(a.Lhs) == 2 {
			s.jobs.received[job] = s.queue(r, "Next")
		}
	}
}

func (s *source) waiting(f *function, queue types.Object, job ast.Expr, send ast.Node, next ast.Stmt, locks lockScopes) {
	var value ast.Expr
	switch stmt := next.(type) {
	case *ast.ExprStmt:
		value = stmt.X
	case *ast.ReturnStmt:
		if len(stmt.Results) == 1 {
			value = stmt.Results[0]
		}
	}
	r, ok := value.(*ast.UnaryExpr)
	if !ok || r.Op != token.ARROW {
		return
	}
	reply, ok := r.X.(*ast.SelectorExpr)
	if !ok {
		return
	}
	if addr, ok := job.(*ast.UnaryExpr); ok && addr.Op == token.AND {
		job = addr.X
	}
	id, ok := job.(*ast.Ident)
	if !ok || s.object(id) == nil || s.object(id) != s.object(reply.X) {
		return
	}
	key := exchange{queue, s.object(reply)}
	if key.queue != nil && key.reply != nil {
		s.jobs.waiters = append(s.jobs.waiters, waiter{f, key, s.line(send), locks.at(send.Pos())})
	}
}

func (s *source) completed(channel, value ast.Expr) {
	reply, ok := channel.(*ast.SelectorExpr)
	if !ok {
		return
	}
	job := s.object(reply.X)
	key := exchange{s.jobs.received[job], s.object(reply)}
	if key.queue == nil || key.reply == nil {
		return
	}
	call, ok := value.(*ast.CallExpr)
	if !ok {
		return
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || s.object(sel.X) != job {
		return
	}
	if target := s.target(sel); target != "" {
		pos := s.files.PositionFor(call.Pos(), false)
		s.jobs.workers[key] = append(s.jobs.workers[key], waitEdge{Target: target, Handler: pos.Filename + ":" + strconv.Itoa(pos.Line)})
	}
}

func (s *source) handoff(f *function, stmt, next ast.Stmt, locks lockScopes) {
	switch x := stmt.(type) {
	case *ast.IfStmt:
		if call, ok := x.Cond.(*ast.CallExpr); ok && len(call.Args) == 2 {
			s.waiting(f, s.queue(call, "Submit"), call.Args[1], call, next, locks)
		}
	case *ast.SelectStmt:
		for _, clause := range x.Body.List {
			c := clause.(*ast.CommClause)
			if send, ok := c.Comm.(*ast.SendStmt); ok && len(c.Body) == 0 {
				s.waiting(f, s.object(send.Chan), send.Value, send, next, locks)
			}
		}
	case *ast.SendStmt:
		s.waiting(f, s.object(x.Chan), x.Value, x, next, locks)
	}
	switch n := next.(type) {
	case *ast.IfStmt:
		// Request jobs have a reply channel. A background job of the same
		// type may omit it and only log the result.
		result, ok := stmt.(*ast.AssignStmt)
		if !ok || len(result.Lhs) != 1 || len(result.Rhs) != 1 || n.Init != nil || len(n.Body.List) != 1 {
			return
		}
		cond, ok := n.Cond.(*ast.BinaryExpr)
		if !ok || cond.Op != token.NEQ || s.object(cond.Y) != types.Universe.Lookup("nil") {
			return
		}
		send, ok := n.Body.List[0].(*ast.SendStmt)
		if !ok || s.object(result.Lhs[0]) == nil || s.object(result.Lhs[0]) != s.object(send.Value) {
			return
		}
		field, ok := cond.X.(*ast.SelectorExpr)
		reply, match := send.Chan.(*ast.SelectorExpr)
		if ok && match && s.object(field) == s.object(reply) && s.object(field.X) == s.object(reply.X) {
			s.completed(reply, result.Rhs[0])
		}
	case *ast.SendStmt:
		s.completed(n.Chan, n.Value)
	case *ast.ExprStmt:
		done, ok := n.X.(*ast.CallExpr)
		if !ok || len(done.Args) != 1 || s.object(done.Fun) != types.Universe.Lookup("close") {
			return
		}
		switch w := stmt.(type) {
		case *ast.AssignStmt:
			if len(w.Rhs) == 1 {
				s.completed(done.Args[0], w.Rhs[0])
			}
		case *ast.ExprStmt:
			s.completed(done.Args[0], w.X)
		}
	}
}

func (s *source) resolveHandoffs() {
	for _, w := range s.jobs.waiters {
		for _, handler := range s.jobs.workers[w.key] {
			handler.Line, handler.Locks = w.line, w.locks
			w.caller.Waits = append(w.caller.Waits, handler)
		}
	}
}
