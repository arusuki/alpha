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
	Text    string
	Line    int
	Args    []string
	Dynamic bool
	Partial bool
}

func (s *source) sqlConstant(x ast.Expr) string {
	if value := s.info.Types[x].Value; value != nil && value.Kind() == constant.String {
		return constant.StringVal(value)
	}
	return ""
}

// Track the project's finite table-name sources by symbol identity: keyed
// struct fields, literal ranges, and ordinary call arguments. Values describe
// possible bindings, not a proof that a particular branch will execute.
func (s *source) collectSQLValues() {
	s.sqlValues = make(map[types.Object][]ast.Expr)
	s.embeddedSQL = make(map[types.Object]bool)
	bind := func(key types.Object, value ast.Expr) {
		if key != nil {
			s.sqlValues[key] = append(s.sqlValues[key], value)
		}
	}
	for _, pkg := range sortedPackages(s.units) {
		for _, file := range s.units[pkg] {
			ast.Inspect(file, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.GenDecl:
					if x.Tok == token.VAR && x.Doc != nil && len(x.Specs) == 1 {
						for _, comment := range x.Doc.List {
							if strings.HasPrefix(comment.Text, "//go:embed ") && strings.HasSuffix(comment.Text, ".sql") {
								spec := x.Specs[0].(*ast.ValueSpec)
								s.embeddedSQL[s.info.Defs[spec.Names[0]]] = true
							}
						}
					}
				case *ast.ValueSpec:
					if len(x.Values) == len(x.Names) {
						for i, id := range x.Names {
							bind(s.info.Defs[id], x.Values[i])
						}
					}
				case *ast.KeyValueExpr:
					if id, ok := x.Key.(*ast.Ident); ok {
						bind(s.info.Uses[id], x.Value)
					}
				case *ast.AssignStmt:
					if len(x.Lhs) == len(x.Rhs) {
						for i, lhs := range x.Lhs {
							if id, ok := lhs.(*ast.Ident); ok {
								bind(s.info.ObjectOf(id), x.Rhs[i])
							}
						}
					}
				case *ast.RangeStmt:
					seq, ok := x.X.(*ast.CompositeLit)
					if id, isID := x.Value.(*ast.Ident); ok && isID {
						for _, item := range seq.Elts {
							bind(s.info.ObjectOf(id), item)
						}
					}
				case *ast.CallExpr:
					sig, ok := s.info.TypeOf(x.Fun).(*types.Signature)
					if ok && sig.Params().Len() == len(x.Args) {
						for i, arg := range x.Args {
							bind(sig.Params().At(i), arg)
						}
					}
				}
				return true
			})
		}
	}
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
		if types.ExprString(x.Fun) == "strings.TrimSuffix" && len(x.Args) == 2 && s.sqlConstant(x.Args[1]) == "," {
			r, ok := x.Args[0].(*ast.CallExpr)
			if ok && types.ExprString(r.Fun) == "strings.Repeat" && len(r.Args) == 2 {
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
	if s.sqlValues == nil {
		s.collectSQLValues()
	}
	var values []string
	for _, source := range s.sqlValues[s.info.ObjectOf(id)] {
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

func (s *source) sqlFacts(body *ast.BlockStmt) []sqlFact {
	var facts []sqlFact
	var stack []ast.Node
	locals := map[types.Object][]int{}
	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		var parent ast.Node
		if len(stack) > 0 {
			parent = stack[len(stack)-1]
		}
		if fn, ok := n.(*ast.FuncLit); ok && s.callbackKey(fn, parent) != "" {
			return false
		}
		stack = append(stack, n)
		if call, ok := n.(*ast.CallExpr); ok && s.unresolvedStatement(call) {
			facts = append(facts, sqlFact{Line: s.line(call), Partial: true})
		}
		x, ok := n.(ast.Expr)
		if !ok {
			return true
		}
		if _, nested := parent.(*ast.BinaryExpr); nested {
			return true
		}
		if spec, ok := parent.(*ast.ValueSpec); ok {
			if _, isConst := s.info.Defs[spec.Names[0]].(*types.Const); isConst {
				return true
			}
		}
		sql := s.sqlConstant(x)
		bin, isConcat := x.(*ast.BinaryExpr)
		candidate := sqlStart.MatchString(sql)
		if !candidate && (!isConcat || bin.Op != token.ADD) {
			if id, ok := x.(*ast.Ident); !ok || len(locals[s.info.ObjectOf(id)]) == 0 {
				return true
			}
		}
		var args []string
		if c, ok := parent.(*ast.CallExpr); ok {
			for i, arg := range c.Args {
				if arg == x {
					for _, a := range c.Args[i+1:] {
						args = append(args, types.ExprString(a))
					}
					break
				}
			}
			if id, ok := x.(*ast.Ident); ok {
				for _, i := range locals[s.info.ObjectOf(id)] {
					facts[i].Args = args
				}
			}
		}
		if candidate {
			if assign, ok := parent.(*ast.AssignStmt); ok && len(assign.Lhs) == 1 {
				if id, ok := assign.Lhs[0].(*ast.Ident); ok {
					key := s.info.ObjectOf(id)
					locals[key] = append(locals[key], len(facts))
				}
			}
			facts = append(facts, sqlFact{Text: sql, Line: s.line(x), Args: args})
		} else if isConcat && sql == "" {
			facts = append(facts, s.sqlConcat(bin, args)...)
		}
		return true
	})
	return facts
}

func (s *source) sqlConcat(x ast.Expr, args []string) []sqlFact {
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
			result = append(result, sqlFact{Text: v, Line: s.line(x), Args: args, Dynamic: true, Partial: strings.Contains(v, "__unknown_sql__")})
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
		if s.sqlValues == nil {
			s.collectSQLValues()
		}
		obj := s.info.ObjectOf(v)
		if obj == nil {
			return false
		}
		if s.embeddedSQL[obj] {
			return true
		}
		values := s.sqlValues[obj]
		for _, value := range values {
			if !s.knownSQL(value, depth+1) {
				return false
			}
		}
		return len(values) > 0
	case *ast.BinaryExpr:
		return s.sqlConstant(v) != "" || len(s.sqlConcat(v, nil)) > 0 ||
			(v.Op == token.ADD && s.knownSQL(v.X, depth+1) && s.knownSQL(v.Y, depth+1))
	case *ast.CallExpr:
		if types.ExprString(v.Fun) == "fmt.Sprintf" && len(v.Args) > 0 && s.sqlConstant(v.Args[0]) == "PRAGMA user_version=%d" {
			return true
		}
		id, ok := v.Fun.(*ast.Ident)
		if !ok {
			return false
		}
		if s.sqlValues == nil {
			s.collectSQLValues()
		}
		values := s.sqlValues[s.info.ObjectOf(id)]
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
