package main

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"sort"
	"strings"
)

type sqlFact struct {
	Executions []site `json:",omitempty"`
	Text       string
	Line       int
	Args       []string
	Dynamic    bool
	Partial    bool
}

func (s *source) sqlConstant(x ast.Expr) string {
	if value := s.info.Types[x].Value; value != nil && value.Kind() == constant.String {
		return constant.StringVal(value)
	}
	return ""
}

func (s *source) sqlOptions(x ast.Expr, depth int) []string {
	if value := s.sqlConstant(x); value != "" {
		return []string{value}
	}
	if depth > 3 {
		return nil
	}
	var id *ast.Ident
	switch x := x.(type) {
	case *ast.Ident:
		id = x
	case *ast.SelectorExpr:
		id = x.Sel
	case *ast.CallExpr:
		// The snapshot writer constructs variable-length placeholder lists.
		// One row suffices to compile the same table and column accesses.
		if s.packageRef(x.Fun, "strings") == "TrimSuffix" && len(x.Args) == 2 && s.sqlConstant(x.Args[1]) == "," {
			r, ok := x.Args[0].(*ast.CallExpr)
			if ok && s.packageRef(r.Fun, "strings") == "Repeat" && len(r.Args) == 2 {
				row := s.sqlConstant(r.Args[0])
				if strings.Trim(row, "?,() ") == "" && strings.HasSuffix(row, ",") {
					return []string{strings.TrimSuffix(row, ",")}
				}
			}
		}
		return nil
	default:
		return nil
	}
	var values []string
	for _, source := range s.values[s.info.ObjectOf(id)] {
		next := s.sqlOptions(source, depth+1)
		if len(next) == 0 {
			next = []string{"__unknown_sql__"}
		}
		values = append(values, next...)
		if len(values) > 32 {
			break
		}
	}
	return values
}

func (s *source) sqlFacts(body *ast.BlockStmt, f *function) []sqlFact {
	var facts []sqlFact
	var migration migrationEvidence
	locals := map[types.Object][]int{}
	ast.PreorderStack(body, nil, func(n ast.Node, stack []ast.Node) bool {
		if len(stack) == 0 {
			return true
		}
		parent := stack[len(stack)-1]
		switch v := n.(type) {
		case *ast.FuncLit:
			return s.callbackKey(v, parent) == ""
		case *ast.CallExpr:
			if s.unresolvedStatement(v) {
				facts = append(facts, sqlFact{Line: s.line(v), Partial: true})
			}
			s.schemaExecution(&migration, f, v)
		}
		x, ok := n.(ast.Expr)
		if !ok || !s.sqlCandidate(parent) {
			return true
		}
		candidates := s.sqlExpressions(x)
		var assigned []int
		if id, ok := x.(*ast.Ident); ok {
			assigned = locals[s.object(id)]
		}
		if len(candidates) == 0 && len(assigned) == 0 {
			return true
		}
		var args []string
		var execution *ast.CallExpr
		if c, ok := parent.(*ast.CallExpr); ok {
			args = sqlArguments(c, x)
			if q, _ := sqlArgument(c); q == x {
				execution = c
			}
		}
		if execution != nil {
			for _, i := range assigned {
				facts[i].Args = args
				facts[i].Executions = append(facts[i].Executions, s.at(execution))
			}
		}
		for _, fact := range candidates {
			fact.Args = args
			if execution != nil {
				fact.Executions = []site{s.at(execution)}
			}
			if lhs := s.sqlDestination(parent, x); lhs != nil {
				locals[lhs] = append(locals[lhs], len(facts))
			}
			facts = append(facts, fact)
		}
		return true
	})
	f.Migration = migration.version && migration.check
	return facts
}

func (s *source) sqlCandidate(parent ast.Node) bool {
	switch v := parent.(type) {
	case *ast.BinaryExpr:
		return false
	case *ast.ValueSpec:
		_, isConst := s.info.Defs[v.Names[0]].(*types.Const)
		return !isConst
	}
	return true
}

func (s *source) sqlDestination(parent ast.Node, x ast.Expr) types.Object {
	switch v := parent.(type) {
	case *ast.AssignStmt:
		for i, rhs := range v.Rhs {
			if rhs == x && i < len(v.Lhs) {
				return s.object(v.Lhs[i])
			}
		}
	case *ast.ValueSpec:
		for i, rhs := range v.Values {
			if rhs == x && i < len(v.Names) {
				return s.object(v.Names[i])
			}
		}
	}
	return nil
}

func (s *source) sqlExpressions(x ast.Expr) []sqlFact {
	sql := s.sqlConstant(x)
	if sqlStart.MatchString(sql) {
		return []sqlFact{{Text: sql, Line: s.line(x)}}
	}
	if b, ok := x.(*ast.BinaryExpr); ok && b.Op == token.ADD && sql == "" {
		return s.sqlConcat(b)
	}
	return nil
}

func sqlArguments(c *ast.CallExpr, x ast.Expr) []string {
	var args []string
	for i, arg := range c.Args {
		if arg == x {
			for _, a := range c.Args[i+1:] {
				args = append(args, types.ExprString(a))
			}
			break
		}
	}
	return args
}

func (s *source) sqlConcat(x ast.Expr) []sqlFact {
	var parts []ast.Expr
	var flatten func(ast.Expr)
	flatten = func(x ast.Expr) {
		if b, ok := x.(*ast.BinaryExpr); ok && b.Op == token.ADD {
			flatten(b.X)
			flatten(b.Y)
		} else {
			parts = append(parts, x)
		}
	}
	flatten(x)
	if !sqlStart.MatchString(s.sqlConstant(parts[0])) {
		return nil
	}
	// Repeated occurrences of the same symbol must agree within a statement.
	variants := []string{""}
	choices := map[string][]string{}
	for _, p := range parts {
		if value := s.sqlConstant(p); value != "" {
			variants[0] += value
			continue
		}
		name := types.ExprString(p)
		variants[0] += "\x00" + name + "\x00"
		if _, seen := choices[name]; seen {
			continue
		}
		values := s.sqlOptions(p, 0)
		if len(values) == 0 || len(values) > 32 {
			values = []string{"__unknown_sql__"}
		}
		choices[name] = values
	}
	for name, opts := range choices {
		var next []string
		if len(opts)*len(variants) > 32 {
			return []sqlFact{{Text: s.sqlConstant(parts[0]), Line: s.line(x), Partial: true}}
		}
		for _, v := range variants {
			for _, choice := range opts {
				next = append(next, strings.ReplaceAll(v, "\x00"+name+"\x00", choice))
			}
		}
		variants = next
	}
	sort.Strings(variants)
	var result []sqlFact
	for i, v := range variants {
		if i == 0 || variants[i-1] != v {
			result = append(result, sqlFact{Text: v, Line: s.line(x), Dynamic: true, Partial: strings.Contains(v, "__unknown_sql__")})
		}
	}
	return result
}

// A statement passed to Exec must have a statically identified origin. SQL
// literals are handled by sqlFacts, and embedded schemas by the SQLite pass.
func (s *source) knownSQL(x ast.Expr, depth int) bool {
	if depth > 4 {
		return false
	}
	switch v := ast.Unparen(x).(type) {
	case *ast.Ident:
		if s.sqlConstant(v) != "" {
			return true
		}
		obj := s.info.ObjectOf(v)
		if obj == nil {
			return false
		}
		if s.embeddedSQL[obj] != "" {
			return true
		}
		values := s.values[obj]
		for _, value := range values {
			if !s.knownSQL(value, depth+1) {
				return false
			}
		}
		return len(values) > 0
	case *ast.BinaryExpr:
		return s.sqlConstant(v) != "" || len(s.sqlConcat(v)) > 0 ||
			(v.Op == token.ADD && s.knownSQL(v.X, depth+1) && s.knownSQL(v.Y, depth+1))
	case *ast.CallExpr:
		if s.packageRef(v.Fun, "fmt") == "Sprintf" && len(v.Args) > 0 && s.sqlConstant(v.Args[0]) == "PRAGMA user_version=%d" {
			return true
		}
		id, ok := v.Fun.(*ast.Ident)
		if !ok {
			return false
		}
		values := s.values[s.info.ObjectOf(id)]
		if len(values) == 1 {
			if lit, ok := values[0].(*ast.FuncLit); ok && len(lit.Body.List) == 1 {
				if r, ok := lit.Body.List[0].(*ast.ReturnStmt); ok && len(r.Results) == 1 {
					return s.knownSQL(r.Results[0], depth+1)
				}
			}
		}
		return false
	}
	return s.sqlConstant(x) != ""
}

func (s *source) unresolvedStatement(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if _, pkg := s.object(sel.X).(*types.PkgName); pkg {
		return false
	}
	i := 0
	switch sel.Sel.Name {
	case "Exec", "Prepare":
	case "ExecContext", "PrepareContext":
		i = 1
	default:
		return false
	}
	if len(call.Args) <= i || (len(call.Args) == i+1 && call.Ellipsis.IsValid()) {
		return false
	}
	return !s.knownSQL(call.Args[i], 0)
}
