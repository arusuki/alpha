package main

import (
	"go/ast"
	"go/types"
	"strconv"
	"strings"
)

// Binding identities are go/types objects, not field spelling. All instances
// of a given field are joined, so a call can have multiple possible targets.
type callbackFlow struct {
	bodies   map[string]*ast.BlockStmt
	escaped  map[*types.Var]bool
	values   map[*types.Var][]binding
	results  map[string]*types.Tuple
	names    map[*types.Var]string
	literals map[ast.Expr]string
	sites    []invocation
}

type binding struct {
	value  ast.Expr
	output int
	origin string
	loc    string
}

type invocation struct {
	caller *function
	slot   *types.Var
	method *types.Func // non-nil for calls via an interface
	call   *dynamic
	args   []ast.Expr
}

type dynamic struct {
	site
	transaction bool
	Field       bool  `json:",omitempty"`
	Guarded     bool  `json:",omitempty"`
	Arguments   *call `json:",omitempty"`
	Slot        string
	Spawn       bool
	Locks       []lexeme
	Targets     []resolution
	Unknown     bool
	Gaps        []string
}

type resolution struct {
	Target, Origin, Loc string
}

func newFlow() callbackFlow {
	return callbackFlow{
		bodies:   map[string]*ast.BlockStmt{},
		escaped:  map[*types.Var]bool{},
		values:   map[*types.Var][]binding{},
		results:  map[string]*types.Tuple{},
		names:    map[*types.Var]string{},
		literals: map[ast.Expr]string{},
	}
}

func (s *source) callbackKey(lit *ast.FuncLit, parent ast.Node) string {
	if s.spawns[lit] {
		return "go"
	}
	switch p := parent.(type) {
	case *ast.ReturnStmt:
		for i, result := range p.Results {
			if result == lit {
				return "return" + strconv.Itoa(i)
			}
		}
	case *ast.KeyValueExpr:
		return expr(p.Key)
	case *ast.AssignStmt:
		for i, value := range p.Rhs {
			if value == lit && i < len(p.Lhs) {
				return expr(p.Lhs[i])
			}
		}
	case *ast.ValueSpec:
		for i, value := range p.Values {
			if value == lit && i < len(p.Names) {
				return p.Names[i].Name
			}
		}
	case *ast.CallExpr:
		if len(p.Args) == 2 && p.Args[1] == lit && s.registration(p).Path != "" {
			return "handler"
		}
		// Keep transaction bodies at their call site. Merging all tx callbacks
		// under a common wrapper would connect unrelated SQL operations.
		target := s.target(p.Fun)
		if v, ok := s.object(p.Fun).(*types.Var); ok && callbackType(v.Type()) {
			target = expr(p.Fun)
		}
		fn, _ := s.object(p.Fun).(*types.Func)
		if target == "" || s.transactions[fn] != nil {
			return ""
		}
		for i, value := range p.Args {
			if value == lit {
				return target + ".arg" + strconv.Itoa(i)
			}
		}
	}
	return ""
}

func (s *source) object(x ast.Expr) types.Object {
	switch v := ast.Unparen(x).(type) {
	case *ast.Ident:
		return s.info.ObjectOf(v)
	case *ast.SelectorExpr:
		return s.info.ObjectOf(v.Sel)
	}
	return nil
}

func callbackType(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Signature:
		return true
	case *types.Interface:
		return u.NumMethods() > 0
	}
	return false
}

func (s *source) bind(owner string, obj types.Object, value ast.Expr) {
	s.bindResult(owner, obj, value, 0)
}

func (s *source) bindResult(owner string, obj types.Object, value ast.Expr, output int) {
	v, ok := obj.(*types.Var)
	if !ok || v.Name() == "_" || !callbackType(v.Type()) {
		return
	}
	pos := s.files.PositionFor(value.Pos(), false)
	s.flow.values[v] = append(s.flow.values[v], binding{value, output, owner, pos.Filename + ":" + strconv.Itoa(pos.Line)})
}

func (s *source) assignments(owner string, n ast.Node) {
	switch x := n.(type) {
	case *ast.AssignStmt:
		for i, lhs := range x.Lhs {
			if len(x.Rhs) == 1 {
				s.bindResult(owner, s.object(lhs), x.Rhs[0], i)
			} else if i < len(x.Rhs) {
				s.bind(owner, s.object(lhs), x.Rhs[i])
			}
		}
	case *ast.ReturnStmt:
		outputs := s.flow.results[owner]
		for i, value := range x.Results {
			if i < outputs.Len() && callbackType(outputs.At(i).Type()) {
				s.bind(owner, outputs.At(i), value)
			}
		}
	case *ast.KeyValueExpr:
		s.bind(owner, s.object(x.Key), x.Value)
	case *ast.ValueSpec:
		for i, v := range x.Values {
			if i < len(x.Names) {
				s.bind(owner, s.object(x.Names[i]), v)
			}
		}
		if strings.HasSuffix(owner, ".init") {
			for _, value := range x.Values {
				ast.Inspect(value, func(n ast.Node) bool {
					if pair, ok := n.(*ast.KeyValueExpr); ok {
						s.bind(owner, s.object(pair.Key), pair.Value)
					}
					_, lit := n.(*ast.FuncLit)
					return !lit
				})
			}
		}
	case *ast.TypeSpec:
		s.nameCallbackFields(x)
	case *ast.CallExpr:
		fn, ok := s.object(x.Fun).(*types.Func)
		if !ok || s.target(x.Fun) == "" {
			break
		}
		params := fn.Signature().Params()
		for i, arg := range x.Args {
			if i < params.Len() {
				s.bind(owner, params.At(i), arg)
			}
		}
	}
}

func (s *source) nameCallbackFields(x *ast.TypeSpec) {
	typ := s.info.TypeOf(x.Type)
	if st, ok := typ.(*types.Struct); ok {
		for field := range st.Fields() {
			if field.Pkg() != nil && callbackType(field.Type()) {
				pkg := packageName(field.Pkg())
				s.flow.names[field] = pkg + "." + x.Name.Name + "." + field.Name()
			}
		}
	}
}

// Record an invocation only at a call expression. A field assignment alone
// never implies execution. Named arguments and locals retain their own scope.
func (s *source) dynamicCall(f *function, x *ast.CallExpr, c call, stack []ast.Node) bool {
	obj := s.object(x.Fun)
	if fn, ok := obj.(*types.Func); ok && len(x.Args) == 1 && s.transactions[fn] != nil {
		arg := x.Args[0]
		if lit, literal := ast.Unparen(arg).(*ast.FuncLit); literal {
			s.transactionEffects(f, lit.Body, c.Line)
		} else {
			// Bind each named transaction to that call only. SQL in inline
			// literals is already recorded on the caller.
			param := fn.Signature().Params().At(0)
			slot := types.NewVar(arg.Pos(), fn.Pkg(), param.Name(), param.Type())
			s.bind(f.Name, slot, arg)
			d := &dynamic{transaction: true, Slot: f.Name + "." + fn.Name(), site: c.site, Locks: c.Locks, Spawn: c.Spawn}
			f.Dynamic = append(f.Dynamic, d)
			s.flow.sites = append(s.flow.sites, invocation{caller: f, slot: slot, call: d})
		}
		return false
	}
	var method *types.Func
	if sel, ok := x.Fun.(*ast.SelectorExpr); ok && s.info.TypeOf(sel.X) != nil && types.IsInterface(s.info.TypeOf(sel.X)) {
		method, _ = obj.(*types.Func)
		if method == nil || method.Pkg() == nil {
			return false
		}
		obj = s.object(sel.X)
	}
	slot, ok := obj.(*types.Var)
	if !ok || !callbackType(slot.Type()) {
		// An indirect invocation such as dispatch[key]() has a signature but
		// no individual variable. Never silently count it as a direct call.
		switch ast.Unparen(x.Fun).(type) {
		case *ast.IndexExpr, *ast.CallExpr, *ast.TypeAssertExpr:
			if callbackType(s.info.TypeOf(x.Fun)) {
				d := &dynamic{Slot: f.Name + "." + types.ExprString(x.Fun), site: c.site, Spawn: c.Spawn, Locks: c.Locks, Unknown: true, Gaps: []string{"indirect-expression"}}
				f.Dynamic = append(f.Dynamic, d)
				f.Unresolved++
				return true
			}
		}
		return false
	}
	if s.transactionParams[slot] {
		// The SQL callback is already included once at each transaction site.
		return true
	}
	slotName := s.flow.names[slot]
	if slotName == "" {
		slotName = f.Name + "." + slot.Name()
	}
	if method != nil {
		slotName += "." + method.Name()
	}
	d := &dynamic{Guarded: s.guardedCallback(x, stack), Arguments: &c, Slot: slotName, site: c.site, Locks: c.Locks, Spawn: c.Spawn}
	d.Field = slot.IsField() && method == nil
	f.Dynamic = append(f.Dynamic, d)
	s.flow.sites = append(s.flow.sites, invocation{f, slot, method, d, x.Args})
	return true
}

// Pass callback arguments on to concrete method implementations. Repeat only
// while new argument bindings are found, e.g. a registered runner invokes a
// user-provided tool which itself accepts a callback.
func (s *source) resolveCallbacks() {
	type link struct {
		param *types.Var
		arg   ast.Expr
	}
	linked := map[link]bool{}
	for {
		count := len(linked)
		for _, site := range s.flow.sites {
			site.call.Targets = nil
			site.call.Unknown = false
			site.call.Gaps = nil
			s.resolve(site, func(fn *types.Func) {
				if fn == nil {
					return
				}
				params := fn.Signature().Params()
				for i, arg := range site.args {
					if i >= params.Len() {
						break
					}
					v := params.At(i)
					key := link{v, arg}
					if callbackType(v.Type()) && !linked[key] {
						linked[key] = true
						s.bind(site.caller.Name, v, arg)
					}
				}
			})
		}
		if count == len(linked) {
			break
		}
	}
	for _, site := range s.flow.sites {
		if site.call.transaction {
			for _, t := range site.call.Targets {
				if body := s.flow.bodies[t.Target]; body != nil {
					s.transactionEffects(site.caller, body, site.call.Line)
				}
			}
		}
		if site.call.Unknown {
			site.caller.Unresolved++
		}
	}
}

func (s *source) resolve(site invocation, link func(*types.Func)) {
	seen := make(map[*types.Var]bool)
	var visit func(*types.Var)
	visit = func(v *types.Var) {
		if seen[v] {
			return
		}
		seen[v] = true
		if s.flow.escaped[v] {
			site.call.Unknown = true
			site.call.Gaps = append(site.call.Gaps, "address-taken:"+v.Name())
		}
		if len(s.flow.values[v]) == 0 {
			site.call.Unknown = true
			site.call.Gaps = append(site.call.Gaps, "unbound:"+v.Name())
		}
		for _, b := range s.flow.values[v] {
			x := ast.Unparen(b.value)
			if assertion, ok := x.(*ast.TypeAssertExpr); ok {
				x = assertion.X
			}
			if s.object(x) == types.Universe.Lookup("nil") {
				if site.call.Guarded {
					continue
				}
				site.call.Unknown = true
				site.call.Gaps = append(site.call.Gaps, "nil:"+b.loc)
				continue
			}
			if call, ok := x.(*ast.CallExpr); ok {
				results := s.flow.results[s.target(call.Fun)]
				if b.output < results.Len() && callbackType(results.At(b.output).Type()) {
					visit(results.At(b.output))
					continue
				}
			}
			if alias, ok := s.object(x).(*types.Var); ok && callbackType(alias.Type()) {
				visit(alias)
				continue
			}
			var fn *types.Func
			name := s.flow.literals[x]
			if m := site.method; m != nil {
				typ := s.info.TypeOf(x)
				if typ != nil && !types.IsInterface(typ) {
					obj, _, _ := types.LookupFieldOrMethod(typ, false, m.Pkg(), m.Name())
					fn, _ = obj.(*types.Func)
					name, _ = symbol(fn)
				}
			} else if name == "" {
				fn, _ = s.object(x).(*types.Func)
				name, _ = symbol(fn)
			}
			if name == "" {
				site.call.Unknown = true
				site.call.Gaps = append(site.call.Gaps, "unresolved-source:"+b.loc)
				continue
			}
			link(fn)
			site.call.Targets = append(site.call.Targets, resolution{name, b.origin, b.loc})
		}
	}
	visit(site.slot)
	if len(site.call.Targets) == 0 {
		site.call.Unknown = true
	}
}
