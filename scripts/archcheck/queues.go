package main

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
)

type (
	caseGuard struct{ Field, Value string }
	asyncSend struct {
		caseGuard
		Queue string
		Line  int
	}
)

type pendingSend struct {
	caller *function
	queue  types.Object
	stmt   *ast.SendStmt
	job    *ast.CompositeLit
}

func (s *source) fieldName(sel *ast.SelectorExpr) string {
	owner := namedStruct(s.info.TypeOf(sel.X))
	if owner == nil {
		return ""
	}
	return typeName(owner) + "." + sel.Sel.Name
}

func (s *source) queueName(send ast.Node, queue types.Object) string {
	if stmt, ok := send.(*ast.SendStmt); ok {
		if field, ok := ast.Unparen(stmt.Chan).(*ast.SelectorExpr); ok {
			return s.fieldName(field)
		}
	}
	if call, ok := send.(*ast.CallExpr); ok {
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			if field, ok := sel.X.(*ast.SelectorExpr); ok {
				return s.fieldName(field)
			}
		}
	}
	if queue.Pkg() == nil {
		return ""
	}
	return packageName(queue.Pkg()) + "." + queue.Name()
}

func (s *source) caseValue(x ast.Expr) (string, bool) {
	value := s.info.Types[x].Value
	if value == nil {
		return "", false
	}
	switch value.Kind() {
	case constant.Int, constant.Bool:
		return value.ExactString(), true
	case constant.String:
		return constant.StringVal(value), true
	}
	return "", false
}

func (s *source) indexCases(recv *types.Var, body *ast.BlockStmt) {
	ast.Inspect(body, func(n ast.Node) bool {
		sw, ok := n.(*ast.SwitchStmt)
		if !ok {
			return true
		}
		field, ok := ast.Unparen(sw.Tag).(*ast.SelectorExpr)
		if !ok || s.object(field.X) != recv {
			return true
		}
		name := s.fieldName(field)
		if name == "" {
			return true
		}
		for _, item := range sw.Body.List {
			clause := item.(*ast.CaseClause)
			var cases []caseGuard
			for _, test := range clause.List {
				if value, ok := s.caseValue(test); ok {
					cases = append(cases, caseGuard{name, value})
				}
			}
			if len(cases) > 0 {
				s.markCase(clause, cases)
			}
		}
		return true
	})
}

func (s *source) markCase(clause *ast.CaseClause, cases []caseGuard) {
	ast.Inspect(clause, func(node ast.Node) bool {
		switch node.(type) {
		case *ast.CallExpr, *ast.SendStmt, *ast.FuncLit:
			v := s.sites[node]
			v.Cases = append(v.Cases, cases...)
			s.sites[node] = v
		}
		return true
	})
}

func (s *source) recordSend(f *function, x *ast.SendStmt) {
	expr := ast.Unparen(x.Value)
	if id, ok := expr.(*ast.Ident); ok {
		obj := s.object(id)
		values := s.values[obj]
		if s.mutable[obj] || s.changedFields[obj] || len(values) != 1 || values[0].Pos() >= x.Pos() {
			return
		}
		if obj == nil || obj.Pkg() == nil || obj.Parent() == obj.Pkg().Scope() {
			return
		}
		expr = ast.Unparen(values[0])
	}
	if addr, ok := expr.(*ast.UnaryExpr); ok && addr.Op == token.AND {
		expr = ast.Unparen(addr.X)
	}
	job, ok := expr.(*ast.CompositeLit)
	queue := s.object(x.Chan)
	if ok && queue != nil && namedStruct(s.info.TypeOf(job)) != nil {
		s.jobs.sends = append(s.jobs.sends, pendingSend{f, queue, x, job})
	}
}

// A literal job is fire-and-forget only if it omits the exact reply
// field paired by a real waiter and consumer, or explicitly sets it nil.
func (s *source) asyncFields(v pendingSend, reply types.Object) []caseGuard {
	typ := namedStruct(s.info.TypeOf(v.job))
	st := typ.Type().Underlying().(*types.Struct)
	var fields []caseGuard
	for i, elem := range v.job.Elts {
		var obj types.Object
		if kv, ok := elem.(*ast.KeyValueExpr); ok {
			obj = s.object(kv.Key)
			elem = kv.Value
		} else if i < st.NumFields() {
			obj = st.Field(i)
		}
		if obj == nil {
			return nil
		}
		if obj == reply && s.object(elem) != types.Universe.Lookup("nil") {
			return nil
		}
		if val, ok := s.caseValue(elem); ok {
			fields = append(fields, caseGuard{typeName(typ) + "." + obj.Name(), val})
		}
	}
	return fields
}

func (s *source) resolveSends() {
	replies := map[types.Object]types.Object{}
	for _, w := range s.jobs.waiters {
		if len(s.jobs.workers[w.key]) == 0 {
			continue
		}
		prev, seen := replies[w.key.queue]
		if !seen || prev == w.key.reply {
			replies[w.key.queue] = w.key.reply
		} else {
			replies[w.key.queue] = nil
		}
	}
	for _, v := range s.jobs.sends {
		reply := replies[v.queue]
		if reply == nil {
			continue
		}
		name := s.queueName(v.stmt, v.queue)
		for _, field := range s.asyncFields(v, reply) {
			v.caller.AsyncSends = append(v.caller.AsyncSends, asyncSend{field, name, s.line(v.stmt)})
		}
	}
}
