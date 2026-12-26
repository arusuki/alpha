package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
)

// Each declaration or literal owns its decisions. In particular a transaction
// callback does not also contribute to the complexity of its caller.
type metric struct {
	Name                                  string
	Line, End, Complexity, Depth, Deepest int
}

func quality(file *ast.File, fs *token.FileSet, info *types.Info) []metric {
	line := func(pos token.Pos) int { return fs.PositionFor(pos, false).Line }
	var results []metric
	var measure func(string, token.Pos, *ast.BlockStmt)
	measure = func(name string, start token.Pos, body *ast.BlockStmt) {
		m := metric{Name: name, Line: line(start), End: line(body.End()), Complexity: 1}
		depth, ordinal := 0, 0
		var parents []ast.Node
		var increments []bool
		ast.Inspect(body, func(n ast.Node) bool {
			if n == nil {
				if increments[len(increments)-1] {
					depth--
				}
				increments = increments[:len(increments)-1]
				parents = parents[:len(parents)-1]
				return true
			}
			nest := false
			switch x := n.(type) {
			case *ast.FuncLit:
				ordinal++
				measure(fmt.Sprintf("%s@func%d", name, ordinal), x.Pos(), x.Body)
				return false
			case *ast.IfStmt:
				m.Complexity++
				parent, _ := parents[len(parents)-1].(*ast.IfStmt)
				nest = parent == nil || parent.Else != x
			case *ast.ForStmt, *ast.RangeStmt:
				m.Complexity++
				nest = true
			case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
				nest = true
			case *ast.CaseClause:
				if x.List != nil {
					m.Complexity++
				}
			case *ast.CommClause:
				if x.Comm != nil {
					m.Complexity++
				}
			case *ast.BinaryExpr:
				if x.Op == token.LAND || x.Op == token.LOR {
					m.Complexity++
				}
			}
			if nest {
				depth++
				if depth > m.Depth {
					m.Depth, m.Deepest = depth, line(n.Pos())
				}
			}
			increments = append(increments, nest)
			parents = append(parents, n)
			return true
		})
		results = append(results, m)
	}
	for _, d := range file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
			obj, _ := info.Defs[fn.Name].(*types.Func)
			name, _ := symbol(obj)
			if name != "" {
				measure(name, fn.Pos(), fn.Body)
			}
		}
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.VAR {
			continue
		}
		for _, spec := range g.Specs {
			v := spec.(*ast.ValueSpec)
			for i, value := range v.Values {
				if lit, ok := value.(*ast.FuncLit); ok && i < len(v.Names) {
					measure(file.Name.Name+"."+v.Names[i].Name, lit.Pos(), lit.Body)
				}
			}
		}
	}
	return results
}
