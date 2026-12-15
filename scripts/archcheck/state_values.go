package main

import (
	"go/ast"
	"go/constant"
	"go/types"
	"sort"
)

// A finite set of candidates at a bind site. Each name is matched against
// sqlFact.Args, not against all status-like variable names in a package.
type stateValue struct {
	Name     string
	Line     int
	Values   []string
	Unknown  bool
	Field    string
	Producer bool
}

type assignment struct {
	expression ast.Expr
	block      *ast.BlockStmt
}

func (s *source) binding(x ast.Expr) types.Object {
	switch v := x.(type) {
	case *ast.Ident:
		return s.info.ObjectOf(v)
	case *ast.SelectorExpr:
		return s.info.ObjectOf(v.Sel)
	}
	return nil
}

// Symbol positions connect keyed struct initializers and selector reads
// without matching unrelated fields called Status on other types.
func (s *source) fieldID(x ast.Expr) string {
	if obj, ok := s.binding(x).(*types.Var); ok && obj.IsField() {
		return s.files.PositionFor(obj.Pos(), false).String()
	}
	return ""
}

type stateDefs map[types.Object][]assignment

func (s *source) candidates(x ast.Expr, defs stateDefs, blocks []*ast.BlockStmt) stateValue {
	v := stateValue{Name: types.ExprString(x), Field: s.fieldID(x)}
	assignments := reverseAssignments(defs[s.binding(x)], blocks)
	if s.info.Types[x].Value != nil {
		assignments = []assignment{{expression: x}}
	}
	for _, d := range assignments {
		value := s.info.Types[d.expression].Value
		if value == nil || (value.Kind() != constant.String && value.Kind() != constant.Int) {
			v.Unknown = true
		} else if value.Kind() == constant.Int {
			v.Values = append(v.Values, value.ExactString())
		} else {
			v.Values = append(v.Values, constant.StringVal(value))
		}
	}
	sort.Strings(v.Values)
	return v
}

func (s *source) boundStates(x *ast.CallExpr, defs stateDefs, blocks []*ast.BlockStmt) []stateValue {
	sel, ok := x.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	idx := 0
	switch sel.Sel.Name {
	case "Exec", "QueryRow", "Query":
	case "ExecContext", "QueryRowContext", "QueryContext":
		idx = 1
	default:
		return nil
	}
	if len(x.Args) <= idx+1 {
		return nil
	}
	query := x.Args[idx]
	lines := []int{s.line(query)}
	for _, d := range defs[s.binding(query)] {
		if d.expression != nil && sqlStart.MatchString(s.sqlConstant(d.expression)) {
			lines = append(lines, s.line(d.expression))
		}
	}
	var out []stateValue
	for _, arg := range x.Args[idx+1:] {
		v := s.candidates(arg, defs, blocks)
		if len(v.Values) == 0 && v.Field == "" {
			continue
		}
		for _, line := range lines {
			v.Line = line
			out = append(out, v)
		}
	}
	return out
}

// Resolve the latest dominating assignment and any intervening alternatives.
// Conditional assignments are possibilities, not a proof that a branch ran.
func (s *source) stateValues(body *ast.BlockStmt) []stateValue {
	var out []stateValue
	defs := stateDefs{}
	var blocks []*ast.BlockStmt
	var stack []ast.Node
	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil {
			if _, ok := stack[len(stack)-1].(*ast.BlockStmt); ok {
				blocks = blocks[:len(blocks)-1]
			}
			stack = stack[:len(stack)-1]
			return true
		}
		if f, ok := n.(*ast.FuncLit); ok && s.callbackKey(f, stack[len(stack)-1]) != "" {
			return false
		}
		stack = append(stack, n)
		switch x := n.(type) {
		case *ast.BlockStmt:
			blocks = append(blocks, x)
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				var rhs ast.Expr
				if len(x.Lhs) == len(x.Rhs) {
					rhs = x.Rhs[i]
				}
				if obj := s.binding(lhs); obj != nil {
					defs[obj] = append(defs[obj], assignment{rhs, blocks[len(blocks)-1]})
				}
			}
		case *ast.ValueSpec:
			for i, lhs := range x.Names {
				if obj := s.binding(lhs); obj != nil && len(x.Names) == len(x.Values) {
					defs[obj] = append(defs[obj], assignment{x.Values[i], blocks[len(blocks)-1]})
				}
			}
		case *ast.KeyValueExpr:
			if field := s.fieldID(x.Key); field != "" {
				v := s.candidates(x.Value, defs, blocks)
				if len(v.Values) > 0 {
					v.Field = field
					v.Producer = true
					v.Line = s.line(x)
					out = append(out, v)
				}
			}
		case *ast.CallExpr:
			out = append(out, s.boundStates(x, defs, blocks)...)
		}
		return true
	})
	return out
}

func reverseAssignments(defs []assignment, blocks []*ast.BlockStmt) []assignment {
	for i := len(defs) - 1; i >= 0; i-- {
		for _, b := range blocks {
			if defs[i].block == b {
				return defs[i:]
			}
		}
	}
	// A conditional assignment without a preceding default may leave a
	// parameter (or zero value) in effect.
	return append([]assignment{{}}, defs...)
}
